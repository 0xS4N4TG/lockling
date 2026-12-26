// Package queue is the upload queue: the files saved in Finder that cloud
// storage isn't proven to have yet.
//
// A file is on disk here, whole and flushed, before Finder is told it is
// saved, and uploads are read straight from here. Quitting, a crash or a
// reboot needs no recovery: the queue is simply read again.
//
// There is one rule for deleting, and one place that does it. A file that
// hasn't uploaded is never deleted, and an uploaded one stays until every
// file of its top-level folder has uploaded and was found in the cloud
// (Release). Only the person deleting or replacing a file takes it out
// earlier, and if it hadn't uploaded it is still kept for DeletedFor,
// because no cloud bin has it. Of a file that is saved over and over, the
// last version before the current one is kept.
//
// Each file has a folder of its own, made complete under a temporary name
// and then renamed, so a crash leaves a whole one or none:
//
//	<id>/entry.json      what it is
//	<id>/file/<name>     the content, readable without Lockling
package queue

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DeletedFor is how long a file deleted before it uploaded is kept.
const DeletedFor = 7 * 24 * time.Hour

const (
	tmpPrefix = ".new-"
	oldPrefix = ".done-"
	entryFile = "entry.json"
	fileDir   = "file"
)

// Entry is one file in the queue.
type Entry struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"` // inside the drive
	Name    string    `json:"name"` // of the file on this Mac
	Size    int64     `json:"size"`
	SHA256  string    `json:"sha256"`
	ModTime time.Time `json:"modTime"`
	Added   time.Time `json:"added"`
	// Seq orders the entries. The clock can't: it may be set back.
	Seq int64 `json:"seq"`
	// Base is the version in the cloud this replaces (see TagOf): "" for a
	// new file, Unknown when it couldn't be read. Anything else found there
	// belongs to someone else and is not overwritten.
	Base string `json:"base,omitempty"`
	// Cloud is the file as the cloud has it, once it uploaded.
	Cloud *Cloud `json:"cloud,omitempty"`
	// Deleted is when the person deleted it, or saved over it.
	Deleted  time.Time `json:"deleted,omitzero"`
	Replaced bool      `json:"replaced,omitempty"` // saved over, not deleted
}

// Cloud is a file as it arrived in the cloud.
type Cloud struct {
	Tag     string    `json:"tag"`
	ModTime time.Time `json:"modTime"`
	DriveID string    `json:"driveId,omitempty"`
	MD5     string    `json:"md5,omitempty"`
}

// Waiting says whether the file still has to upload.
func (e Entry) Waiting() bool { return e.Cloud == nil && e.Deleted.IsZero() }

// Group is what has to be in the cloud as a whole before anything of it is
// deleted here: the top-level folder, or the file itself at the top.
func (e Entry) Group() string {
	g, _, _ := strings.Cut(e.Path, "/")
	return g
}

func (e *Entry) before(o *Entry) bool {
	if e.Seq != o.Seq {
		return e.Seq < o.Seq
	}
	return e.Added.Before(o.Added)
}

// ErrWaiting is the refusal to delete a file that hasn't uploaded.
var ErrWaiting = errors.New("the file, or one in its folder, hasn't uploaded yet")

// ErrNameTooLong means the provider can't store the encrypted name.
var ErrNameTooLong = errors.New("the name is too long for your cloud storage once it is encrypted; use a shorter one")

// Queue is the upload queue of one drive.
type Queue struct {
	dir string

	mu     sync.Mutex
	items  map[string]*Entry
	byPath map[string]string // path -> ID, deleted ones left out
	// next is the entry that replaced one that was uploading at the time.
	next    map[string]string
	seq     int64
	batch   int64 // bytes added since nothing was waiting
	touched map[string]time.Time
}

// Peek counts what waits in a queue that isn't open, without changing it.
func Peek(dir string) (files int, bytes int64) {
	q := &Queue{dir: dir}
	names, _ := os.ReadDir(dir)
	for _, d := range names {
		if strings.HasPrefix(d.Name(), ".") {
			continue
		}
		if e, err := q.read(d.Name()); err == nil && e.Waiting() {
			files++
			bytes += e.Size
		}
	}
	return files, bytes
}

// Sweep removes files deleted more than DeletedFor before now from a queue
// that isn't open. It touches nothing else.
func Sweep(dir string, now time.Time) {
	q := &Queue{dir: dir, items: map[string]*Entry{}}
	names, _ := os.ReadDir(dir)
	for _, d := range names {
		if strings.HasPrefix(d.Name(), ".") {
			continue
		}
		if e, err := q.read(d.Name()); err == nil && !e.Deleted.IsZero() && now.Sub(e.Deleted) > DeletedFor {
			q.drop(e)()
		}
	}
}

