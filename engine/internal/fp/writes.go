package fp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
	bolt "go.etcd.io/bbolt"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// ErrVersionChanged means the item changed since the version the caller
// based its change on.
var ErrVersionChanged = errors.New("the item changed since this version")

// ErrExists means something with that name is already in the folder.
var ErrExists = errors.New("an item with that name already exists")

// ErrNoRoom means Google Drive has no space for the file.
var ErrNoRoom = errors.New("your cloud storage is full")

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
	// Queue takes every file saved in Finder until the cloud has it. nil in
	// tests that write through the VFS.
	Queue *queue.Queue
	// Hold stops uploads of anything at or under these paths until release
	// is called. Call it without mu.
	Hold func(paths ...string) (release func())
	// NameFits refuses a path the provider can't store, before Finder is
	// told that the file is saved.
	NameFits func(p string) error
	// Plain says whether files at a path are stored without encryption, and
	// Fixed whether it is that folder itself. nil: there is none.
	Plain, Fixed func(p string) bool
	// ReadOnly: files at a path can be read and deleted, but not changed.
	ReadOnly func(p string) bool
	// Exposed is told what moved to where it isn't encrypted.
	Exposed func(name string)
	// Stayed is told that something moved, but its old copy couldn't be
	// deleted; plain says that it is the one that isn't encrypted.
	Stayed func(name string, plain bool)
	// KeepOld: the cloud keeps no older versions, so a backup puts the one
	// it replaces in the bin.
	KeepOld bool
	// HandoffDir: see Handoff. "" for none.
	HandoffDir string
	// HasSame says whether the cloud has this content at e.Path.
	HasSame func(ctx context.Context, e queue.Entry, at string) (bool, error)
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

// Host is this Mac's name in names of files.
func (t *Tree) Host() string {
	return strings.NewReplacer("/", "-", "\x00", "").Replace(t.opt.HostName)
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
	return t.freeName(dir, stem, fmt.Sprintf(" (conflicted copy, %s, %s)", host, t.now().Format("2006-01-02 1504")), ext)
}

// freeName returns a name in dir that nothing has: stem, what was added to
// it, a number if needed, and ext. A name that gets too long for the Mac or
// the provider that way loses the end of its stem, or it could never upload.
func (t *Tree) freeName(dir, stem, added, ext string) string {
	if stem == "" || len(ext) > 32 {
		stem, ext = stem+ext, "" // a hidden file, or just a dot in a long name
	}
	for _, added := range []string{added, ""} { // "": deep in a path that is full
		for i := 1; ; i++ {
			end := added + ext
			if i > 1 {
				end = fmt.Sprintf("%s %d%s", added, i, ext)
			}
			n, ok := t.shorten(dir, stem, end)
			if !ok {
				break
			}
			if !t.taken(join(dir, n)) {
				return n
			}
		}
	}
	return stem + added + ext
}

// shorten cuts stem until the name fits.
func (t *Tree) shorten(dir, stem, end string) (string, bool) {
	for r := []rune(stem); len(r) > 0; r = r[:len(r)-1] {
		n := string(r) + end
		if len(n) <= 255 && t.fits(join(dir, n)) == nil {
			return n, true
		}
	}
	return "", false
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

// fits is validName for a whole path, with the provider's limits.
func (t *Tree) fits(p string) error {
	if t.opt.NameFits == nil {
		return nil
	}
	return t.opt.NameFits(p)
}

func validName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%q isn't a valid name", name)
	}
	return nil
}

// writeVFS writes body to p through the VFS (without an upload queue).
func (t *Tree) writeVFS(p string, body io.Reader, mod time.Time) error {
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
	r, err := t.createFile(ctx, parent, name, body, size, mod)
	if err != nil {
		return nil, err
	}
	return r, t.settle()
}

