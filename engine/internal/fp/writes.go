package fp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscache/writeback"
	bolt "go.etcd.io/bbolt"
)

// ErrVersionChanged means the item changed since the version the caller
// based its change on.
var ErrVersionChanged = errors.New("the item changed since this version")

// ErrExists means something with that name is already in the folder.
var ErrExists = errors.New("an item with that name already exists")

// ErrNoRoom means Google Drive has no space for the file.
var ErrNoRoom = errors.New("Google Drive is full")

// Bin is the Drive bin, for items in Finder's Trash.
type Bin interface {
	// Entries lists the bin with decrypted names.
	Entries(ctx context.Context) ([]BinEntry, error)
	Restore(ctx context.Context, driveID string) error
	DeleteForever(ctx context.Context, driveID string) error
}

// BinReader is an optional Bin that can read a file in the bin, decrypted.
// Items in the bin have no path, so they can't be read through the VFS.
type BinReader interface {
	OpenBin(ctx context.Context, driveID string) (io.ReadCloser, error)
}

// BinPlacer is an optional Bin that says where Restore put an item, for
// bins that keep no object IDs (R2, B2, Dropbox). Without it the item
// comes back wherever the next listing finds it.
type BinPlacer interface {
	RestoredPath(driveID string) (string, bool)
}

// BinEntry is one item in the Drive bin.
type BinEntry struct {
	DriveID string
	Name    string
	Dir     bool
	Size    int64
	Trashed time.Time
	// Origin is the path the item had before it was deleted, when the bin
	// knows it. It matches a deleted item to the record the item had
	// while the bin had no ID for it yet.
	Origin string
}

// Options are the parts of a Tree that come from the engine.
type Options struct {
	Bin Bin // nil: no bin (local test backend)
	// SyncBinAfterTrash lists the bin again after items were deleted: for
	// a bin whose IDs are made by the delete itself, not known before.
	SyncBinAfterTrash bool
	Room              func(n int64) error // nil: no quota check
	HostName          string              // for conflicted copies
	Now               func() time.Time
}

// SetOptions sets what the engine provides.
func (t *Tree) SetOptions(o Options) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.HostName == "" {
		o.HostName = "this Mac"
	}
	t.opt = o
}

func (t *Tree) now() time.Time {
	if t.opt.Now == nil {
		return time.Now()
	}
	return t.opt.Now()
}

// conflictName returns a free name for a conflicted copy of name in dir.
func (t *Tree) conflictName(dir, name string) string {
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	host := t.opt.HostName
	if host == "" {
		host = "this Mac"
	}
	base := fmt.Sprintf("%s (conflicted copy, %s, %s)", stem, host, t.now().Format("2006-01-02 1504"))
	return t.freeName(dir, base, ext)
}

func (t *Tree) freeName(dir, stem, ext string) string {
	for i := 1; ; i++ {
		n := stem + ext
		if i > 1 {
			n = fmt.Sprintf("%s %d%s", stem, i, ext)
		}
		if _, err := t.V.Stat(join(dir, n)); err != nil {
			return n
		}
	}
}

func (t *Tree) parentDir(id string) (*Record, error) {
	if id == "" {
		id = RootID
	}
	p, err := t.S.Get(id)
	if err != nil {
		return nil, err
	}
	if !p.Dir || p.Parent == TrashID || p.ID == TrashID {
		return nil, fmt.Errorf("%w: not a folder in the drive", ErrNoSuchItem)
	}
	return p, nil
}

func validName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%q isn't a valid name", name)
	}
	return nil
}

// writeFile writes body to p through the VFS, so it goes through the
// cache and the upload gate like any other write.
func (t *Tree) writeFile(p string, body io.Reader, size int64, mod time.Time) error {
	if t.opt.Room != nil && size > 0 {
		if err := t.opt.Room(size); err != nil {
			return err
		}
	}
	h, err := t.V.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(h, body); err != nil {
		_ = h.Close()
		return err
	}
	if err := h.Close(); err != nil {
		return err
	}
	if !mod.IsZero() {
		if n, err := t.V.Stat(p); err == nil {
			_ = n.SetModTime(mod)
		}
	}
	return nil
}