// Open reads the queue in dir, making it if needed.
func Open(dir string) (*Queue, error) {
	if st, err := os.Stat(dir); err == nil && !st.IsDir() {
		// Something put a file in its place. Keep that, and start afresh:
		// the item store knows what hasn't uploaded, and Finder still has it.
		if err := os.Rename(dir, fmt.Sprintf("%s.damaged-%d", dir, time.Now().Unix())); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	q := &Queue{dir: dir, items: map[string]*Entry{}, byPath: map[string]string{}, next: map[string]string{}, touched: map[string]time.Time{}}
	var list []*Entry
	for _, d := range names {
		p := filepath.Join(dir, d.Name())
		// .new-: never finished, so Finder still has the file and sends it
		// again. .done-: on its way out.
		if strings.HasPrefix(d.Name(), tmpPrefix) || strings.HasPrefix(d.Name(), oldPrefix) {
			_ = os.RemoveAll(p)
			continue
		}
		if !d.IsDir() {
			continue
		}
		e, err := q.read(d.Name())
		if err != nil {
			// Never delete what can't be read. Its record in the item store
			// still says it hasn't uploaded, so Finder keeps its copy.
			log.Printf("upload queue: leaving %s alone: %v", d.Name(), err)
			continue
		}
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].before(list[j]) })
	for _, e := range list {
		q.items[e.ID] = e
		q.seq = max(q.seq, e.Seq)
		if !e.Deleted.IsZero() {
			continue
		}
		if old := q.items[q.byPath[e.Path]]; old != nil {
			// A crash while a file was being replaced: the newer one counts.
			if err := q.follows(e, old); err != nil {
				return nil, err
			}
			if err := q.replaced(old, e)(); err != nil {
				return nil, err
			}
		}
		q.byPath[e.Path] = e.ID
		if e.Waiting() {
			q.batch += e.Size
		}
	}
	return q, nil
}

func (q *Queue) read(id string) (*Entry, error) {
	raw, err := os.ReadFile(filepath.Join(q.dir, id, entryFile))
	if err != nil {
		return nil, err
	}
	var e Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	if e.ID != id || e.Path == "" || e.Name == "" || filepath.Base(e.Name) != e.Name {
		return nil, errors.New("its description is damaged")
	}
	st, err := os.Stat(q.file(&e))
	if err != nil {
		return nil, err
	}
	if st.Size() != e.Size {
		return nil, fmt.Errorf("it has %d bytes, not %d", st.Size(), e.Size)
	}
	return &e, nil
}

func (q *Queue) file(e *Entry) string { return filepath.Join(q.dir, e.ID, fileDir, e.Name) }

// File is where the content of an entry is.
func (q *Queue) File(e Entry) string { return q.file(&e) }

// ---- adding -------------------------------------------------------------

// Staged is a file that has been written but isn't in the queue yet.
type Staged struct {
	q   *Queue
	e   Entry
	tmp string
}

// Stage writes body to disk. size is its expected length, or -1.
func (q *Queue) Stage(name string, body io.Reader, size int64, mod time.Time) (*Staged, error) {
	return q.stage(name, size, mod, func(to string) (int64, string, error) {
		f, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, "", err
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(f, h), body)
		if err == nil {
			err = flush(f)
		}
		return n, hex.EncodeToString(h.Sum(nil)), errors.Join(err, f.Close())
	})
}

// StageMoved takes in a file by moving it, which costs no space and no
// copying. Finder's extension leaves clones for this.
func (q *Queue) StageMoved(name, from string, size int64, mod time.Time) (*Staged, error) {
	return q.stage(name, size, mod, func(to string) (int64, string, error) {
		if err := os.Rename(from, to); err != nil {
			return 0, "", err
		}
		if err := os.Chmod(to, 0o600); err != nil {
			return 0, "", err
		}
		return sum(to)
	})
}

// StageFile takes in a file on this Mac without using it up.
func (q *Queue) StageFile(name, from string, mod time.Time) (*Staged, error) {
	s, _, err := q.stageFile(name, from, mod)
	return s, err
}

