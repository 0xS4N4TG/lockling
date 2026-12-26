package fp

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/vfs"
	bolt "go.etcd.io/bbolt"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// Tree keeps the item store in step with the drive as the VFS sees it,
// files still waiting to upload included.
type Tree struct {
	S *Store
	V *vfs.VFS

	mu sync.Mutex // guards the store reconcile and writes
	// listed has its own lock so that opening a folder in Finder never
	// waits behind a write that holds mu.
	listedMu   sync.Mutex
	listed     map[string]bool
	fullSynced bool // a whole-drive listing finished since the engine started (under listedMu)
	// writeGen counts local writes (under mu). A sync lists Drive without
	// holding mu, then applies only if no write happened meanwhile.
	writeGen uint64
	// tomb holds paths deleted locally whose Drive delete may not have
	// finished; listings skip them until the deadline so a sync can't
	// bring a just-deleted item back (under mu).
	tomb map[string]time.Time
	// hold counts renames and new folders whose Drive call is running
	// without mu (under mu). Listings leave those paths alone, and another
	// change to the same path waits on held.
	hold   map[string]int
	held   *sync.Cond
	opt    Options
	listFn func(ctx context.Context, p string) ([]entry, error) // tests
	// renameFn stands in for V.Rename in tests (a slow Drive).
	renameFn func(oldPath, newPath string) error
}

// NewTree ties a store to a VFS.
func NewTree(s *Store, v *vfs.VFS) *Tree {
	t := &Tree{S: s, V: v, listed: map[string]bool{}, tomb: map[string]time.Time{}, hold: map[string]int{}}
	t.held = sync.NewCond(&t.mu)
	return t
}

// syncWorkers is how many folders are listed at once.
var syncWorkers = 8

// entry is one child as listed from the VFS.
type entry struct {
	Name    string
	Dir     bool
	Size    int64
	ModTime time.Time
	DriveID string
	MD5     string
	Tag     string // see Record.Tag
	// queued: from the upload queue. For a folder, that means the cloud
	// didn't list it but files inside it are waiting.
	queued bool
	unsent bool // and not in the cloud yet
}

func (t *Tree) dir(p string) (*vfs.Dir, error) {
	if p == "" {
		return t.V.Root()
	}
	n, err := t.V.Stat(p)
	if err != nil {
		return nil, err
	}
	d, ok := n.(*vfs.Dir)
	if !ok {
		return nil, errors.New(p + " is not a folder")
	}
	return d, nil
}

func (t *Tree) list(ctx context.Context, p string) ([]entry, error) {
	stored, err := t.listCloud(ctx, p)
	if t.opt.Queue == nil {
		return stored, err
	}
	return t.withQueued(p, stored, err)
}

func (t *Tree) listCloud(ctx context.Context, p string) ([]entry, error) {
	d, err := t.dir(p)
	if err != nil {
		return nil, err
	}
	nodes, err := d.ReadDirAll()
	if err != nil {
		return nil, err
	}
	out := make([]entry, 0, len(nodes))
	for _, n := range nodes {
		if Junk(n.Name()) {
			continue
		}
		out = append(out, nodeEntry(ctx, n))
	}
	return out, nil
}

func nodeEntry(ctx context.Context, n vfs.Node) entry {
	e := entry{Name: n.Name(), Dir: n.IsDir(), Size: n.Size(), ModTime: n.ModTime()}
	if e.Dir {
		e.Size = 0
	}
	de := n.DirEntry()
	if de == nil {
		return e
	}
	if ider, ok := de.(fs.IDer); ok {
		e.DriveID = ider.ID()
	}
	if o, ok := de.(fs.Object); ok {
		base := fs.UnWrapObject(o)
		if base != nil && base.Fs() != nil && !base.Fs().Features().SlowHash {
			e.Tag = queue.TagOf(ctx, o)
		}
		if base != nil && base.Fs() != nil && !base.Fs().Features().SlowHash && base.Fs().Hashes().Contains(hash.MD5) {
			if sum, err := base.Hash(ctx, hash.MD5); err == nil {
				e.MD5 = sum
			}
		}
	}
	return e
}

