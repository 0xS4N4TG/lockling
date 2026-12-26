package storage

// Recently Deleted for storage that has no bin of its own (Cloudflare R2,
// Backblaze B2, Dropbox). A delete moves the encrypted files, on the
// provider's side, out of <top>/data into <top>/trash/<id>/, and a small
// record <top>/trash/<id>.json says what it was. Both live in the person's
// own bucket or folder, so every Mac sees the same Recently Deleted.
//
//	<top>/data/<encrypted path>              the drive
//	<top>/trash/<id>/<encrypted path>        what was deleted, same names
//	<top>/trash/<id>.json                    deletedAt, encrypted path, size
//
// The record holds no plain names: the path in it is the encrypted one,
// and names are decrypted with the vault key only to show them.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/gate"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
)

// TrashFolder is the folder next to "data" that holds deleted files.
const TrashFolder = "trash"

// TrashRetention is how long a deleted item stays before it is removed.
const TrashRetention = 30 * 24 * time.Hour

// trashKeyPrefix starts the keys that follow a deleted file in the signed
// file list. No encrypted path can start with it.
const trashKeyPrefix = "~trash/"

// trashWorkers is how many server-side moves run at once.
const trashWorkers = 8

var trashIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// trashRecord is the content of trash/<id>.json.
type trashRecord struct {
	Version   int       `json:"v"`
	Path      string    `json:"path"` // encrypted, inside data
	Dir       bool      `json:"dir"`
	Size      int64     `json:"size,omitempty"` // encrypted size of a file
	DeletedAt time.Time `json:"deletedAt"`
}

// TrashEntry is one item in Recently Deleted.
type TrashEntry struct {
	ID        string
	Path      string // encrypted path it had in the drive
	Dir       bool
	Size      int64 // encrypted size (0 for a folder)
	DeletedAt time.Time
}

// trashStore does the moving. The data and top folders are plain backend
// handles (below the encryption and the gate), so moves are server-side
// and the encrypted bytes never change.
type trashStore struct {
	data fs.Fs // <top>/data
	top  fs.Fs // <top>
	// flat is true for stores with no real folders (R2, B2): a folder
	// exists while something is in it.
	flat bool

	mu      sync.Mutex
	records map[string]*trashRecord
	tracker gate.Tracker
	now     func() time.Time
}

func newTrashStore(data, top fs.Fs, flat bool) *trashStore {
	return &trashStore{data: data, top: top, flat: flat, records: map[string]*trashRecord{}, now: time.Now}
}

func (s *trashStore) clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now()
}

func (s *trashStore) setTracker(t gate.Tracker) {
	s.mu.Lock()
	s.tracker = t
	s.mu.Unlock()
}

func (s *trashStore) getTracker() gate.Tracker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tracker
}

func newTrashID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func recordPath(id string) string { return path.Join(TrashFolder, id+".json") }
func itemRoot(id string) string   { return path.Join(TrashFolder, id) }
func itemKey(id string) string    { return trashKeyPrefix + id }
func trashKey(id, rel string) string {
	return trashKeyPrefix + id + "/" + rel
}

// ---- moving -------------------------------------------------------------

// ensureDir makes a folder, and is fine with it being there already (several
// moves into the same folder run at once).
func ensureDir(ctx context.Context, f fs.Fs, dir string) error {
	err := f.Mkdir(ctx, dir)
	if err == nil {
		return nil
	}
	if _, lerr := f.List(ctx, dir); lerr == nil {
		return nil
	}
	return err
}

// removeSource deletes the object a move copied from. B2 keeps older
// versions of a replaced file under the same name, and deleting the newest
// brings the next one back, so on B2 the name is deleted until it is gone.
func removeSource(ctx context.Context, src fs.Object) error {
	if err := src.Remove(ctx); err != nil {
		return err
	}
	f, ok := src.Fs().(fs.Fs)
	if !ok || !f.Features().BucketBased {
		return nil
	}
	for range 100 {
		o, err := f.NewObject(ctx, src.Remote())
		if err != nil {
			return nil
		}
		if err := o.Remove(ctx); err != nil {
			return err
		}
	}
	return nil
}