func (q *Queue) stageFile(name, from string, mod time.Time) (s *Staged, cloned bool, err error) {
	st, err := os.Stat(from)
	if err != nil {
		return nil, false, err
	}
	s, err = q.stage(name, -1, mod, func(to string) (int64, string, error) {
		var err error
		if cloned, err = copyFile(from, to); err != nil {
			return 0, "", err
		}
		n, h, err := sum(to)
		if err == nil && !cloned && n != st.Size() {
			err = ErrChanging
		}
		return n, h, err
	})
	return s, cloned, err
}

// ErrChanging means a file was written to while it was copied.
var ErrChanging = errors.New("it was being changed")

func recent(mod, began time.Time) bool { return mod.After(began.Add(-2 * time.Second)) }

// StageSnapshot takes in a copy of a file as it is at one moment, with the
// time it has then. A clone is that by itself, so a file that is written to
// all the time can be copied as well.
func (q *Queue) StageSnapshot(name, from string) (*Staged, error) {
	began := time.Now()
	before, err := os.Lstat(from)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s isn't a file any more", filepath.Base(from))
	}
	s, cloned, err := q.stageFile(name, from, before.ModTime())
	if err != nil {
		return nil, err
	}
	at := from
	if cloned {
		at = s.File()
	}
	after, err := os.Lstat(at)
	// Some disks keep times to a second or two, so a change during the copy
	// may not show in the time. One this recent may have come during it.
	if err == nil && !cloned && (!after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() || recent(after.ModTime(), began)) {
		err = ErrChanging
	}
	if err != nil {
		s.Discard()
		return nil, err
	}
	s.e.ModTime = after.ModTime()
	return s, nil
}

// RoomFor is Room for a file that is copied. One on the same disk is cloned
// and takes no space.
func (q *Queue) RoomFor(from string, size, spare int64) error {
	var a, b syscall.Stat_t
	if syscall.Lstat(from, &a) == nil && syscall.Stat(q.dir, &b) == nil && a.Dev == b.Dev {
		size = 1
	}
	return q.Room(size, spare)
}

// Room refuses a file there is no disk space for, leaving spare bytes free.
func (q *Queue) Room(size, spare int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(q.dir, &st); err != nil {
		return nil // can't tell; writing it will
	}
	if free := int64(st.Bavail) * int64(st.Bsize); size > 0 && free < size+spare {
		return fmt.Errorf("not enough free space on this Mac: %w", syscall.ENOSPC)
	}
	return nil
}

func (q *Queue) stage(name string, size int64, mod time.Time, fill func(to string) (int64, string, error)) (*Staged, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return nil, fmt.Errorf("%q isn't a valid file name", name)
	}
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	if mod.IsZero() {
		mod = time.Now()
	}
	s := &Staged{q: q, e: Entry{ID: hex.EncodeToString(raw), Name: name, ModTime: mod}}
	s.tmp = filepath.Join(q.dir, tmpPrefix+s.e.ID)
	if err := os.MkdirAll(filepath.Join(s.tmp, fileDir), 0o700); err != nil {
		return nil, err
	}
	n, hash, err := fill(filepath.Join(s.tmp, fileDir, name))
	if err == nil && size >= 0 && n != size {
		err = fmt.Errorf("%w: got %d of %d bytes", io.ErrUnexpectedEOF, n, size)
	}
	if err != nil {
		_ = os.RemoveAll(s.tmp)
		return nil, err
	}
	s.e.Size, s.e.SHA256 = n, hash
	return s, nil
}

// File is where the staged content is.
func (s *Staged) File() string { return filepath.Join(s.tmp, fileDir, s.e.Name) }

// Entry describes the staged file.
func (s *Staged) Entry() Entry { return s.e }

// Discard gives the staged file up. Finder was not told it is saved.
func (s *Staged) Discard() { _ = os.RemoveAll(s.tmp) }