// bump makes sure a record's content version moved after a write, even
// when size and time came out the same.
func (t *Tree) bump(id string, before uint64) (*Record, error) {
	var out *Record
	err := t.S.db.Update(func(tx *bolt.Tx) error {
		r, err := getRecord(tx, id)
		if err != nil {
			return err
		}
		if r.Gen == before {
			r.Gen++
			if err := putRecord(tx, r, r.Path); err != nil {
				return err
			}
			if err := journal(tx, r.ID, false); err != nil {
				return err
			}
		}
		out = r
		return nil
	})
	return out, err
}

// Renew gives files a new content version without changing them, so the
// system drops whatever it saved for the old one. IDs that aren't files in
// the drive are skipped. It returns how many files it renewed.
func (t *Tree) Renew(ids []string) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++ // a sync listing taken before this is stale
	n := 0
	err := t.S.db.Update(func(tx *bolt.Tx) error {
		for _, id := range ids {
			r, err := getRecord(tx, id)
			if errors.Is(err, ErrNoSuchItem) {
				continue
			}
			if err != nil {
				return err
			}
			if r.Dir || r.Parent == TrashID {
				continue
			}
			r.Gen++
			if err := putRecord(tx, r, r.Path); err != nil {
				return err
			}
			if err := journal(tx, r.ID, false); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// CreateFile adds a new file to a folder. If the name is taken it is
// saved as a conflicted copy instead, never over the other file.
func (t *Tree) CreateFile(ctx context.Context, parent, name string, body io.Reader, size int64, mod time.Time) (*Record, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	defer t.mu.Unlock()
	dir, err := t.parentDir(parent)
	if err != nil {
		return nil, err
	}
	if _, err := t.V.Stat(join(dir.Path, name)); err == nil {
		name = t.conflictName(dir.Path, name)
	}
	p := join(dir.Path, name)
	delete(t.tomb, p) // a new item at a just-deleted path is real
	if err := t.writeFile(p, body, size, mod); err != nil {
		return nil, err
	}
	if err := t.noteWritten(ctx, dir, name); err != nil {
		return nil, err
	}
	return t.S.ByPath(p)
}

// noteWritten records the one child of dir that was just written or made.
// Listing the whole folder again after every new file made adding n files
// to a folder cost n*n. Call with mu held.
func (t *Tree) noteWritten(ctx context.Context, dir *Record, name string) error {
	n, err := t.V.Stat(join(dir.Path, name))
	if err != nil {
		return err
	}
	_, err = t.apply([]listing{{rec: dir, entries: []entry{nodeEntry(ctx, n)}, partial: true}})
	return err
}

// WriteContent replaces a file's content. When base isn't the current
// content version the new content is kept as a conflicted copy next to
// it and the file itself is left alone; conflict then names the copy.
func (t *Tree) WriteContent(ctx context.Context, id, base string, body io.Reader, size int64, mod time.Time) (r *Record, conflict *Record, err error) {
	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	defer t.mu.Unlock()
	cur, err := t.S.Get(id)
	if err != nil {
		return nil, nil, err
	}
	if cur.Dir || cur.Parent == TrashID {
		return nil, nil, fmt.Errorf("%w: not a file in the drive", ErrNoSuchItem)
	}
	dir, err := t.parentDir(cur.Parent)
	if err != nil {
		return nil, nil, err
	}
	if base != "" && base != cur.ContentVersion {
		name := t.conflictName(dir.Path, cur.Name)
		p := join(dir.Path, name)
		delete(t.tomb, p) // a new item at a just-deleted path is real
		if err := t.writeFile(p, body, size, mod); err != nil {
			return nil, nil, err
		}
		if err := t.noteWritten(ctx, dir, name); err != nil {
			return nil, nil, err
		}
		c, err := t.S.ByPath(p)
		if err != nil {
			return nil, nil, err
		}
		now, err := t.S.Get(id)
		return now, c, err
	}
	if err := t.writeFile(cur.Path, body, size, mod); err != nil {
		return nil, nil, err
	}
	if err := t.noteWritten(ctx, dir, cur.Name); err != nil {
		return nil, nil, err
	}
	r, err = t.bump(id, cur.Gen)
	return r, nil, err
}

// MakeDir creates a folder, or returns the one already there. The Drive
// call runs without mu, with the path held, so copying a folder tree into
// Finder doesn't stop every other request for one round trip per folder.
func (t *Tree) MakeDir(ctx context.Context, parent, name string) (*Record, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	var (
		dir *Record
		p   string
		err error
	)
	for {
		if dir, err = t.parentDir(parent); err != nil {
			t.mu.Unlock()
			return nil, err
		}
		p = join(dir.Path, name)
		if !t.isHeld(p) {
			break
		}
		t.held.Wait()
	}
	delete(t.tomb, p) // a new item at a just-deleted path is real
	t.hold[p]++
	t.mu.Unlock()

	if n, serr := t.V.Stat(p); serr == nil {
		if !n.IsDir() {
			err = ErrExists
		}
	} else {
		err = t.V.Mkdir(p, 0o700)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++
	t.unhold(p)
	if err != nil {
		return nil, err
	}
	if err := t.noteWritten(ctx, dir, name); err != nil {
		return nil, err
	}
	return t.S.ByPath(p)
}

// Change is what POST /fp/item may change on an existing item.
type ItemChange struct {
	Parent  *string    `json:"parent,omitempty"`
	Name    *string    `json:"name,omitempty"`
	ModTime *time.Time `json:"modTime,omitempty"`
}

// Update renames, moves, trashes or restores an item. The ID stays.
func (t *Tree) Update(ctx context.Context, id string, c ItemChange) (*Record, error) {
	if id == RootID || id == TrashID {
		return nil, errors.New("the drive's top folder and the bin can't be changed")
	}
	cur, err := t.S.Get(id)
	if err != nil {
		return nil, err
	}
	parent := cur.Parent
	if c.Parent != nil && *c.Parent != "" {
		parent = *c.Parent
	}
	name := cur.Name
	if c.Name != nil {
		name = *c.Name
		if err := validName(name); err != nil {
			return nil, err
		}
	}
	switch {
	case parent == TrashID && cur.Parent != TrashID:
		if t.opt.Bin == nil {
			return nil, badRequest{errors.New("this storage provider only supports permanent deletion")}
		}
		if err := t.Trash(ctx, id); err != nil {
			return nil, err
		}
		return t.S.Get(id)
	case cur.Parent == TrashID && parent != TrashID:
		return t.restore(ctx, cur, parent, name)
	case cur.Parent == TrashID:
		return cur, nil // renaming inside the bin isn't supported; keep as is
	}

	if parent != cur.Parent || name != cur.Name {
		if err := t.move(id, parent, name); err != nil {
			return nil, err
		}
		if cur, err = t.S.Get(id); err != nil {
			return nil, err
		}
	}
	if c.ModTime != nil && !cur.Dir && cur.Parent != TrashID && !c.ModTime.Equal(cur.ModTime) {
		// Setting the time is a Drive call for an uploaded file: no mu.
		if n, err := t.V.Stat(cur.Path); err == nil {
			_ = n.SetModTime(*c.ModTime)
		}
		t.mu.Lock()
		t.writeGen++
		err := error(nil)
		if dir, derr := t.parentDir(cur.Parent); derr == nil {
			if now, gerr := t.S.Get(id); gerr == nil && now.Parent == dir.ID {
				err = t.noteWritten(ctx, dir, now.Name)
			}
		}
		t.mu.Unlock()
		if err != nil && !errors.Is(err, vfs.ENOENT) {
			return nil, err
		}
	}
	return t.S.Get(id)
}

// move renames or moves an item. Drive's move runs without mu: both the
// old and the new path are held meanwhile, so listings leave the record
// alone and a second change to it waits.
func (t *Tree) move(id, parent, name string) error {
	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	var (
		dir    *Record
		op, np string
	)
	for {
		cur, err := t.S.Get(id)
		if err == nil && cur.Parent == TrashID {
			err = ErrNoSuchItem
		}
		if err == nil {
			dir, err = t.parentDir(parent)
		}
		if err == nil && (dir.ID == cur.ID || strings.HasPrefix(dir.Path+"/", cur.Path+"/")) {
			err = errors.New("a folder can't go inside itself")
		}
		if err != nil {
			t.mu.Unlock()
			return err
		}
		op, np = cur.Path, join(dir.Path, name)
		if op == np {
			t.mu.Unlock()
			return nil // someone else already put it there
		}
		if !t.isHeld(op) && !t.isHeld(np) {
			break
		}
		t.held.Wait()
	}
	if other, err := t.S.ByPath(np); err == nil && other.ID != id {
		t.mu.Unlock()
		return ErrExists
	}
	t.hold[op]++
	t.hold[np]++
	t.mu.Unlock()

	var err error
	if _, serr := t.V.Stat(np); serr == nil && !strings.EqualFold(np, op) {
		err = ErrExists
	} else if t.renameFn != nil {
		err = t.renameFn(op, np)
	} else {
		err = t.V.Rename(op, np)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++
	t.unhold(op, np)
	if err != nil {
		return err
	}
	return t.S.db.Update(func(tx *bolt.Tx) error {
		r, err := getRecord(tx, id)
		if err != nil || r.Parent == TrashID || r.Path != op {
			return nil // changed under us; the next listing settles it
		}
		if err := unlink(tx, r); err != nil {
			return err
		}
		r.Parent, r.Name, r.Path = dir.ID, name, np
		if err := putRecord(tx, r, op); err != nil {
			return err
		}
		if r.Dir {
			if err := repath(tx, r); err != nil {
				return err
			}
		}
		return journal(tx, r.ID, false)
	})
}

// removeWorkers is how many Drive calls a delete makes at once. Drive's
// per-user quota takes that easily, and rclone's pacer backs off if not.
const removeWorkers = 8

// slot runs fn holding one of sem's slots.
func slot(sem chan struct{}, fn func() error) error {
	sem <- struct{}{}
	defer func() { <-sem }()
	return fn()
}

// uploadingUnder says whether a file at p or below it is waiting to upload
// or uploading. When it can't tell, it says yes.
func uploadingUnder(ctx context.Context, v *vfs.VFS, p string) bool {
	if pendingUploads(v) == 0 {
		return false
	}
	call := rc.Calls.Get("vfs/queue")
	if call == nil {
		return true
	}
	out, err := call.Fn(ctx, rc.Params{"fs": fs.ConfigString(v.Fs())})
	if err != nil {
		return true
	}
	q, ok := out["queue"].([]writeback.QueueInfo)
	if !ok {
		return true
	}
	for _, it := range q {
		name := strings.Trim(it.Name, "/")
		if p == "" || name == p || strings.HasPrefix(name, p+"/") {
			return true
		}
	}
	return false
}

func pendingUploads(v *vfs.VFS) int {
	dc, ok := v.Stats()["diskCache"].(rc.Params)
	if !ok {
		return 1 // unknown: assume busy
	}
	n := 0
	for _, k := range []string{"uploadsInProgress", "uploadsQueued"} {
		switch x := dc[k].(type) {
		case int:
			n += x
		case int64:
			n += int(x)
		default:
			return 1
		}
	}
	return n
}

// RemovePath deletes a file or folder from the drive, into the Drive bin.
//
// A folder goes in one Drive call (the backend's purge, which the
// integrity list records as every file under it being deleted), and comes
// back whole on restore. That skips the VFS, so it is only used when no
// file under the folder is still uploading; otherwise, and for backends
// without purge, every file is removed through the VFS, removeWorkers at
// a time. sem bounds the Drive calls across everything sharing it; nil
// makes one for this call.
func RemovePath(ctx context.Context, v *vfs.VFS, p string, sem chan struct{}) error {
	if sem == nil {
		sem = make(chan struct{}, removeWorkers)
	}
	var n vfs.Node
	err := slot(sem, func() (err error) { n, err = v.Stat(p); return })
	if err != nil {
		return err
	}
	if !n.IsDir() {
		return slot(sem, n.Remove)
	}
	d, ok := n.(*vfs.Dir)
	if !ok {
		return slot(sem, n.RemoveAll)
	}
	if purge := v.Fs().Features().Purge; purge != nil && p != "" && !uploadingUnder(ctx, v, p) {
		err := slot(sem, func() error { return purge(ctx, p) })
		if err == nil || errors.Is(err, fs.ErrorDirNotFound) {
			forgetDir(v, p)
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		// Anything else: fall back to removing file by file.
	}
	return removeDir(d, sem)
}

// forgetDir drops a folder the backend no longer has from the VFS.
func forgetDir(v *vfs.VFS, p string) {
	root, err := v.Root()
	if err != nil {
		return
	}
	parent := path.Dir(p)
	if parent == "." || parent == "/" {
		parent = ""
	}
	var pd *vfs.Dir
	if parent == "" {
		pd = root
	} else if n, err := v.Stat(parent); err == nil {
		pd, _ = n.(*vfs.Dir)
	}
	root.ForgetPath(p, fs.EntryDirectory)
	if pd != nil {
		pd.DelVirtual(path.Base(p)) // hidden now; the next listing confirms it
	}
}

// removeDir empties a folder through the VFS and removes it. Each folder
// gets a goroutine, but only the Drive calls hold a slot, so a deep tree
// can't use up the slots waiting on its own children.
func removeDir(d *vfs.Dir, sem chan struct{}) error {
	var nodes vfs.Nodes
	err := slot(sem, func() (err error) { nodes, err = d.ReadDirAll(); return })
	if err != nil {
		return err
	}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	for _, n := range nodes {
		wg.Add(1)
		go func(n vfs.Node) {
			defer wg.Done()
			var err error
			if sub, ok := n.(*vfs.Dir); ok {
				err = removeDir(sub, sem)
			} else {
				err = slot(sem, n.Remove)
			}
			if err != nil && !errors.Is(err, vfs.ENOENT) {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return slot(sem, d.Remove)
}

// Trash moves an item to the Drive bin. It keeps its ID and shows in
// Finder's Trash; what was inside a folder comes back on restore.
func (t *Tree) Trash(ctx context.Context, id string) error {
	return t.TrashMany(ctx, []string{id})[id]
}

// TrashMany moves several items to the Drive bin. All of them leave the
// store at once (one transaction), so Finder and the app stop showing
// them right away; the Drive calls then run removeWorkers at a time. It
// returns the items that failed, by ID. A failed or cancelled item's
// tombstone is lifted, so the next listing shows it again.
func (t *Tree) TrashMany(ctx context.Context, ids []string) map[string]error {
	errs := map[string]error{}
	type job struct{ id, path string }
	var jobs []job

	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if id == RootID || id == TrashID {
			errs[id] = errors.New("the drive's top folder and the bin can't be deleted")
			continue
		}
		cur, err := t.settled(id)
		if err != nil {
			errs[id] = err
			continue
		}
		if cur.Parent != TrashID {
			jobs = append(jobs, job{id, cur.Path})
		}
	}
	now := t.now()
	err := t.S.db.Update(func(tx *bolt.Tx) error {
		for _, j := range jobs {
			r, err := getRecord(tx, j.id)
			if err != nil {
				continue // inside a folder that went in this same batch
			}
			// Without a bin (the local test backend) deleting is final.
			if t.opt.Bin == nil {
				err = remove(tx, r)
			} else {
				err = toBin(tx, r, now)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		until := time.Now().Add(tombFor)
		for _, j := range jobs {
			t.tomb[j.path] = until
		}
	}
	t.mu.Unlock()
	if err != nil {
		for _, j := range jobs {
			errs[j.id] = err
		}
		return errs
	}

	// Drive work happens without mu: every Finder request needs mu.
	sem := make(chan struct{}, removeWorkers)
	var (
		wg  sync.WaitGroup
		emu sync.Mutex
	)
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			if err := t.removeRemote(ctx, j.path, sem); err != nil {
				emu.Lock()
				errs[j.id] = err
				emu.Unlock()
			}
		}(j)
	}
	wg.Wait()
	if t.opt.Bin != nil && t.opt.SyncBinAfterTrash && len(jobs) > 0 {
		_ = t.SyncBin(ctx)
	}
	return errs
}

// settled returns the record once no rename of it is running. Call with
// mu held.
func (t *Tree) settled(id string) (*Record, error) {
	for {
		r, err := t.S.Get(id)
		if err != nil {
			return nil, err
		}
		if r.Parent == TrashID || !t.isHeld(r.Path) {
			return r, nil
		}
		t.held.Wait()
	}
}

// tombFor is how long a deleted path stays hidden from listings while
// Drive catches up.
const tombFor = 2 * time.Minute

// removeRemote deletes p from the drive. If that fails, the tombstone is
// lifted so the next listing shows the item again (safer than losing it).
func (t *Tree) removeRemote(ctx context.Context, p string, sem chan struct{}) error {
	err := ctx.Err()
	if err == nil {
		err = RemovePath(ctx, t.V, p, sem)
	}
	if err != nil && !errors.Is(err, vfs.ENOENT) {
		t.mu.Lock()
		delete(t.tomb, p)
		t.mu.Unlock()
		return err
	}
	return nil
}

// toBin moves a record under the bin, dropping what was inside it.
func toBin(tx *bolt.Tx, r *Record, when time.Time) error {
	if r.Dir {
		for _, kid := range childIDs(tx, r.ID) {
			if c, err := getRecord(tx, kid); err == nil {
				if err := remove(tx, c); err != nil {
					return err
				}
			}
		}
		_ = tx.Bucket(bKids).DeleteBucket([]byte(r.ID))
	}
	if err := unlink(tx, r); err != nil {
		return err
	}
	r.Parent, r.Origin, r.Path, r.Trashed = TrashID, r.Path, "", when
	if err := putRecord(tx, r, ""); err != nil {
		return err
	}
	return journal(tx, r.ID, false)
}

// Delete removes an item. In the drive that means the Drive bin (as
// Recently Deleted always did); in the bin it means gone for good.
func (t *Tree) Delete(ctx context.Context, id, base string) error {
	cur, err := t.S.Get(id)
	if err != nil {
		return err
	}
	if base != "" && base != cur.ContentVersion && base != cur.MetaVersion {
		return ErrVersionChanged
	}
	if cur.Parent == TrashID {
		if t.opt.Bin == nil || cur.DriveID == "" {
			return errors.New("this item can't be deleted for good from here")
		}
		if err := t.opt.Bin.DeleteForever(ctx, cur.DriveID); err != nil {
			return err
		}
		t.mu.Lock()
		t.writeGen++ // a sync listing taken before this is stale
		defer t.mu.Unlock()
		return t.S.db.Update(func(tx *bolt.Tx) error {
			r, err := getRecord(tx, id)
			if err != nil {
				return nil
			}
			return remove(tx, r)
		})
	}
	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	if cur, err = t.settled(id); err != nil || cur.Parent == TrashID {
		t.mu.Unlock()
		return nil // gone, or binned, while this waited
	}
	p := cur.Path
	err = t.S.db.Update(func(tx *bolt.Tx) error {
		r, err := getRecord(tx, id)
		if err != nil {
			return nil
		}
		return remove(tx, r)
	})
	if err == nil {
		t.tomb[p] = time.Now().Add(tombFor)
	}
	t.mu.Unlock()
	if err != nil {
		return err
	}
	return t.removeRemote(ctx, p, nil)
}

func (t *Tree) restore(ctx context.Context, cur *Record, parent, name string) (*Record, error) {
	if t.opt.Bin == nil || cur.DriveID == "" {
		return nil, errors.New("this item can't be restored from here")
	}
	if err := t.opt.Bin.Restore(ctx, cur.DriveID); err != nil {
		return nil, err
	}
	// A bin with no object IDs can't match the record to the restored
	// item by ID, so the record is put where the item went.
	if bp, ok := t.opt.Bin.(BinPlacer); ok {
		if p, ok := bp.RestoredPath(cur.DriveID); ok {
			t.placeRestored(cur, p)
		}
	}
	// Drive puts it back where it was. List the whole drive so the
	// record moves there with its ID (matched by Drive ID).
	if root, err := t.V.Root(); err == nil {
		root.ForgetAll()
	}
	if err := t.SyncAll(ctx); err != nil {
		return nil, err
	}
	r, err := t.S.Get(cur.ID)
	if err != nil {
		return nil, err
	}
	if r.Parent == TrashID {
		return r, nil
	}
	// Then move it to where Finder dropped it, if that's elsewhere.
	if r.Parent != parent || r.Name != name {
		return t.Update(ctx, r.ID, ItemChange{Parent: &parent, Name: &name})
	}
	return r, nil
}

// placeRestored moves the bin record cur to path p, where its item has just
// been put back, so it keeps its ID. The next listing fills in the rest.
func (t *Tree) placeRestored(cur *Record, p string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	parent, err := t.S.ByPath(parentPath(p))
	if p == "" || err != nil {
		return
	}
	parentID := parent.ID
	t.unbury(p)
	t.unbury(cur.Origin)
	_ = t.S.db.Update(func(tx *bolt.Tx) error {
		if id := tx.Bucket(bPaths).Get([]byte(p)); id != nil {
			return nil // something is already there; the listing sorts it out
		}
		r, err := getRecord(tx, cur.ID)
		if err != nil || r.Parent != TrashID {
			return nil
		}
		if err := unlink(tx, r); err != nil {
			return err
		}
		if r.DriveID != "" {
			if id := tx.Bucket(bDrive).Get([]byte(r.DriveID)); string(id) == r.ID {
				if err := tx.Bucket(bDrive).Delete([]byte(r.DriveID)); err != nil {
					return err
				}
			}
		}
		r.Parent, r.Name, r.Path, r.DriveID, r.Origin, r.Trashed = parentID, path.Base(p), p, "", "", time.Time{}
		if err := putRecord(tx, r, ""); err != nil {
			return err
		}
		return journal(tx, r.ID, false)
	})
}

func parentPath(p string) string {
	d := path.Dir(p)
	if d == "." || d == "/" {
		return ""
	}
	return d
}

// SyncBin brings the bin's items in step with the Drive bin.
func (t *Tree) SyncBin(ctx context.Context) error {
	if t.opt.Bin == nil {
		return nil
	}
	entries, err := t.opt.Bin.Entries(ctx)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	return t.S.db.Update(func(tx *bolt.Tx) error {
		keep := map[string]bool{}
		// Items this Mac sent to the bin have a record from before the
		// bin knew their ID; they are matched to the bin's entries by
		// the path they had.
		inBin := map[string]bool{}
		for _, e := range entries {
			inBin[e.DriveID] = true
		}
		unbound := map[string][]string{}
		for _, id := range childIDs(tx, TrashID) {
			if r, err := getRecord(tx, id); err == nil && r.Origin != "" && !inBin[r.DriveID] {
				unbound[r.Origin] = append(unbound[r.Origin], id)
			}
		}
		for _, e := range entries {
			if e.DriveID == "" {
				continue
			}
			// Google reports no trash time for My Drive: keep the time
			// this Mac recorded, or first saw the item in the bin.
			known := !e.Trashed.IsZero()
			if id := tx.Bucket(bDrive).Get([]byte(e.DriveID)); id != nil {
				r, err := getRecord(tx, string(id))
				if err == nil {
					keep[r.ID] = true
					if !known {
						e.Trashed = r.Trashed
						if e.Trashed.IsZero() {
							e.Trashed = now
						}
					}
					if r.Parent != TrashID {
						if err := toBin(tx, r, e.Trashed); err != nil {
							return err
						}
						continue
					}
					if r.Name != e.Name || !r.Trashed.Equal(e.Trashed) {
						if err := unlink(tx, r); err != nil {
							return err
						}
						r.Name, r.Trashed = e.Name, e.Trashed
						if err := putRecord(tx, r, ""); err != nil {
							return err
						}
						if err := journal(tx, r.ID, false); err != nil {
							return err
						}
					}
					continue
				}
			}
			if ids := unbound[e.Origin]; e.Origin != "" && len(ids) > 0 {
				unbound[e.Origin] = ids[1:]
				if r, err := getRecord(tx, ids[0]); err == nil {
					if err := unlink(tx, r); err != nil {
						return err
					}
					if r.DriveID != "" {
						if id := tx.Bucket(bDrive).Get([]byte(r.DriveID)); string(id) == r.ID {
							if err := tx.Bucket(bDrive).Delete([]byte(r.DriveID)); err != nil {
								return err
							}
						}
					}
					if !known {
						e.Trashed = r.Trashed
						if e.Trashed.IsZero() {
							e.Trashed = now
						}
					}
					r.DriveID, r.Name, r.Dir, r.Size, r.Trashed, r.ModTime = e.DriveID, e.Name, e.Dir, e.Size, e.Trashed, e.Trashed
					if err := putRecord(tx, r, ""); err != nil {
						return err
					}
					if err := journal(tx, r.ID, false); err != nil {
						return err
					}
					keep[r.ID] = true
					continue
				}
			}
			if !known {
				e.Trashed = now
			}
			r := &Record{ID: newID(), Parent: TrashID, Name: e.Name, Dir: e.Dir, Size: e.Size, ModTime: e.Trashed,
				DriveID: e.DriveID, Gen: 1, Trashed: e.Trashed, Origin: e.Origin}
			if err := putRecord(tx, r, ""); err != nil {
				return err
			}
			if err := journal(tx, r.ID, false); err != nil {
				return err
			}
			keep[r.ID] = true
		}
		for _, id := range childIDs(tx, TrashID) {
			if keep[id] {
				continue
			}
			if r, err := getRecord(tx, id); err == nil {
				if err := remove(tx, r); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SetPinned sets Keep Downloaded on an item.
func (t *Tree) SetPinned(id string, keep bool) (*Record, error) {
	var out *Record
	err := t.S.db.Update(func(tx *bolt.Tx) error {
		r, err := getRecord(tx, id)
		if err != nil {
			return err
		}
		out = r
		if r.Pinned == keep {
			return nil
		}
		r.Pinned = keep
		if err := putRecord(tx, r, r.Path); err != nil {
			return err
		}
		return journal(tx, r.ID, false)
	})
	return out, err
}
