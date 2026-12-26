package fp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
	bolt "go.etcd.io/bbolt"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// The drive as Finder sees it is what the cloud lists plus what is in the
// upload queue. This file puts the two together.

// ErrUnsent means a file's content hasn't uploaded and isn't in the queue
// either. Finder's own copy is the only one left (see Unsent).
var ErrUnsent = errors.New("this file hasn't uploaded; only Finder's copy has its content")

// QueuedBin starts the bin ID of a file that was deleted before it uploaded.
// The upload queue keeps it, because the cloud's bin can't.
const QueuedBin = "queue:"

// bindQueued gives the bin record of such a file its ID, so that it can be
// put back at once.
func (t *Tree) bindQueued(id, p string) {
	if t.opt.Queue == nil {
		return
	}
	for _, q := range t.opt.Queue.Bin() {
		if q.Path != p {
			continue
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		_ = t.S.db.Update(func(tx *bolt.Tx) error {
			r, err := getRecord(tx, id)
			if err != nil || r.Parent != TrashID || r.Dir {
				return nil
			}
			r.DriveID = QueuedBin + q.ID
			return putRecord(tx, r, "")
		})
		return
	}
}

// queued returns the file in the upload queue for a path.
func (t *Tree) queued(p string) (queue.Entry, bool) {
	if t.opt.Queue == nil {
		return queue.Entry{}, false
	}
	return t.opt.Queue.At(p)
}

func queuedEntry(q queue.Entry) entry {
	e := entry{Name: path.Base(q.Path), Size: q.Size, ModTime: q.ModTime, queued: true, unsent: q.Waiting()}
	if q.Cloud != nil {
		e.ModTime, e.DriveID, e.MD5, e.Tag = q.Cloud.ModTime, q.Cloud.DriveID, q.Cloud.MD5, q.Cloud.Tag
	}
	return e
}

// withQueued adds the queue's files to a folder's listing. A file in both is
// shown as the queue has it, since that is the newer one.
func (t *Tree) withQueued(dir string, stored []entry, err error) ([]entry, error) {
	files, dirs := t.opt.Queue.In(dir)
	if err != nil && (!errors.Is(err, vfs.ENOENT) || len(files)+len(dirs) == 0) {
		return nil, err
	}
	at := make(map[string]int, len(stored))
	for i, e := range stored {
		at[e.Name] = i
	}
	for _, q := range files {
		e := queuedEntry(q)
		if Junk(e.Name) {
			continue
		}
		if i, ok := at[e.Name]; ok && !stored[i].Dir {
			if e.DriveID == "" {
				e.DriveID = stored[i].DriveID
			}
			stored[i] = e
		} else if !ok {
			stored = append(stored, e)
		}
	}
	for _, d := range dirs {
		if Junk(d) {
			continue
		}
		if _, ok := at[d]; !ok {
			stored = append(stored, entry{Name: d, Dir: true, queued: true})
		}
	}
	return stored, nil
}

// Node is one file or folder.
type Node struct {
	Name    string
	Dir     bool
	Size    int64
	ModTime time.Time
	Queued  bool // the content is on this Mac, in the upload queue
}

// Stat describes the file or folder at a path.
func (t *Tree) Stat(p string) (Node, error) {
	if q, ok := t.queued(p); ok {
		e := queuedEntry(q)
		return Node{Name: e.Name, Size: e.Size, ModTime: e.ModTime, Queued: true}, nil
	}
	n, err := t.V.Stat(p)
	if err != nil {
		if errors.Is(err, vfs.ENOENT) && p != "" && t.opt.Queue != nil && t.opt.Queue.Under(p) {
			return Node{Name: path.Base(p), Dir: true}, nil
		}
		return Node{}, err
	}
	return Node{Name: n.Name(), Dir: n.IsDir(), Size: n.Size(), ModTime: n.ModTime()}, nil
}

// ReadDir lists a folder by name.
func (t *Tree) ReadDir(ctx context.Context, p string) ([]Node, error) {
	list, err := t.list(ctx, p)
	if err != nil {
		return nil, err
	}
	out := make([]Node, 0, len(list))
	for _, e := range list {
		out = append(out, Node{Name: e.Name, Dir: e.Dir, Size: e.Size, ModTime: e.ModTime, Queued: e.queued && !e.Dir})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// File is an open file of the drive.
type File interface {
	io.Reader
	io.ReaderAt
	io.Closer
}

// Open opens a file for reading: from the upload queue while it is there.
func (t *Tree) Open(p string) (File, int64, error) {
	if q, ok := t.queued(p); ok {
		f, err := os.Open(t.opt.Queue.File(q))
		if err == nil {
			return f, q.Size, nil
		}
		if q.Waiting() || !errors.Is(err, os.ErrNotExist) {
			return nil, 0, err
		}
		// Released between the two: the cloud has it.
	}
	if t.twin(p) {
		return t.openStored(p)
	}
	h, err := t.V.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return nil, 0, err
	}
	fi, err := h.Stat()
	if err != nil {
		_ = h.Close()
		return nil, 0, err
	}
	return h, fi.Size(), nil
}

// taken says whether something is at a path already, or under a name the
// Mac's disk takes for the same.
func (t *Tree) taken(p string) bool {
	if t.twin(p) {
		return true
	}
	_, err := t.Stat(p)
	if err == nil {
		return true
	}
	if t.opt.Queue == nil {
		return false
	}
	_, err = t.S.ByPath(p)
	return err == nil
}

// ---- saving -------------------------------------------------------------

// incoming is a file being saved. With a queue its content is on disk, whole
// and checked, before anything in the drive changes: a copy that breaks off
// halfway never becomes a cut-short file or replaces a good one.
type incoming struct {
	staged *queue.Staged
	body   io.Reader // without a queue
	size   int64
	mod    time.Time
}

// spare is how much disk space must stay free after a file is saved: little
// for a note, more for what could fill the disk.
func spare(size int64) int64 {
	if size < 16<<20 {
		return 256 << 20
	}
	return 1 << 30
}

// Handoff is a file on this Mac to save by moving it, instead of reading it
// from a request (see queue.StageMoved).
type Handoff struct{ Path string }

func (Handoff) Read([]byte) (int, error) { return 0, errors.New("a handed-over file isn't read") }

// Original is a file on this Mac to save a copy of. It is left as it is.
type Original struct {
	Path string
	Seen Seen // as it was found; once copied, as the copy has it
}

// Seen tells one version of a file on this Mac from another. Changed moves
// with every change, also when the size and the time were put back after it.
type Seen struct {
	Size             int64
	ModTime, Changed time.Time
}

func (*Original) Read([]byte) (int, error) { return 0, errors.New("an original isn't read") }

func (r *Record) from(s Seen) string {
	return fmt.Sprintf("%d:%d:%d:%d", r.Gen, s.Size, s.ModTime.UnixNano(), s.Changed.UnixNano())
}

// Copied says whether the drive has this version of a file at p already.
func (t *Tree) Copied(p string, s Seen) bool {
	r, err := t.S.ByPath(p)
	if err != nil || r.Dir || r.Size != s.Size {
		return false
	}
	if _, ok := t.queued(p); r.Unsent && !ok {
		return false // the queue lost it, and no one else would send it again
	}
	if r.From != "" {
		return r.From == r.from(s)
	}
	// From another run of Lockling. The cloud may have kept the time.
	d := r.ModTime.Unix() - s.ModTime.Unix()
	return d >= -1 && d <= 1
}

// LostUnder returns the files at or under p that are in neither the cloud
// nor the queue.
func (t *Tree) LostUnder(p string) (paths []string, err error) {
	list, err := t.Unsent()
	for _, r := range list {
		if queue.Inside(r.Path, p) {
			paths = append(paths, r.Path)
		}
	}
	return paths, err
}

// ErrTwin means the folder has a file whose name a Mac's disk normally
// takes for the same.
var ErrTwin = errors.New("another file here has the same name but for upper and lower case or accents")

// CopyOriginal saves a copy of o as name in a folder, in place of an earlier
// one. It returns false if that has the same content.
func (t *Tree) CopyOriginal(ctx context.Context, parent, name string, o *Original) (bool, error) {
	dir, err := t.parentDir(parent)
	if err != nil {
		return false, err
	}
	p, copied := join(dir.Path, name), true
	var kept time.Time
	r, err := t.S.ByPath(p)
	switch {
	case errors.Is(err, ErrNoSuchItem):
		if t.twin(p) {
			return false, ErrTwin
		}
		r, err = t.CreateFile(ctx, parent, name, o, o.Seen.Size, o.Seen.ModTime)
	case err != nil:
	case r.Dir:
		err = ErrExists
	default:
		same := false
		_, queued := t.queued(p)
		if r.Size == o.Seen.Size && (queued || !r.Unsent) {
			var in *incoming
			if in, err = t.receive(name, o, o.Seen.Size, o.Seen.ModTime); err != nil {
				return false, err
			}
			same = t.same(ctx, p, in)
			in.discard()
		}
		if copied = !same; !copied {
			break
		}
		if kept = r.Kept; t.opt.KeepOld && t.opt.Bin != nil && !queued && !r.Unsent && r.Size > 0 && t.now().Sub(kept) > keepEvery {
			// The original may have been wiped, and this be the last good
			// copy of it.
			// Take the new version in once before: if it can't be read or
			// there is no room, the old one stays where it is.
			in, rerr := t.receive(name, o, o.Seen.Size, o.Seen.ModTime)
			if rerr != nil {
				return false, rerr
			}
			in.discard()
			if err = t.Trash(ctx, r.ID); err != nil {
				return false, err
			}
			kept = t.now()
			r, err = t.CreateFile(ctx, parent, name, o, o.Seen.Size, o.Seen.ModTime)
			break
		}
		r, _, err = t.WriteContent(ctx, r.ID, "", o, o.Seen.Size, o.Seen.ModTime)
	}
	if err != nil {
		return false, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	gen := r.Gen
	return copied, t.S.db.Update(func(tx *bolt.Tx) error {
		r, err := getRecord(tx, r.ID)
		if err != nil || r.Gen != gen {
			return nil // changed or gone since; the next round sees to it
		}
		r.From, r.Kept = r.from(o.Seen), kept
		return putRecord(tx, r, r.Path)
	})
}

// keepEvery is how often the version a backup replaces is kept: a big file
// that changes all day would fill the cloud with copies.
const keepEvery = 24 * time.Hour

// SetAside renames what is at p, because something of another kind takes its
// place, and keeps it.
func (t *Tree) SetAside(ctx context.Context, p string) error {
	r, err := t.S.ByPath(p)
	if err != nil {
		return err
	}
	ext := path.Ext(r.Name)
	if r.Dir {
		ext = ""
	}
	t.mu.Lock()
	name := t.freeName(parentPath(p), strings.TrimSuffix(r.Name, ext), " (until "+t.now().Format("2006-01-02 1504")+")", ext)
	t.mu.Unlock()
	_, err = t.Update(ctx, r.ID, ItemChange{Name: &name})
	return err
}

// receive takes in a file. It runs without mu, so a big file doesn't hold
// up the rest of Finder.
func (t *Tree) receive(name string, body io.Reader, size int64, mod time.Time) (*incoming, error) {
	if t.opt.Room != nil && size > 0 {
		if err := t.opt.Room(size); err != nil {
			return nil, err
		}
	}
	in := &incoming{body: body, size: size, mod: mod}
	if t.opt.Queue == nil {
		return in, nil
	}
	var (
		s   *queue.Staged
		err error
	)
	if h, ok := body.(Handoff); ok {
		s, err = t.opt.Queue.StageMoved(name, h.Path, size, mod) // on this disk already
	} else if o, ok := body.(*Original); ok {
		if err = t.opt.Queue.RoomFor(o.Path, size, spare(size)); err == nil {
			s, err = t.opt.Queue.StageSnapshot(name, o.Path)
		}
		if err == nil {
			o.Seen.Size, o.Seen.ModTime = s.Entry().Size, s.Entry().ModTime
			in.size, in.mod = o.Seen.Size, o.Seen.ModTime
		}
	} else if err = t.opt.Queue.Room(size, spare(size)); err == nil {
		s, err = t.opt.Queue.Stage(name, body, size, mod)
	}
	if err != nil {
		return nil, err
	}
	in.staged = s
	return in, nil
}

// discard gives up what wasn't saved. After writeFile it does nothing.
func (in *incoming) discard() {
	if in.staged != nil {
		in.staged.Discard()
	}
}

// writeFile saves a file at p. base is the version in the cloud it
// replaces, "" for a new file. Call with mu held.
func (t *Tree) writeFile(p string, in *incoming, base string) error {
	if in.staged == nil {
		return t.writeVFS(p, in.body, in.mod)
	}
	_, err := in.staged.Commit(p, base)
	in.staged = nil
	return err
}

// cloudVersion names the version in the cloud that r describes, which is the
// one Finder's copy came from. The latest listing may know a newer one.
func (t *Tree) cloudVersion(ctx context.Context, r *Record) string {
	if t.opt.Queue == nil {
		return ""
	}
	if r.Tag != "" {
		return r.Tag
	}
	p := r.Path
	n, err := t.V.Stat(p)
	if errors.Is(err, vfs.ENOENT) {
		return ""
	}
	if err != nil {
		return queue.Unknown
	}
	o, ok := n.DirEntry().(fs.Object)
	if !ok || o == nil {
		return queue.Unknown
	}
	return queue.TagOf(ctx, o)
}

// same says whether the file at p already has the content coming in. macOS
// sends a file again when the answer got lost in a crash, and all of them
// when it reads the whole drive in anew; the same name and size prove
// nothing. It can ask the cloud, so call it without mu.
func (t *Tree) same(ctx context.Context, p string, in *incoming) bool {
	if in.staged == nil {
		return false
	}
	e := in.staged.Entry()
	if have, ok := t.queued(p); ok {
		return have.Size == e.Size && have.SHA256 == e.SHA256
	}
	if n, err := t.V.Stat(p); err != nil || n.IsDir() || n.Size() != e.Size || t.opt.HasSame == nil {
		return false
	}
	e.Path = p
	ok, err := t.opt.HasSame(ctx, e, in.staged.File())
	return err == nil && ok
}

// settle waits until what was just saved survives a power cut.
func (t *Tree) settle() error {
	if t.opt.Queue == nil {
		return nil
	}
	return t.opt.Queue.Settle()
}

// setQueued records whether a file's content still has to reach the cloud,
// and whether the upload queue has it.
func (t *Tree) setQueued(p string, unsent, inQueue bool) error {
	r, err := t.S.ByPath(p)
	if err != nil {
		return err
	}
	return t.S.db.Update(func(tx *bolt.Tx) error {
		r, err := getRecord(tx, r.ID)
		if err != nil || r.Unsent == unsent && r.InQueue == inQueue {
			return err
		}
		r.Unsent, r.InQueue = unsent, inQueue
		if err := putRecord(tx, r, r.Path); err != nil {
			return err
		}
		return journal(tx, r.ID, false)
	})
}

// unsentUnder says whether a record, or one inside it, hasn't uploaded.
func unsentUnder(tx *bolt.Tx, r *Record) bool {
	if !r.Dir {
		return r.Unsent
	}
	for _, id := range childIDs(tx, r.ID) {
		if kid, err := getRecord(tx, id); err == nil && unsentUnder(tx, kid) {
			return true
		}
	}
	return false
}

// ---- following the uploads ----------------------------------------------

// Uploaded brings the record of a file in step with what the cloud took. Its
// content version stays: Finder has this content.
func (t *Tree) Uploaded(q queue.Entry) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now, ok := t.queued(q.Path); !ok || now.ID != q.ID || now.Cloud == nil {
		return nil
	}
	t.writeGen++ // a sync listing taken before this is stale
	r, err := t.S.ByPath(q.Path)
	if errors.Is(err, ErrNoSuchItem) {
		return nil // the next listing adds it
	}
	if err != nil {
		return err
	}
	return t.S.db.Update(func(tx *bolt.Tx) error { return matchQueue(tx, r.ID, q) })
}

// matchQueue makes a record say what the queue says about its file. It
// writes nothing when it does already.
func matchQueue(tx *bolt.Tx, id string, q queue.Entry) error {
	r, err := getRecord(tx, id)
	if err != nil {
		return err
	}
	if q.Cloud == nil {
		if r.Unsent && r.InQueue {
			return nil
		}
		r.Unsent, r.InQueue = true, true
	} else {
		if !r.Unsent && r.InQueue && r.Size == q.Size && r.ModTime.Equal(q.Cloud.ModTime) && r.DriveID == q.Cloud.DriveID && r.MD5 == q.Cloud.MD5 && r.Tag == q.Cloud.Tag {
			return nil
		}
		r.Unsent, r.InQueue, r.Size, r.ModTime = false, true, q.Size, q.Cloud.ModTime
		r.DriveID, r.MD5, r.Tag = q.Cloud.DriveID, q.Cloud.MD5, q.Cloud.Tag
	}
	if err := putRecord(tx, r, r.Path); err != nil {
		return err
	}
	return journal(tx, r.ID, false)
}

// Requeued notes that a file still has to upload: one that the cloud lost,
// or one taken over from an older version.
func (t *Tree) Requeued(p string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.setQueued(p, true, true); !errors.Is(err, ErrNoSuchItem) {
		return err
	}
	return nil // the next listing adds it
}

// Released tells Finder that these files left the queue, and makes the next
// look at their folders a fresh one.
func (t *Tree) Released(list []queue.Entry) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++ // a sync listing taken before this is stale
	return t.S.db.Update(func(tx *bolt.Tx) error {
		for _, q := range list {
			id := tx.Bucket(bPaths).Get([]byte(q.Path))
			if id == nil {
				continue
			}
			if err := leftQueue(tx, string(id)); err != nil {
				return err
			}
		}
		return nil
	})
}

func leftQueue(tx *bolt.Tx, id string) error {
	r, err := getRecord(tx, id)
	if err != nil || !r.InQueue {
		return err
	}
	r.InQueue = false
	if err := putRecord(tx, r, r.Path); err != nil {
		return err
	}
	return journal(tx, r.ID, false)
}

// Reconcile brings the records in step with the queue after a start: a crash
// can have come between the two. It is one write, however many files wait.
func (t *Tree) Reconcile(list []queue.Entry) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	here := make(map[string]bool, len(list))
	for _, q := range list {
		here[q.Path] = true
	}
	var left []string
	err := t.S.Each(func(r *Record) bool {
		if r.InQueue && r.Parent != TrashID && !here[r.Path] {
			left = append(left, r.ID)
		}
		return true
	})
	if err != nil {
		return err
	}
	return t.S.db.Update(func(tx *bolt.Tx) error {
		for _, q := range list {
			if id := tx.Bucket(bPaths).Get([]byte(q.Path)); id != nil { // else the next listing adds it
				if err := matchQueue(tx, string(id), q); err != nil {
					return err
				}
			}
		}
		for _, id := range left {
			if err := leftQueue(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// Forget drops what the VFS remembers of the folders these paths are in.
func Forget(v *vfs.VFS, paths ...string) {
	root, err := v.Root()
	if err != nil {
		return
	}
	for _, p := range paths {
		// The parent, and the parents above it: one of them may have been
		// made by an upload and not be known either.
		for q := p; q != "" && q != "."; q = path.Dir(q) {
			root.ForgetPath(q, fs.EntryObject)
		}
	}
}

// Aside gives a waiting file another name because someone else's file is in
// the cloud under its own. Both are kept.
func (t *Tree) Aside(ctx context.Context, q queue.Entry) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now, ok := t.queued(q.Path); !ok || now.ID != q.ID || !now.Waiting() {
		return nil
	}
	t.writeGen++ // a sync listing taken before this is stale
	folder := parentPath(q.Path)
	Forget(t.V, q.Path)
	to := join(folder, t.conflictName(folder, path.Base(q.Path)))
	if err := t.opt.Queue.Moved(q.Path, to); err != nil {
		return err
	}
	dir, err := t.S.ByPath(folder)
	if err != nil {
		return nil // the next listing adds it
	}
	if err := t.noteWritten(ctx, dir, path.Base(to)); err != nil {
		return err
	}
	// The old name shows the cloud's file from now on.
	if err := t.setQueued(q.Path, false, false); err != nil && !errors.Is(err, ErrNoSuchItem) {
		return err
	}
	return t.noteWritten(ctx, dir, path.Base(q.Path))
}

// Unsent returns the files whose content is in neither the cloud nor the
// queue. Finder has them: the app sends them again from there.
func (t *Tree) Unsent() ([]*Record, error) {
	var out []*Record
	err := t.S.Each(func(r *Record) bool {
		if r.Unsent && !r.Dir && r.Parent != TrashID {
			if _, ok := t.queued(r.Path); !ok {
				c := *r
				out = append(out, &c)
			}
		}
		return true
	})
	return out, err
}

// ---- moving and deleting -------------------------------------------------

func (t *Tree) moveStored(op, np string) error {
	rename := t.V.Rename
	if t.renameFn != nil {
		rename = t.renameFn
	}
	if t.taken2(np, op) {
		return ErrExists
	}
	if t.opt.Queue == nil {
		return rename(op, np)
	}
	if t.opt.Hold != nil {
		defer t.opt.Hold(op, np)()
	}
	if !t.opt.Queue.Under(op) {
		return rename(op, np)
	}
	// Uploads don't go through the VFS, so it may not know them yet.
	Forget(t.V, op)
	_, err := t.V.Stat(op)
	if err == nil {
		err = rename(op, np)
	} else if errors.Is(err, vfs.ENOENT) {
		err = nil // nothing of it is in the cloud
	}
	if err != nil {
		return err
	}
	return t.opt.Queue.Moved(op, np)
}

// taken2 is taken for a rename from op: a change of case isn't in the way of
// itself.
func (t *Tree) taken2(np, op string) bool {
	if strings.EqualFold(np, op) {
		return false
	}
	_, err := t.Stat(np)
	return err == nil
}

// RemoveQueued is RemovePath for a drive with an upload queue.
func RemoveQueued(ctx context.Context, v *vfs.VFS, p string, sem chan struct{}, opt Options) error {
	if opt.Queue == nil {
		return RemovePath(ctx, v, p, sem)
	}
	if opt.Hold != nil {
		defer opt.Hold(p)()
	}
	if opt.Queue.Under(p) {
		Forget(v, p)
	}
	err := RemovePath(ctx, v, p, sem)
	if err != nil && !errors.Is(err, vfs.ENOENT) {
		return err
	}
	if qerr := opt.Queue.Remove(p); qerr != nil {
		return fmt.Errorf("take it out of the upload queue: %w", qerr)
	}
	return err
}

// FreePath returns p, or a free name next to it when p is taken.
func (t *Tree) FreePath(p string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.taken(p) {
		return p
	}
	ext := path.Ext(p)
	folder := parentPath(p)
	return join(folder, t.freeName(folder, strings.TrimSuffix(path.Base(p), ext), " (restored)", ext))
}