func (t *Tree) createFile(ctx context.Context, parent, name string, body io.Reader, size int64, mod time.Time) (*Record, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	in, err := t.receive(name, body, size, mod)
	if err != nil {
		return nil, err
	}
	defer in.discard()
	isSame := ""
	if dir, err := t.parentDir(parent); err == nil && t.same(ctx, join(dir.Path, name), in) {
		isSame = join(dir.Path, name)
	}
	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	defer t.mu.Unlock()
	dir, err := t.parentDir(parent)
	if err != nil {
		return nil, err
	}
	if t.taken(join(dir.Path, name)) {
		if isSame == join(dir.Path, name) {
			if err := t.noteWritten(ctx, dir, name); err != nil {
				return nil, err
			}
			return t.S.ByPath(isSame)
		}
		name = t.conflictName(dir.Path, name)
	}
	p := join(dir.Path, name)
	delete(t.tomb, p) // a new item at a just-deleted path is real
	if err := t.fits(p); err != nil {
		return nil, err
	}
	if err := t.writeFile(p, in, ""); err != nil {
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
	p := join(dir.Path, name)
	var e entry
	q, queued := t.queued(p)
	if queued {
		e = queuedEntry(q)
	} else {
		n, err := t.V.Stat(p)
		if err != nil {
			return err
		}
		e = nodeEntry(ctx, n)
	}
	if _, err := t.apply([]listing{{rec: dir, entries: []entry{e}, partial: true}}); err != nil {
		return err
	}
	if queued {
		return t.setQueued(p, q.Waiting(), true)
	}
	return nil
}

// WriteContent replaces a file's content. When base isn't the current
// content version the new content is kept as a conflicted copy next to
// it and the file itself is left alone; conflict then names the copy.
func (t *Tree) WriteContent(ctx context.Context, id, base string, body io.Reader, size int64, mod time.Time) (r *Record, conflict *Record, err error) {
	r, conflict, err = t.writeContent(ctx, id, base, body, size, mod)
	if err != nil {
		return nil, nil, err
	}
	return r, conflict, t.settle()
}

func (t *Tree) writeContent(ctx context.Context, id, base string, body io.Reader, size int64, mod time.Time) (r *Record, conflict *Record, err error) {
	cur, err := t.S.Get(id)
	if err != nil {
		return nil, nil, err
	}
	in, err := t.receive(cur.Name, body, size, mod)
	if err != nil {
		return nil, nil, err
	}
	defer in.discard()
	isSame := ""
	if base != "" && base != cur.ContentVersion && t.same(ctx, cur.Path, in) {
		isSame = cur.Path // sent again: this Mac's own edit is there already
	}
	t.mu.Lock()
	t.writeGen++ // a sync listing taken before this is stale
	defer t.mu.Unlock()
	if cur, err = t.settled(id); err != nil {
		return nil, nil, err
	}
	if isSame != "" && isSame == cur.Path && cur.Parent != TrashID {
		return cur, nil, nil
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
		if err := t.fits(p); err != nil {
			return nil, nil, err
		}
		if err := t.writeFile(p, in, ""); err != nil {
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
	version := t.cloudVersion(ctx, cur)
	if _, ok := t.queued(cur.Path); cur.Unsent && !ok && version != "" {
		// Sent again from Finder's copy after the queue lost it. What it
		// was an edit of went with the queue.
		version = queue.Unknown
	}
	if err := t.writeFile(cur.Path, in, version); err != nil {
		return nil, nil, err
	}
	if err := t.noteWritten(ctx, dir, cur.Name); err != nil {
		return nil, nil, err
	}
	r, err = t.bump(id, cur.Gen)
	return r, nil, err
}

// mkdirWait is how long a new folder may take.
var mkdirWait = 25 * time.Second

// ErrOffline means the cloud didn't answer in time.
var ErrOffline = errors.New("the cloud storage can't be reached right now")

// waitHeld waits until a held path is let go, or d has passed. Call with mu
// held.
func (t *Tree) waitHeld(d time.Duration) {
	timer := time.AfterFunc(d, func() {
		t.mu.Lock()
		t.held.Broadcast()
		t.mu.Unlock()
	})
	t.held.Wait()
	timer.Stop()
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
	began := time.Now()
	for {
		if dir, err = t.parentDir(parent); err != nil {
			t.mu.Unlock()
			return nil, err
		}
		p = join(dir.Path, name)
		if !t.isHeld(p) {
			break
		}
		if time.Since(began) > mkdirWait {
			t.mu.Unlock()
			return nil, ErrOffline // an earlier try still runs
		}
		t.waitHeld(time.Second)
	}
	if err := t.fits(p); err != nil {
		t.mu.Unlock()
		return nil, err
	}
	delete(t.tomb, p) // a new item at a just-deleted path is real
	t.hold[p]++
	t.mu.Unlock()

	// Without a network this takes many minutes to fail. Finder then stands
	// still; told that the cloud can't be reached it tries again by itself.
	made := make(chan error, 1)
	go func() {
		var err error
		if n, serr := t.V.Stat(p); serr == nil {
			if !n.IsDir() {
				err = ErrExists
			}
		} else {
			err = t.V.Mkdir(p, 0o700)
		}
		t.mu.Lock()
		t.writeGen++
		t.unhold(p)
		t.mu.Unlock()
		made <- err
	}()
	select {
	case err = <-made:
	case <-time.After(mkdirWait):
		return nil, ErrOffline
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++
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
	if (parent != cur.Parent || name != cur.Name) && t.fixed(cur.Path) {
		return nil, ErrFixed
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
		q, ok := t.queued(cur.Path)
		if ok {
			if err := t.opt.Queue.SetModTime(cur.Path, *c.ModTime); err != nil {
				return nil, err
			}
			if !q.Waiting() {
				Forget(t.V, cur.Path) // it uploaded without the VFS
			}
		}
		if !ok || !q.Waiting() {
			if n, err := t.V.Stat(cur.Path); err == nil {
				_ = n.SetModTime(*c.ModTime)
			}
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
	if err := t.fits(np); err != nil {
		t.mu.Unlock()
		return err
	}
	t.hold[op]++
	t.hold[np]++
	t.mu.Unlock()

	across := t.across(op, np)
	var err error
	if across {
		ctx, cancel := context.WithTimeout(context.Background(), acrossTime)
		err = t.moveAcross(ctx, op, np)
		cancel()
	} else {
		err = t.moveStored(op, np)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++
	t.unhold(op, np)
	if err != nil {
		return err
	}
	if across && t.plain(np) && t.opt.Exposed != nil {
		t.opt.Exposed(name)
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
		if across {
			if err := anew(tx, r); err != nil {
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

// RemovePath deletes a file or folder from the drive, into the Drive bin.
//
// A folder goes in one Drive call (the backend's purge, which the
// integrity list records as every file under it being deleted), and comes
// back whole on restore. Uploads into it must be held off meanwhile. For
// backends without purge every file is removed through the VFS,
// removeWorkers at a time. sem bounds the Drive calls across everything sharing it; nil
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
	if purge := v.Fs().Features().Purge; purge != nil && p != "" {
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
	type job struct {
		id, path string
		was      []*Record
	}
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
		if err == nil && cur.Parent != TrashID && t.fixed(cur.Path) {
			err = ErrFixed
		}
		if err != nil {
			errs[id] = err
			continue
		}
		if cur.Parent != TrashID {
			jobs = append(jobs, job{id: id, path: cur.Path})
		}
	}
	now := t.now()
	err := t.S.db.Update(func(tx *bolt.Tx) error {
		for i, j := range jobs {
			r, err := getRecord(tx, j.id)
			if err != nil {
				continue // inside a folder that went in this same batch
			}
			jobs[i].was = withInside(tx, r)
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
				t.putBack(j.path, j.was)
				emu.Lock()
				errs[j.id] = err
				emu.Unlock()
				return
			}
			t.bindQueued(j.id, j.path)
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
		err = RemoveQueued(ctx, t.V, p, sem, t.opt)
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
	base = strings.TrimSuffix(base, "-w")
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
	if t.fixed(cur.Path) {
		t.mu.Unlock()
		return ErrFixed
	}
	p := cur.Path
	var was []*Record
	err = t.S.db.Update(func(tx *bolt.Tx) error {
		r, err := getRecord(tx, id)
		if err != nil {
			return nil
		}
		was = withInside(tx, r)
		return remove(tx, r)
	})
	if err == nil {
		t.tomb[p] = time.Now().Add(tombFor)
	}
	t.mu.Unlock()
	if err != nil {
		return err
	}
	if err := t.removeRemote(ctx, p, nil); err != nil {
		t.putBack(p, was)
		return err
	}
	return nil
}

// withInside returns r and the records inside it, outer ones first.
func withInside(tx *bolt.Tx, r *Record) []*Record {
	c := *r
	out := []*Record{&c}
	if r.Dir {
		for _, id := range childIDs(tx, r.ID) {
			if kid, err := getRecord(tx, id); err == nil {
				out = append(out, withInside(tx, kid)...)
			}
		}
	}
	return out
}

// putBack shows an item again that couldn't be deleted, with what is in it.
// Without this it would look lost until the whole drive is listed. Part of a
// folder may be gone all the same, so it is listed too.
func (t *Tree) putBack(p string, was []*Record) {
	if len(was) == 0 {
		return
	}
	t.mu.Lock()
	t.writeGen++
	t.unbury(p)
	err := t.S.db.Update(func(tx *bolt.Tx) error {
		for _, r := range was {
			if tx.Bucket(bPaths).Get([]byte(r.Path)) != nil {
				continue // something is there again
			}
			if up, err := getRecord(tx, r.Parent); err != nil || !up.Dir || up.Parent == TrashID {
				continue
			}
			if now, err := getRecord(tx, r.ID); err == nil { // in the bin
				if err := unlink(tx, now); err != nil {
					return err
				}
			}
			if err := putRecord(tx, r, ""); err != nil {
				return err
			}
			if err := journal(tx, r.ID, false); err != nil {
				return err
			}
		}
		return nil
	})
	t.mu.Unlock()
	if err != nil {
		log.Printf("show an item again that couldn't be deleted: %v", err)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		Forget(t.V, p)
		ids := []string{was[0].Parent}
		if was[0].Dir {
			ids = append(ids, was[0].ID)
		}
		_ = t.sync(ctx, ids, false)
	}()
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