// buried says whether p (or a folder above it) was just deleted here.
// Call with mu held.
func (t *Tree) buried(p string) bool {
	now := time.Now()
	for q, until := range t.tomb {
		if now.After(until) {
			delete(t.tomb, q)
			continue
		}
		if p == q || strings.HasPrefix(p, q+"/") {
			return true
		}
	}
	return false
}

// Buried says whether p (or a folder above it) was deleted here moments
// ago and may still show in a Drive listing.
func (t *Tree) Buried(p string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buried(p)
}

// Unbury forgets that p (or a folder above it) was just deleted, after
// the item was restored, so the next listing shows it again. "" is for one
// whose path isn't known, and forgets all.
func (t *Tree) Unbury(p string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unbury(p)
}

func (t *Tree) unbury(p string) {
	for q := range t.tomb {
		if p == "" || p == q || strings.HasPrefix(p, q+"/") {
			delete(t.tomb, q)
		}
	}
}

// isHeld says whether p, or a folder above it, is being renamed or made
// right now. Call with mu held.
func (t *Tree) isHeld(p string) bool {
	if len(t.hold) == 0 {
		return false
	}
	for q := range t.hold {
		if p == q || strings.HasPrefix(p, q+"/") {
			return true
		}
	}
	return false
}

// holdPaths waits until none of the paths is held, then holds them all.
// Call with mu held; release with unhold.
func (t *Tree) holdPaths(paths ...string) {
	for {
		busy := false
		for _, p := range paths {
			if t.isHeld(p) {
				busy = true
			}
		}
		if !busy {
			break
		}
		t.held.Wait()
	}
	for _, p := range paths {
		t.hold[p]++
	}
}

// unhold releases paths held by holdPaths. Call with mu held.
func (t *Tree) unhold(paths ...string) {
	for _, p := range paths {
		if t.hold[p]--; t.hold[p] <= 0 {
			delete(t.hold, p)
		}
	}
	t.held.Broadcast()
}

// waitFree waits until nothing is renaming p. Call with mu held.
func (t *Tree) waitFree(p string) {
	for t.isHeld(p) {
		t.held.Wait()
	}
}

// Junk reports macOS litter that shouldn't show in Finder or count as
// files: Finder's .DS_Store and the AppleDouble "._" files macOS writes
// beside files on volumes without extended attributes (the old NFS mount
// uploaded many of them).
func Junk(name string) bool {
	return name == ".DS_Store" || strings.HasPrefix(name, "._")
}

// contentChanged says whether a listing shows new content. Modification
// times are compared to the second because Drive keeps milliseconds while
// a file still on this Mac has nanoseconds. A checksum only counts when
// both sides have one, so a finished upload doesn't look like an edit.
func contentChanged(r *Record, e entry) bool {
	if queue.Comparable(r.Tag, e.Tag) {
		return r.Size != e.Size || !queue.SameVersion(r.Tag, e.Tag)
	}
	if r.Size != e.Size || r.ModTime.Unix() != e.ModTime.Unix() {
		return true
	}
	return r.MD5 != "" && e.MD5 != "" && r.MD5 != e.MD5
}

// Listed says whether a folder was listed since the engine started.
func (t *Tree) Listed(id string) bool {
	t.listedMu.Lock()
	defer t.listedMu.Unlock()
	return t.listed[id]
}

// FullSynced says whether the whole drive was listed since the engine
// started, so the store can answer for every folder.
func (t *Tree) FullSynced() bool {
	t.listedMu.Lock()
	defer t.listedMu.Unlock()
	return t.fullSynced
}

// SyncIDs lists the given folders and brings the store up to date with
// them. Moves between the folders are kept as moves (same ID) when the
// backend gives object IDs.
func (t *Tree) SyncIDs(ctx context.Context, ids ...string) error {
	return t.sync(ctx, ids, false)
}

// SyncUnder lists a folder with everything in it.
func (t *Tree) SyncUnder(ctx context.Context, id string) error {
	return t.sync(ctx, []string{id}, true)
}

// Relist forgets what is known of a folder and lists it with everything in
// it; the whole drive if it isn't known.
func (t *Tree) Relist(ctx context.Context, p string) error {
	if r, err := t.S.ByPath(p); err == nil && p != "" && r.Dir {
		Forget(t.V, p)
		if d, err := t.dir(p); err == nil {
			d.ForgetAll()
		}
		return t.SyncUnder(ctx, r.ID)
	}
	if root, err := t.V.Root(); err == nil {
		root.ForgetAll()
	}
	return t.SyncAll(ctx)
}