// moveObject moves a plain backend object into dst at remote, on the
// provider's side. src must not be a wrapped object.
func moveObject(ctx context.Context, src fs.Object, dst fs.Fs, remote string) error {
	feat := dst.Features()
	if feat.Move != nil {
		_, err := feat.Move(ctx, src, remote)
		return err
	}
	if feat.Copy != nil {
		if _, err := feat.Copy(ctx, src, remote); err != nil {
			return err
		}
		// A real delete: src is the backend's own object, not the
		// wrapper that sends deletes to the trash.
		return removeSource(ctx, src)
	}
	return fs.ErrorCantMove
}

// forEach runs fn for every item, trashWorkers at a time. It stops
// starting new items after the first error and returns it.
func forEach[T any](ctx context.Context, items []T, fn func(T) error) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	sem := make(chan struct{}, trashWorkers)
	for _, it := range items {
		mu.Lock()
		stop := first != nil
		mu.Unlock()
		if stop || ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(it T) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(it); err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}(it)
	}
	wg.Wait()
	if first == nil {
		first = ctx.Err()
	}
	return first
}

// walk lists everything under dir: the objects, the folders, and which
// folders hold nothing.
type tree struct {
	objects []fs.Object
	dirs    []string // every folder under dir, not dir itself
	empty   []string // folders with nothing in them
}