// Commit puts the file in the queue for the drive path p, in place of the
// one waiting there. base is the version in the cloud it replaces; when a
// file is in the queue already, that one's counts instead. The file survives
// a crash from here on, and a power cut once Settle returned.
func (s *Staged) Commit(p, base string) (Entry, error) {
	q := s.q
	q.mu.Lock()
	old := q.items[q.byPath[p]]
	if old != nil {
		base = old.Base
		if old.Cloud != nil {
			base = old.Cloud.Tag
		}
	}
	q.seq++
	s.e.Seq = q.seq
	q.mu.Unlock()
	s.e.Path, s.e.Base, s.e.Added = p, base, time.Now().UTC()
	err := writeEntry(s.tmp, &s.e)
	if err == nil {
		err = syncDir(filepath.Join(s.tmp, fileDir))
	}
	if err == nil {
		err = syncDir(s.tmp)
	}
	if err == nil {
		err = os.Rename(s.tmp, filepath.Join(q.dir, s.e.ID))
	}
	if err != nil {
		s.Discard()
		return Entry{}, err
	}
	finish := func() error { return nil }
	defer func() {
		if err := finish(); err != nil {
			log.Printf("upload queue: %v", err)
		}
	}()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting() == 0 {
		q.batch = 0
	}
	e := s.e
	// The one it replaces may have finished uploading since base was read.
	if err := q.follows(&e, old); err != nil {
		log.Printf("upload queue: %v", err)
	}
	if old = q.items[q.byPath[p]]; old != nil {
		if err := q.follows(&e, old); err != nil {
			log.Printf("upload queue: %v", err)
		}
		if old.Cloud == nil {
			q.batch -= old.Size
			q.next[old.ID] = e.ID // it may be uploading
		}
		finish = q.replaced(old, &e)
	}
	q.items[e.ID] = &e
	q.byPath[p] = e.ID
	q.batch += e.Size
	q.touched[e.Group()] = time.Now()
	return e, nil
}

// follows makes e an edit of what old became in the cloud, if it uploaded.
func (q *Queue) follows(e, old *Entry) error {
	if old == nil || old.Cloud == nil || e.Cloud != nil || e.Base == old.Cloud.Tag {
		return nil
	}
	e.Base = old.Cloud.Tag
	return q.save(e)
}

// Earlier returns the last version of the file at p that was replaced before
// it was known to have uploaded. It may have: a crash can come before the
// answer.
func (q *Queue) Earlier(p string) (Entry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.items {
		if e.Replaced && e.Path == p {
			return *e, true
		}
	}
	return Entry{}, false
}

// Settle makes what was committed survive a power cut. It takes some
// milliseconds, so call it without holding up others.
func (q *Queue) Settle() error { return settle(q.dir) }

// ---- reading ------------------------------------------------------------

// List returns every file in the queue, oldest first, with those that have
// uploaded and wait for the rest of their folder.
func (q *Queue) List() []Entry {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Entry, 0, len(q.byPath))
	for _, id := range q.byPath {
		out = append(out, *q.items[id])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].before(&out[j]) })
	return out
}

// Waiting lists the files that still have to upload, oldest first.
func (q *Queue) Waiting() []Entry {
	all := q.List()
	out := all[:0]
	for _, e := range all {
		if e.Waiting() {
			out = append(out, e)
		}
	}
	return out
}

// Totals counts the files that still have to upload, and their bytes.
func (q *Queue) Totals() (files int, bytes int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range q.byPath {
		if e := q.items[id]; e.Waiting() {
			files++
			bytes += e.Size
		}
	}
	return files, bytes
}

func (q *Queue) waiting() (n int) {
	for _, id := range q.byPath {
		if q.items[id].Waiting() {
			n++
		}
	}
	return n
}

// Count is how many files are in the queue, uploaded ones included.
func (q *Queue) Count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.byPath)
}

// Batch is how many bytes were added since nothing was waiting.
func (q *Queue) Batch() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.batch
}

// Deleted counts the files that were deleted before they uploaded.
func (q *Queue) Deleted() (files int, bytes int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.items {
		if !e.Deleted.IsZero() {
			files++
			bytes += e.Size
		}
	}
	return files, bytes
}

// At returns the file in the queue for a path.
func (q *Queue) At(p string) (Entry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.items[q.byPath[p]]
	if e == nil {
		return Entry{}, false
	}
	return *e, true
}

// Under says whether a file at p or inside it is in the queue.
func (q *Queue) Under(p string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.byPath[p] != "" {
		return true
	}
	for w := range q.byPath {
		if Inside(w, p) {
			return true
		}
	}
	return false
}

// In returns the files in the queue directly inside the folder dir, and the
// names of its subfolders that hold more.
func (q *Queue) In(dir string) (files []Entry, dirs []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	seen := map[string]bool{}
	for p, id := range q.byPath {
		if p == dir || !Inside(p, dir) {
			continue
		}
		rest := p
		if dir != "" {
			rest = p[len(dir)+1:]
		}
		if sub, _, deeper := strings.Cut(rest, "/"); !deeper {
			files = append(files, *q.items[id])
		} else if !seen[sub] {
			seen[sub] = true
			dirs = append(dirs, sub)
		}
	}
	return files, dirs
}