// SyncAll lists the whole drive.
func (t *Tree) SyncAll(ctx context.Context) error {
	err := t.sync(ctx, []string{RootID}, true)
	if err == nil {
		t.listedMu.Lock()
		t.fullSynced = true
		t.listedMu.Unlock()
	}
	return err
}

// sync lists folders without holding mu, because listing is network work
// that can take minutes on a big drive and every Finder request (open a
// folder, save, rename) needs mu. The listing is applied under mu only if
// no local write happened while it ran; otherwise it could undo that
// write (a file saved meanwhile isn't in the listing and would look
// deleted). After maxSyncTries stale listings it falls back to listing
// with mu held, so a busy writer can't starve syncing forever.
const maxSyncTries = 3

func (t *Tree) sync(ctx context.Context, ids []string, recursive bool) error {
	tries := 0
	for len(ids) > 0 {
		if tries == maxSyncTries {
			t.mu.Lock()
			defer t.mu.Unlock()
			return t.syncIDs(ctx, ids, recursive)
		}
		t.mu.Lock()
		gen := t.writeGen
		t.mu.Unlock()
		batch, err := t.collect(ctx, ids, recursive)
		if err != nil {
			return err
		}
		t.mu.Lock()
		if t.writeGen != gen {
			t.mu.Unlock()
			tries++
			continue
		}
		newDirs, err := t.apply(batch)
		t.mu.Unlock()
		if err != nil {
			return err
		}
		tries = 0
		if !recursive {
			return nil
		}
		ids = newDirs
	}
	return nil
}

type listing struct {
	rec     *Record
	entries []entry
	// partial: entries are only some of the folder's children (one just
	// written), so nothing is removed for being absent.
	partial bool
}

// syncIDs lists and applies with mu held (the fallback in sync).
func (t *Tree) syncIDs(ctx context.Context, ids []string, recursive bool) error {
	batch, err := t.collect(ctx, ids, recursive)
	if err != nil {
		return err
	}
	newDirs, err := t.apply(batch)
	if err != nil {
		return err
	}
	if recursive && len(newDirs) > 0 {
		return t.syncIDs(ctx, newDirs, true)
	}
	return nil
}

// collect lists the folders (network work), syncWorkers at a time. It
// reads the store but changes nothing, so it runs without mu.
func (t *Tree) collect(ctx context.Context, ids []string, recursive bool) ([]listing, error) {
	list := t.list
	if t.listFn != nil {
		list = t.listFn
	}
	type result struct {
		rec     *Record
		entries []entry
		err     error
	}
	var batch []listing
	seen := map[string]bool{}
	level := append([]string(nil), ids...)
	for len(level) > 0 {
		var todo []string
		for _, id := range level {
			if seen[id] || id == TrashID {
				continue
			}
			seen[id] = true
			todo = append(todo, id)
		}
		results := make([]result, len(todo))
		sem := make(chan struct{}, syncWorkers)
		var wg sync.WaitGroup
		for i, id := range todo {
			r, err := t.S.Get(id)
			if err != nil || !r.Dir || r.Parent == TrashID {
				continue // removed meanwhile, or not a folder in the drive
			}
			results[i].rec = r
			wg.Add(1)
			go func(i int, r *Record) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					results[i].err = ctx.Err()
					return
				}
				results[i].entries, results[i].err = list(ctx, r.Path)
			}(i, r)
		}
		wg.Wait()
		level = nil
		for _, res := range results {
			r := res.rec
			if r == nil {
				continue
			}
			if res.err != nil {
				if errors.Is(res.err, vfs.ENOENT) {
					// The folder itself is gone; its parent's listing drops it.
					if r.ID != RootID && !seen[r.Parent] {
						level = append(level, r.Parent)
					}
					continue
				}
				return nil, res.err
			}
			batch = append(batch, listing{rec: r, entries: res.entries})
			if recursive {
				for _, e := range res.entries {
					if e.Dir {
						// Folders not in the store yet are listed after the
						// first reconcile below, by path.
						if kid, err := t.S.ByPath(join(r.Path, e.Name)); err == nil {
							level = append(level, kid.ID)
						}
					}
				}
			}
		}
	}
	return batch, nil
}