func walk(ctx context.Context, f fs.Fs, dir string) (*tree, error) {
	t := &tree{}
	var rec func(d string) error
	rec = func(d string) error {
		entries, err := f.List(ctx, d)
		if err != nil {
			return err
		}
		if len(entries) == 0 && d != dir {
			t.empty = append(t.empty, d)
		}
		for _, e := range entries {
			switch x := e.(type) {
			case fs.Object:
				t.objects = append(t.objects, x)
			case fs.Directory:
				t.dirs = append(t.dirs, x.Remote())
				if err := rec(x.Remote()); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return t, rec(dir)
}

// removeTree deletes a folder and everything in it for real.
func removeTree(ctx context.Context, f fs.Fs, dir string) error {
	if purge := f.Features().Purge; purge != nil {
		err := purge(ctx, dir)
		if err == nil || errors.Is(err, fs.ErrorDirNotFound) {
			return nil
		}
		return err
	}
	t, err := walk(ctx, f, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := forEach(ctx, t.objects, func(o fs.Object) error {
		err := o.Remove(ctx)
		if errors.Is(err, fs.ErrorObjectNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	rmdirs(ctx, f, t.dirs, dir)
	return nil
}

// rmdirs removes folders, the deepest first. Failures are ignored: a
// folder that can't go (something new in it) stays.
func rmdirs(ctx context.Context, f fs.Fs, dirs []string, root string) {
	all := append([]string(nil), dirs...)
	all = append(all, root)
	sort.Slice(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	for _, d := range all {
		_ = f.Rmdir(ctx, d)
	}
}

// ---- records ------------------------------------------------------------

func (s *trashStore) putRecord(ctx context.Context, id string, r *trashRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	remote := recordPath(id)
	src := object.NewStaticObjectInfo(remote, r.DeletedAt, int64(len(b)), true, nil, s.top)
	if _, err := s.top.Put(ctx, bytes.NewReader(b), src); err != nil {
		return err
	}
	s.mu.Lock()
	s.records[id] = r
	s.mu.Unlock()
	return nil
}

func (s *trashStore) dropRecord(ctx context.Context, id string) error {
	s.mu.Lock()
	delete(s.records, id)
	s.mu.Unlock()
	o, err := s.top.NewObject(ctx, recordPath(id))
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := o.Remove(ctx); err != nil && !errors.Is(err, fs.ErrorObjectNotFound) {
		return err
	}
	return nil
}

func (s *trashStore) record(ctx context.Context, id string) (*trashRecord, error) {
	if !trashIDPattern.MatchString(id) {
		return nil, fs.ErrorObjectNotFound
	}
	s.mu.Lock()
	r := s.records[id]
	s.mu.Unlock()
	if r != nil {
		return r, nil
	}
	o, err := s.top.NewObject(ctx, recordPath(id))
	if err != nil {
		return nil, err
	}
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 64<<10))
	if err != nil {
		return nil, err
	}
	var rec trashRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.Version != 1 || !validRecordPath(rec.Path) {
		return nil, fmt.Errorf("Recently Deleted record %s is damaged", id)
	}
	s.mu.Lock()
	s.records[id] = &rec
	s.mu.Unlock()
	return &rec, nil
}

// validRecordPath says whether a path from a record (which the storage
// provider could have written) is a plain relative path with no way out of
// the item's folder.
func validRecordPath(p string) bool {
	if p == "" || path.IsAbs(p) || path.Clean(p) != p || p == "." || strings.ContainsRune(p, '\\') || strings.ContainsRune(p, 0) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "" || seg == "." {
			return false
		}
	}
	return true
}

// ---- deleting -----------------------------------------------------------

// trashObject moves one file out of the drive into Recently Deleted. o is
// the backend's own object.
func (s *trashStore) trashObject(ctx context.Context, o fs.Object) error {
	rel := o.Remote()
	if path.Base(rel) == dirMarker {
		return o.Remove(ctx) // a folder marker, not a file anyone deleted
	}
	id := newTrashID()
	rec := &trashRecord{Version: 1, Path: rel, Size: o.Size(), DeletedAt: s.clock().UTC()}
	// The record goes first: whatever has moved can always be found.
	if err := s.putRecord(ctx, id, rec); err != nil {
		return err
	}
	if err := s.moveIn(ctx, id, o, rel); err != nil {
		_ = s.dropRecord(ctx, id)
		return err
	}
	if tr := s.getTracker(); tr != nil {
		key := trashKey(id, rel)
		tr.Moved(rel, key)
		tr.Removed(key)
	}
	return nil
}

func (s *trashStore) moveIn(ctx context.Context, id string, o fs.Object, rel string) error {
	dst := path.Join(itemRoot(id), rel)
	if !s.flat {
		if err := ensureDir(ctx, s.top, path.Dir(dst)); err != nil {
			return err
		}
	}
	return moveObject(ctx, o, s.top, dst)
}

// trashDir moves a folder and everything in it into Recently Deleted.
func (s *trashStore) trashDir(ctx context.Context, dir string) error {
	if dir == "" {
		return errors.New("the whole drive can't be deleted at once")
	}
	t, err := walk(ctx, s.data, dir)
	if err != nil {
		return err
	}
	// A folder with no files in it has nothing to bring back.
	files := 0
	for _, o := range t.objects {
		if path.Base(o.Remote()) != dirMarker {
			files++
		}
	}
	if files == 0 {
		if err := forEach(ctx, t.objects, func(o fs.Object) error { return o.Remove(ctx) }); err != nil {
			return err
		}
		rmdirs(ctx, s.data, t.dirs, dir)
		return nil
	}
	id := newTrashID()
	rec := &trashRecord{Version: 1, Path: dir, Dir: true, DeletedAt: s.clock().UTC()}
	if err := s.putRecord(ctx, id, rec); err != nil {
		return err
	}
	// Empty folders have no file to carry them along.
	for _, d := range t.empty {
		if err := ensureDir(ctx, s.top, path.Join(itemRoot(id), d)); err != nil {
			return s.undo(ctx, id, nil, err)
		}
	}
	var mu sync.Mutex
	var moved []fs.Object
	err = forEach(ctx, t.objects, func(o fs.Object) error {
		if err := s.moveIn(ctx, id, o, o.Remote()); err != nil {
			return err
		}
		mu.Lock()
		moved = append(moved, o)
		mu.Unlock()
		return nil
	})
	if err != nil {
		return s.undo(ctx, id, moved, err)
	}
	rmdirs(ctx, s.data, t.dirs, dir)
	if tr := s.getTracker(); tr != nil {
		key := trashKey(id, dir)
		tr.DirMoved(dir, key)
		tr.Purged(key)
	}
	return nil
}

// undo puts back what a failed delete had moved, and forgets the record
// when nothing is left in Recently Deleted for it.
func (s *trashStore) undo(ctx context.Context, id string, moved []fs.Object, cause error) error {
	ctx = context.WithoutCancel(ctx)
	left := false
	for _, o := range moved {
		back, err := s.top.NewObject(ctx, path.Join(itemRoot(id), o.Remote()))
		if err != nil {
			left = true
			continue
		}
		if err := moveObject(ctx, back, s.data, o.Remote()); err != nil {
			left = true
		}
	}
	if !left {
		_ = removeTree(ctx, s.top, itemRoot(id))
		_ = s.dropRecord(ctx, id)
	}
	return cause
}

// ---- the wrapper the drive sees -----------------------------------------

// trashFs sits between the gate and the backend. A file or folder the drive
// deletes is moved into Recently Deleted instead of being removed.
type trashFs struct {
	fs.Fs
	s        *trashStore
	features *fs.Features
}

func newTrashFs(ctx context.Context, s *trashStore) *trashFs {
	t := &trashFs{Fs: s.data, s: s}
	t.features = (&fs.Features{CanHaveEmptyDirectories: true}).Fill(ctx, t).Mask(ctx, s.data).WrapsFs(t, s.data)
	t.features.Purge = t.Purge
	t.features.Move = nil
	if s.data.Features().Move != nil || s.data.Features().Copy != nil {
		// Without a native move a rename is a copy and a real delete of
		// the old file, never a trip through Recently Deleted.
		t.features.Move = t.Move
	}
	return t
}

// Features returns the backend's features, with Purge and Move that go
// through Recently Deleted.
func (t *trashFs) Features() *fs.Features { return t.features }

// UnWrap returns the backend.
func (t *trashFs) UnWrap() fs.Fs { return t.Fs }

func (t *trashFs) wrap(o fs.Object) fs.Object {
	if o == nil {
		return nil
	}
	if w, ok := o.(*trashObject); ok {
		return w
	}
	return &trashObject{Object: o, t: t}
}

func (t *trashFs) wrapEntries(entries fs.DirEntries) fs.DirEntries {
	for i, e := range entries {
		if o, ok := e.(fs.Object); ok {
			entries[i] = t.wrap(o)
		}
	}
	return entries
}

func unwrapTrash(o fs.Object) fs.Object {
	if w, ok := o.(*trashObject); ok {
		return w.Object
	}
	return o
}

// List lists a folder.
func (t *trashFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	entries, err := t.Fs.List(ctx, dir)
	return t.wrapEntries(entries), err
}

// ListR lists recursively.
func (t *trashFs) ListR(ctx context.Context, dir string, cb fs.ListRCallback) error {
	do := t.Fs.Features().ListR
	return do(ctx, dir, func(entries fs.DirEntries) error { return cb(t.wrapEntries(entries)) })
}

// NewObject finds an object.
func (t *trashFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	o, err := t.Fs.NewObject(ctx, remote)
	if err != nil {
		return nil, err
	}
	return t.wrap(o), nil
}

// Put uploads a new object.
func (t *trashFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o, err := t.Fs.Put(ctx, in, src, options...)
	if err != nil {
		return nil, err
	}
	return t.wrap(o), nil
}

// PutStream uploads an object of unknown size.
func (t *trashFs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o, err := t.Fs.Features().PutStream(ctx, in, src, options...)
	if err != nil {
		return nil, err
	}
	return t.wrap(o), nil
}

// Copy copies on the server side.
func (t *trashFs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	do := t.Fs.Features().Copy
	if do == nil {
		return nil, fs.ErrorCantCopy
	}
	o, err := do(ctx, unwrapTrash(src), remote)
	if err != nil {
		return nil, err
	}
	return t.wrap(o), nil
}

// Move moves on the server side.
func (t *trashFs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	raw := unwrapTrash(src)
	if do := t.Fs.Features().Move; do != nil {
		o, err := do(ctx, raw, remote)
		if err != nil {
			return nil, err
		}
		return t.wrap(o), nil
	}
	cp := t.Fs.Features().Copy
	if cp == nil {
		return nil, fs.ErrorCantMove
	}
	o, err := cp(ctx, raw, remote)
	if err != nil {
		return nil, err
	}
	if err := removeSource(ctx, raw); err != nil {
		return nil, err
	}
	return t.wrap(o), nil
}

// DirMove moves a folder on the server side.
func (t *trashFs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	if s, ok := src.(*trashFs); ok {
		src = s.Fs
	}
	do := t.Fs.Features().DirMove
	if do == nil {
		return fs.ErrorCantDirMove
	}
	return do(ctx, src, srcRemote, dstRemote)
}

// Purge deletes a folder: its files go to Recently Deleted.
func (t *trashFs) Purge(ctx context.Context, dir string) error {
	return t.s.trashDir(ctx, dir)
}

// CleanUp removes what the backend keeps for itself (old versions).
func (t *trashFs) CleanUp(ctx context.Context) error { return t.Fs.Features().CleanUp(ctx) }

// About returns storage use.
func (t *trashFs) About(ctx context.Context) (*fs.Usage, error) { return t.Fs.Features().About(ctx) }

// ChangeNotify passes on change notifications.
func (t *trashFs) ChangeNotify(ctx context.Context, fn func(string, fs.EntryType), poll <-chan time.Duration) {
	t.Fs.Features().ChangeNotify(ctx, fn, poll)
}

// DirCacheFlush flushes the backend's folder cache.
func (t *trashFs) DirCacheFlush() { t.Fs.Features().DirCacheFlush() }

// MergeDirs merges duplicate folders.
func (t *trashFs) MergeDirs(ctx context.Context, dirs []fs.Directory) error {
	return t.Fs.Features().MergeDirs(ctx, dirs)
}

// PublicLink makes a public link.
func (t *trashFs) PublicLink(ctx context.Context, remote string, expire fs.Duration, unlink bool) (string, error) {
	return t.Fs.Features().PublicLink(ctx, remote, expire, unlink)
}

// MkdirMetadata makes a folder with metadata.
func (t *trashFs) MkdirMetadata(ctx context.Context, dir string, metadata fs.Metadata) (fs.Directory, error) {
	return t.Fs.Features().MkdirMetadata(ctx, dir, metadata)
}

// DirSetModTime sets a folder's modification time.
func (t *trashFs) DirSetModTime(ctx context.Context, dir string, modTime time.Time) error {
	return t.Fs.Features().DirSetModTime(ctx, dir, modTime)
}

// Shutdown flushes the backend.
func (t *trashFs) Shutdown(ctx context.Context) error { return t.Fs.Features().Shutdown(ctx) }

// trashObject is a file whose Remove goes to Recently Deleted.
type trashObject struct {
	fs.Object
	t *trashFs
}

// Fs returns the wrapper.
func (o *trashObject) Fs() fs.Info { return o.t }

// UnWrap returns the backend's object.
func (o *trashObject) UnWrap() fs.Object { return o.Object }

// Remove moves the file to Recently Deleted.
func (o *trashObject) Remove(ctx context.Context) error {
	return o.t.s.trashObject(ctx, o.Object)
}

// ID returns the backend's ID for the file, when it has one.
func (o *trashObject) ID() string {
	if do, ok := o.Object.(fs.IDer); ok {
		return do.ID()
	}
	return ""
}

// MimeType returns the content type, when the backend has one.
func (o *trashObject) MimeType(ctx context.Context) string {
	if do, ok := o.Object.(fs.MimeTyper); ok {
		return do.MimeType(ctx)
	}
	return ""
}

var (
	_ fs.Fs              = (*trashFs)(nil)
	_ fs.Object          = (*trashObject)(nil)
	_ fs.IDer            = (*trashObject)(nil)
	_ fs.ObjectUnWrapper = (*trashObject)(nil)
)

// ---- what the app uses -----------------------------------------------

// Trash is Recently Deleted for a drive on R2, B2 or Dropbox.
type Trash struct {
	s     *trashStore
	names *names

	mu sync.Mutex
	// busy says whether a plain path is taken by something the drive has
	// not uploaded yet.
	busy func(plain string) (exists, dir bool)
}

// SetBusy tells Restore about files that are in the drive but not uploaded
// yet (the file layer knows them), so it keeps clear of their names.
func (t *Trash) SetBusy(busy func(plain string) (exists, dir bool)) {
	t.mu.Lock()
	t.busy = busy
	t.mu.Unlock()
}

// SetClock replaces the clock that stamps deletes and judges expiry (tests).
func (t *Trash) SetClock(now func() time.Time) {
	t.s.mu.Lock()
	t.s.now = now
	t.s.mu.Unlock()
}

// List returns what is in Recently Deleted, newest first.
func (t *Trash) List(ctx context.Context) ([]TrashEntry, error) {
	entries, err := t.s.top.List(ctx, TrashFolder)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if o, ok := e.(fs.Object); ok {
			if id, ok := strings.CutSuffix(path.Base(o.Remote()), ".json"); ok && trashIDPattern.MatchString(id) {
				ids = append(ids, id)
			}
		}
	}
	var mu sync.Mutex
	out := make([]TrashEntry, 0, len(ids))
	err = forEach(ctx, ids, func(id string) error {
		r, err := t.s.record(ctx, id)
		if errors.Is(err, fs.ErrorObjectNotFound) {
			return nil // deleted while listing
		}
		if err != nil {
			log.Printf("trash: %v", err)
			return nil
		}
		mu.Lock()
		out = append(out, TrashEntry{ID: id, Path: r.Path, Dir: r.Dir, Size: r.Size, DeletedAt: r.DeletedAt})
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DeletedAt.Equal(out[j].DeletedAt) {
			return out[i].DeletedAt.After(out[j].DeletedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// PlainPath decrypts the path an item had in the drive.
func (t *Trash) PlainPath(e TrashEntry) (string, error) {
	if e.Dir {
		return t.names.decDir(e.Path)
	}
	return t.names.decFile(e.Path)
}

// OpenPlain reads a deleted file as it was in the drive.
func (t *Trash) OpenPlain(ctx context.Context, id string) (io.ReadCloser, error) {
	r, err := t.s.record(ctx, id)
	if err != nil {
		return nil, err
	}
	rc, err := t.Open(ctx, id)
	if err != nil {
		return nil, err
	}
	return t.names.decrypt(r.Path, rc)
}

// Open reads the encrypted bytes of a deleted file. The file is checked
// against the signed file list before any of it is returned.
func (t *Trash) Open(ctx context.Context, id string) (io.ReadCloser, error) {
	r, err := t.s.record(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.Dir {
		return nil, errors.New("a folder has no content to read")
	}
	o, err := t.s.top.NewObject(ctx, path.Join(itemRoot(id), r.Path))
	if err != nil {
		return nil, err
	}
	tracker := t.s.getTracker()
	if tracker == nil {
		return o.Open(ctx)
	}
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	header := make([]byte, gate.HeaderSize)
	n, _ := io.ReadFull(rc, header)
	if err := tracker.CheckTrashed(trashKey(id, r.Path), header[:n], o.Size()); err != nil {
		rc.Close()
		return nil, errNotRestored{err}
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(header[:n]), rc), rc}, nil
}

// DeleteForever removes an item from Recently Deleted for good.
func (t *Trash) DeleteForever(ctx context.Context, id string) error {
	if _, err := t.s.record(ctx, id); err != nil {
		return err
	}
	// The files first and the record last: if this stops halfway the
	// item is still listed and can be deleted again.
	if err := removeTree(ctx, t.s.top, itemRoot(id)); err != nil {
		return err
	}
	// Its place in the signed list is used up, so nothing put back under
	// this ID later can be restored.
	if tr := t.s.getTracker(); tr != nil {
		tr.Discarded(itemKey(id))
	}
	return t.s.dropRecord(ctx, id)
}

// PurgeExpired removes the items deleted more than TrashRetention ago. It
// returns how many it removed.
func (t *Trash) PurgeExpired(ctx context.Context) (int, error) {
	items, err := t.List(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := t.s.clock().Add(-TrashRetention)
	var old []string
	for _, it := range items {
		if it.DeletedAt.Before(cutoff) {
			old = append(old, it.ID)
		}
	}
	var mu sync.Mutex
	n := 0
	err = forEach(ctx, old, func(id string) error {
		if err := t.DeleteForever(ctx, id); err != nil {
			return err
		}
		mu.Lock()
		n++
		mu.Unlock()
		return nil
	})
	return n, err
}

// Restore puts an item back where it was and returns the plain path it
// came back to. Nothing in the drive is overwritten: a file that has the
// same name now keeps its name, and the restored one gets "(restored)".
func (t *Trash) Restore(ctx context.Context, id string) (string, error) {
	rec, err := t.s.record(ctx, id)
	if err != nil {
		return "", err
	}
	root := itemRoot(id)
	tr, err := walk(ctx, t.s.top, root)
	if err != nil {
		return "", err
	}
	// The files must be the ones the record says (they are named by their
	// original path), so a record can't send a file somewhere else.
	type job struct {
		obj fs.Object
		rel string
	}
	var jobs []job
	for _, o := range tr.objects {
		rel := strings.TrimPrefix(o.Remote(), root+"/")
		if rel != rec.Path && !strings.HasPrefix(rel, rec.Path+"/") {
			return "", fmt.Errorf("Recently Deleted item %s is damaged", id)
		}
		jobs = append(jobs, job{o, rel})
	}
	if len(jobs) == 0 && len(tr.empty) == 0 && !rec.Dir {
		return "", fs.ErrorObjectNotFound
	}

	// Where the item itself goes.
	dstRoot := rec.Path
	idx := t.newIndex()
	taken, err := idx.kind(ctx, rec.Path)
	if err != nil {
		return "", err
	}
	if taken != entryNone && !(rec.Dir && taken == entryDir) {
		if dstRoot, err = t.freeName(ctx, idx, rec.Path, rec.Dir); err != nil {
			return "", err
		}
	}
	rebase := func(rel string) string { return dstRoot + strings.TrimPrefix(rel, rec.Path) }

	// Folders that were empty come back as folders.
	for _, d := range tr.empty {
		if err := ensureDir(ctx, t.s.data, rebase(strings.TrimPrefix(d, root+"/"))); err != nil {
			return "", err
		}
	}
	if rec.Dir && len(jobs) == 0 {
		if err := ensureDir(ctx, t.s.data, dstRoot); err != nil {
			return "", err
		}
	}
	tracker := t.s.getTracker()
	err = forEach(ctx, jobs, func(j job) error {
		dst := rebase(j.rel)
		isMarker := path.Base(j.rel) == dirMarker
		// Inside a folder that is merged back, a name in use is kept.
		n, err := idx.kind(ctx, dst)
		if err != nil {
			return err
		}
		if n != entryNone {
			if isMarker {
				return j.obj.Remove(ctx) // the folder is there already
			}
			if dst, err = t.freeName(ctx, idx, dst, false); err != nil {
				return err
			}
		}
		idx.claim(dst, entryFile)
		if !t.s.flat {
			if err := ensureDir(ctx, t.s.data, parentOf(dst)); err != nil {
				return err
			}
		}
		if tracker != nil && !isMarker {
			header, err := readHeader(ctx, j.obj)
			if err != nil {
				return err
			}
			if err := tracker.Restored(trashKey(id, j.rel), dst, header, j.obj.Size()); err != nil {
				return errNotRestored{err}
			}
		}
		if err := moveObject(ctx, j.obj, t.s.data, dst); err != nil {
			if tracker != nil && !isMarker {
				tracker.Removed(dst)
			}
			return err
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	// Whatever is left of the item (folders) goes, then the record.
	if err := removeTree(ctx, t.s.top, root); err != nil {
		log.Printf("trash: couldn't tidy %s: %v", root, err)
	}
	if tracker != nil {
		tracker.Discarded(itemKey(id))
	}
	if err := t.s.dropRecord(ctx, id); err != nil {
		return "", err
	}
	if rec.Dir {
		return t.names.decDir(dstRoot)
	}
	return t.names.decFile(dstRoot)
}

// errNotRestored says a deleted file didn't match the signed file list.
type errNotRestored struct{ cause error }

func (e errNotRestored) Error() string {
	return "this file isn't the one that was deleted (it changed in storage), so it wasn't restored"
}

func (e errNotRestored) Unwrap() error { return e.cause }

func readHeader(ctx context.Context, o fs.Object) ([]byte, error) {
	rc, err := o.Open(ctx, &fs.RangeOption{Start: 0, End: gate.HeaderSize - 1})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b := make([]byte, gate.HeaderSize)
	n, _ := io.ReadFull(rc, b)
	return b[:n], nil
}

const (
	entryNone = iota
	entryFile
	entryDir
)

// dirIndex remembers what the drive had in each folder when a restore
// looked, so restoring a folder of many files lists each folder once.
type dirIndex struct {
	t  *Trash
	mu sync.Mutex
	m  map[string]map[string]int // folder -> name -> entryFile / entryDir
}

func (t *Trash) newIndex() *dirIndex {
	return &dirIndex{t: t, m: map[string]map[string]int{}}
}

func parentOf(p string) string {
	d := path.Dir(p)
	if d == "." {
		return ""
	}
	return d
}

// kind says what is at p in the drive now.
func (x *dirIndex) kind(ctx context.Context, p string) (int, error) {
	dir := parentOf(p)
	x.mu.Lock()
	names, ok := x.m[dir]
	x.mu.Unlock()
	if !ok {
		entries, err := x.t.s.data.List(ctx, dir)
		if err != nil && !errors.Is(err, fs.ErrorDirNotFound) {
			return entryNone, err
		}
		names = map[string]int{}
		for _, e := range entries {
			if _, isDir := e.(fs.Directory); isDir {
				names[path.Base(e.Remote())] = entryDir
			} else {
				names[path.Base(e.Remote())] = entryFile
			}
		}
		x.mu.Lock()
		if again, ok := x.m[dir]; ok {
			names = again
		} else {
			x.m[dir] = names
		}
		x.mu.Unlock()
	}
	x.mu.Lock()
	k := names[path.Base(p)]
	x.mu.Unlock()
	if k == entryNone && path.Base(p) != dirMarker {
		x.t.mu.Lock()
		busy := x.t.busy
		x.t.mu.Unlock()
		plain, err := x.t.names.decFile(p)
		if busy != nil && err == nil {
			if exists, dir := busy(plain); exists && dir {
				return entryDir, nil
			} else if exists {
				return entryFile, nil
			}
		}
	}
	return k, nil
}

// claim notes that p is now taken.
func (x *dirIndex) claim(p string, kind int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if names, ok := x.m[parentOf(p)]; ok {
		names[path.Base(p)] = kind
	}
}

// freeName returns p with its last name changed to "name (restored)" (or
// "(restored 2)" and so on) so that nothing in the drive has it.
func (t *Trash) freeName(ctx context.Context, x *dirIndex, p string, dir bool) (string, error) {
	parent := parentOf(p)
	plain, err := t.names.decLeaf(p, dir)
	if err != nil {
		return "", err
	}
	stem, ext := plain, ""
	if !dir {
		ext = path.Ext(plain)
		stem = strings.TrimSuffix(plain, ext)
	}
	for n := 1; n < 1000; n++ {
		label := " (restored)"
		if n > 1 {
			label = fmt.Sprintf(" (restored %d)", n)
		}
		name := stem + label + ext
		cand := path.Join(parent, t.names.encLeaf(p, name, dir))
		kind, err := x.kind(ctx, cand)
		if err != nil {
			return "", err
		}
		if kind == entryNone {
			return cand, nil
		}
	}
	return "", errors.New("couldn't find a free name to restore it under")
}