// Touched is when a group last changed.
func (q *Queue) Touched(group string) time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.touched[group]
}

// Inside says whether path p is dir or inside it.
func Inside(p, dir string) bool { return dir == "" || p == dir || strings.HasPrefix(p, dir+"/") }

// ---- changes ------------------------------------------------------------

// Uploaded notes that the cloud took a file. Nothing is deleted. It says
// whether that is still the file at its path; when it was replaced during
// the upload, the newer one now replaces what just arrived.
func (q *Queue) Uploaded(id string, c Cloud) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if e := q.items[id]; e != nil && q.byPath[e.Path] == id {
		e.Cloud = &c
		q.touched[e.Group()] = time.Now()
		return true, q.save(e)
	}
	last := ""
	for n := q.next[id]; n != ""; n = q.next[n] {
		last = n
	}
	delete(q.next, id)
	if e := q.items[last]; e != nil && e.Waiting() {
		e.Base = c.Tag
		return false, q.save(e)
	}
	return false, nil
}

// Again puts an uploaded file back among the waiting ones: the cloud turned
// out not to have it.
func (q *Queue) Again(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.items[id]
	if e == nil || q.byPath[e.Path] != id {
		return nil
	}
	e.Cloud, e.Base = nil, ""
	q.batch += e.Size
	return q.save(e)
}

// Release deletes the files of a finished group. ids are the ones that were
// just found in the cloud. It refuses, and deletes nothing, while anything
// in the group is waiting or wasn't among them.
func (q *Queue) Release(group string, ids map[string]bool) ([]Entry, error) {
	q.mu.Lock()
	var out []*Entry
	for _, id := range q.byPath {
		e := q.items[id]
		if e.Group() != group {
			continue
		}
		if e.Cloud == nil || !ids[id] {
			q.mu.Unlock()
			return nil, ErrWaiting
		}
		out = append(out, e)
	}
	done := make([]Entry, 0, len(out))
	var empty []func()
	for _, e := range out {
		done = append(done, *e)
		delete(q.byPath, e.Path)
		empty = append(empty, q.drop(e))
	}
	delete(q.touched, group)
	q.mu.Unlock()
	for _, fn := range empty { // slow for a big folder, so not under mu
		fn()
	}
	return done, nil
}

// Moved follows a rename of a file or folder.
func (q *Queue) Moved(from, to string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	var moved []*Entry
	for p, id := range q.byPath {
		if Inside(p, from) {
			moved = append(moved, q.items[id])
		}
	}
	for _, e := range moved {
		delete(q.byPath, e.Path)
	}
	var errs []error
	for _, e := range moved {
		p := to + strings.TrimPrefix(e.Path, from)
		if old := q.items[q.byPath[p]]; old != nil {
			if old.Cloud == nil {
				q.batch -= old.Size
			}
			errs = append(errs, q.replaced(old, e)())
		}
		e.Path = p
		q.byPath[p] = e.ID
		q.touched[e.Group()] = time.Now()
	}
	return errors.Join(append(errs, q.saveAll(moved))...)
}

// SetModTime changes the time of a file.
func (q *Queue) SetModTime(p string, mod time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.items[q.byPath[p]]
	if e == nil {
		return nil
	}
	e.ModTime = mod
	if e.Cloud != nil {
		e.Cloud = &Cloud{Tag: e.Cloud.Tag, ModTime: mod, DriveID: e.Cloud.DriveID, MD5: e.Cloud.MD5}
	}
	return q.save(e)
}

// Remove takes the file or folder at p out after the person deleted it.
// What had uploaded is in the cloud's bin. The rest stays for DeletedFor.
func (q *Queue) Remove(p string) error {
	q.mu.Lock()
	var (
		keep []*Entry
		drop []func()
	)
	for w, id := range q.byPath {
		if !Inside(w, p) {
			continue
		}
		e := q.items[id]
		delete(q.byPath, w)
		if e.Cloud != nil {
			drop = append(drop, q.drop(e))
			continue
		}
		e.Deleted = time.Now().UTC()
		q.batch -= e.Size
		c := *e // a copy: it is written after mu is let go
		keep = append(keep, &c)
	}
	q.mu.Unlock()
	for _, fn := range drop {
		fn()
	}
	return q.saveAll(keep)
}