// apply brings the store up to date with listings. Call with mu held.
// It returns folders it saw for the first time, to be listed next.
func (t *Tree) apply(batch []listing) ([]string, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	var newDirs []string
	err := t.S.db.Update(func(tx *bolt.Tx) error {
		keep := map[string]map[string]bool{}
		// Phase A: add, update and move.
		for _, l := range batch {
			dir := l.rec
			keep[dir.ID] = map[string]bool{}
			kids := tx.Bucket(bKids).Bucket([]byte(dir.ID))
			for _, e := range l.entries {
				if t.buried(join(dir.Path, e.Name)) {
					continue // deleted here; Drive may not know yet
				}
				var cur *Record
				if kids != nil {
					if id := kids.Get([]byte(e.Name)); id != nil {
						cur, _ = getRecord(tx, string(id))
					}
				}
				if t.isHeld(join(dir.Path, e.Name)) {
					// Being renamed or made right now; whoever does that
					// writes the record when its Drive call returns.
					if cur != nil {
						keep[dir.ID][cur.ID] = true
					}
					continue
				}
				if cur != nil && cur.Dir != e.Dir && unsentUnder(tx, cur) {
					keep[dir.ID][cur.ID] = true // see Phase B
					continue
				}
				if cur != nil && cur.Dir != e.Dir {
					if err := remove(tx, cur); err != nil {
						return err
					}
					cur = nil
				}
				if cur == nil && e.DriveID != "" {
					if id := tx.Bucket(bDrive).Get([]byte(e.DriveID)); id != nil {
						if moved, err := getRecord(tx, string(id)); err == nil && moved.Dir == e.Dir && moved.ID != dir.ID {
							if err := unlink(tx, moved); err != nil {
								return err
							}
							old := moved.Path
							moved.Parent, moved.Name, moved.Path = dir.ID, e.Name, join(dir.Path, e.Name)
							moved.Trashed = time.Time{}
							cur = moved
							if err := putRecord(tx, cur, old); err != nil {
								return err
							}
							if cur.Dir {
								if err := repath(tx, cur); err != nil {
									return err
								}
							}
							if err := journal(tx, cur.ID, false); err != nil {
								return err
							}
						}
					}
				}
				if cur == nil {
					cur = &Record{ID: newID(), Parent: dir.ID, Name: e.Name, Path: join(dir.Path, e.Name), Dir: e.Dir,
						Size: e.Size, ModTime: e.ModTime, DriveID: e.DriveID, MD5: e.MD5, Tag: e.Tag, Gen: 1, Unsent: e.unsent, InQueue: e.queued && !e.Dir}
					if err := putRecord(tx, cur, ""); err != nil {
						return err
					}
					if err := journal(tx, cur.ID, false); err != nil {
						return err
					}
					if e.Dir {
						newDirs = append(newDirs, cur.ID)
					}
					keep[dir.ID][cur.ID] = true
					continue
				}
				keep[dir.ID][cur.ID] = true
				if e.queued && e.Dir || cur.Unsent && !e.queued {
					// Nothing newer than what the record says: a folder the
					// cloud has yet to get, or the cloud's older version of
					// a file whose new content hasn't uploaded.
					continue
				}
				changed := e.queued && (cur.Unsent != e.unsent || !cur.InQueue)
				if e.queued {
					cur.Unsent, cur.InQueue = e.unsent, true
				}
				if !cur.Dir && contentChanged(cur, e) {
					cur.Gen++
					changed = true
				}
				if !cur.Dir && (cur.Size != e.Size || !cur.ModTime.Equal(e.ModTime)) {
					cur.Size, cur.ModTime = e.Size, e.ModTime
					changed = true
				}
				if e.MD5 != "" && cur.MD5 != e.MD5 {
					cur.MD5 = e.MD5
				}
				if e.Tag != "" || changed && !e.queued {
					cur.Tag = e.Tag
				}
				if e.DriveID != "" && cur.DriveID != e.DriveID {
					cur.DriveID = e.DriveID
				}
				oldMeta := cur.MetaVersion
				if err := putRecord(tx, cur, cur.Path); err != nil {
					return err
				}
				if changed || cur.MetaVersion != oldMeta {
					if err := journal(tx, cur.ID, false); err != nil {
						return err
					}
				}
			}
		}
		// Phase B: whatever a listed folder no longer has is gone.
		for _, l := range batch {
			if l.partial {
				continue
			}
			for _, id := range childIDs(tx, l.rec.ID) {
				if keep[l.rec.ID][id] {
					continue
				}
				if r, err := getRecord(tx, id); err == nil {
					if t.isHeld(r.Path) {
						continue // mid-rename: its old name is gone, the record isn't
					}
					if unsentUnder(tx, r) {
						// Not in the cloud because it hasn't uploaded. Told
						// it is gone, Finder would delete its own copy.
						continue
					}
					if err := remove(tx, r); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	t.listedMu.Lock()
	for _, l := range batch {
		if !l.partial {
			t.listed[l.rec.ID] = true
		}
	}
	t.listedMu.Unlock()
	return newDirs, nil
}

// Changed is told about a path the backend says changed. It forgets the
// VFS's cached listing and returns the folders to list again.
func (t *Tree) changedDirs(paths map[string]fs.EntryType) []string {
	root, err := t.V.Root()
	if err != nil {
		return nil
	}
	ids := map[string]bool{}
	for p, typ := range paths {
		root.ForgetPath(p, typ)
		parent := path.Dir(p)
		if parent == "." || parent == "/" {
			parent = ""
		}
		if r, err := t.S.ByPath(parent); err == nil {
			ids[r.ID] = true
		}
		if typ == fs.EntryDirectory {
			if r, err := t.S.ByPath(p); err == nil {
				ids[r.ID] = true
			}
		}
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	return out
}

// Watch follows changes made elsewhere (another Mac, the Drive website)
// until ctx ends. With a backend that reports changes it polls every
// poll and lists the whole drive again every full; without, it lists the
// whole drive every poll. onErr, when set, hears about failed syncs.
func (t *Tree) Watch(ctx context.Context, poll, full time.Duration, onErr func(error)) {
	report := func(err error) {
		if err != nil && onErr != nil && ctx.Err() == nil {
			onErr(err)
		}
	}
	var (
		pmu     sync.Mutex
		pending = map[string]fs.EntryType{}
		kick    = make(chan struct{}, 1)
	)
	notify := t.V.Fs().Features().ChangeNotify
	if notify != nil {
		intervals := make(chan time.Duration, 1)
		notify(ctx, func(p string, typ fs.EntryType) {
			pmu.Lock()
			pending[p] = typ
			pmu.Unlock()
			select {
			case kick <- struct{}{}:
			default:
			}
		}, intervals)
		intervals <- poll
		defer close(intervals)
	} else {
		full = poll * 10 // a listing of every folder, which some providers bill
	}
	tick := time.NewTicker(full)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			// Let a burst of changes settle.
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			pmu.Lock()
			batch := pending
			pending = map[string]fs.EntryType{}
			pmu.Unlock()
			report(t.SyncIDs(ctx, t.changedDirs(batch)...))
		case <-tick.C:
			if root, err := t.V.Root(); err == nil && notify == nil {
				root.ForgetAll()
			}
			report(t.SyncAll(ctx))
		}
	}
}

// Path returns the drive path for an ID.
func (t *Tree) Path(id string) (string, error) {
	r, err := t.S.Get(id)
	if err != nil {
		return "", err
	}
	if r.Parent == TrashID {
		return "", ErrNoSuchItem
	}
	return r.Path, nil
}

// Lookup returns the record at a decrypted path, listing the folders on
// the way that the store hasn't seen yet.
func (t *Tree) Lookup(ctx context.Context, p string) (*Record, error) {
	p = strings.Trim(path.Clean("/"+p), "/")
	if r, err := t.S.ByPath(p); err == nil {
		return r, nil
	}
	cur := RootID
	walked := ""
	for _, part := range strings.Split(p, "/") {
		walked = path.Join(walked, part)
		r, err := t.S.ByPath(walked)
		if err != nil {
			// Not known yet, or the folder changed since it was listed:
			// list it now and look again.
			if err := t.SyncIDs(ctx, cur); err != nil {
				return nil, err
			}
			if r, err = t.S.ByPath(walked); err != nil {
				return nil, err
			}
		}
		cur = r.ID
	}
	return t.S.ByPath(p)
}