// replaced takes old out for by, which has its path now. The function it
// returns does the slow part and needs no lock. Call with mu held, unless
// the queue isn't shared yet.
func (q *Queue) replaced(old, by *Entry) func() error {
	if old.Cloud != nil || old.Size == 0 || old.SHA256 == by.SHA256 {
		fn := q.drop(old)
		return func() error { fn(); return nil }
	}
	var earlier []func()
	for _, e := range q.items {
		if e.Replaced && e.Path == old.Path {
			earlier = append(earlier, q.drop(e))
		}
	}
	old.Deleted, old.Replaced = time.Now().UTC(), true
	c := *old
	return func() error {
		err := q.save(&c)
		for _, fn := range earlier {
			fn()
		}
		return err
	}
}

// Damaged takes out a waiting file whose content on disk went bad, so that
// it can be sent again from Finder's copy.
func (q *Queue) Damaged(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.items[id]
	if e == nil || q.byPath[e.Path] != id {
		return nil
	}
	delete(q.byPath, e.Path)
	e.Deleted = time.Now().UTC()
	return q.save(e)
}

// Bin lists the files that were deleted before they uploaded.
func (q *Queue) Bin() []Entry {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []Entry
	for _, e := range q.items {
		if !e.Deleted.IsZero() && !e.Replaced {
			out = append(out, *e)
		}
	}
	return out
}

// Restore puts a deleted file back among the waiting ones, at path p.
func (q *Queue) Restore(id, p string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.items[id]
	if e == nil || e.Deleted.IsZero() {
		return os.ErrNotExist
	}
	if q.byPath[p] != "" {
		return os.ErrExist
	}
	e.Path, e.Base, e.Deleted, e.Replaced = p, Unknown, time.Time{}, false
	q.byPath[p] = id
	q.batch += e.Size
	q.touched[e.Group()] = time.Now()
	return q.save(e)
}

// MoveKept changes where files deleted before they uploaded, at or under
// from, go when they are put back.
func (q *Queue) MoveKept(from, to string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	var moved []*Entry
	for _, e := range q.items {
		if !e.Deleted.IsZero() && Inside(e.Path, from) {
			e.Path = to + strings.TrimPrefix(e.Path, from)
			moved = append(moved, e)
		}
	}
	return q.saveAll(moved)
}

// Forever deletes a file that was deleted before it uploaded, for good.
func (q *Queue) Forever(id string) error {
	q.mu.Lock()
	e := q.items[id]
	if e == nil || e.Deleted.IsZero() {
		q.mu.Unlock()
		return os.ErrNotExist
	}
	fn := q.drop(e)
	q.mu.Unlock()
	fn()
	return nil
}

// Expire removes files deleted more than DeletedFor before now.
func (q *Queue) Expire(now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.items {
		if !e.Deleted.IsZero() && now.Sub(e.Deleted) > DeletedFor {
			q.drop(e)()
		}
	}
}

// drop takes an entry out. The function it returns deletes the file and
// needs no lock. The rename first means a crash can't leave an entry that
// names a file which is gone.
func (q *Queue) drop(e *Entry) func() {
	delete(q.items, e.ID)
	tmp := filepath.Join(q.dir, oldPrefix+e.ID)
	if err := os.Rename(filepath.Join(q.dir, e.ID), tmp); err != nil {
		log.Printf("upload queue: %v", err)
		return func() {}
	}
	return func() { _ = os.RemoveAll(tmp) }
}

// ---- files --------------------------------------------------------------

func (q *Queue) save(e *Entry) error { return writeEntry(filepath.Join(q.dir, e.ID), e) }

func (q *Queue) saveAll(list []*Entry) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
		sem  = make(chan struct{}, 16)
	)
	for _, e := range list {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := q.save(e); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func writeEntry(dir string, e *Entry) error {
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+entryFile)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = flush(f)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, entryFile))
}

// flush hands a file to the disk. The disk may still hold it in its own
// cache, which settle empties: on a Mac that takes milliseconds, so it
// happens once per file and not at every step.
func flush(f *os.File) error { return syscall.Fsync(int(f.Fd())) }

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(flush(d), d.Close())
}

// settle makes everything flushed so far survive a power cut (Sync is
// F_FULLFSYNC on a Mac).
func settle(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func copyFile(from, to string) (cloned bool, err error) {
	if clone(from, to) == nil {
		return true, nil
	}
	_ = os.Remove(to) // a clone that couldn't be unlocked
	in, err := os.Open(from)
	if err != nil {
		return false, err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	_, err = io.Copy(out, in)
	return false, errors.Join(err, out.Close())
}

// sum flushes a file and hashes it.
func sum(p string) (int64, string, error) {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	if err := flush(f); err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}
