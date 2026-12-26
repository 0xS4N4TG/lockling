package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// Copy-only backup: folders of this Mac that are copied into the drive again
// and again. It goes one way. The originals are never changed, and deleting
// one doesn't delete its copy.
//
// What was copied isn't kept in a list of its own: the item store notes with
// every copy the size and the time of its original, and a file whose own
// differ has changed.

// BackupFolder is where the copies go, in a folder for each Mac.
const BackupFolder = "Mac Backups"

func inBackup(p string) bool { return p == BackupFolder || strings.HasPrefix(p, BackupFolder+"/") }

var (
	backupEvery = 15 * time.Minute
	// backupSettle: a file changed this recently may still be being written,
	// and another change could keep its size and second.
	backupSettle = 5 * time.Second
	backupPoll   = time.Second
)

// Files wait in the queue until all of BackupFolder is in the cloud, so they
// go in portions.
const (
	backupPortion      = 2000
	backupPortionBytes = 8 << 30
	backupWorkers      = 4
	backupProblems     = 50 // as many are named
)

// Backup is a folder of this Mac that is backed up.
type Backup struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Folder string `json:"folder"` // in the drive
	// Done is when the last round began after which the cloud had all of the
	// folder. Tried is the last one that got to its end, but had to leave
	// something out.
	Done  time.Time `json:"done,omitzero"`
	Tried time.Time `json:"tried,omitzero"`
}

// BackupView is a Backup with what it is doing.
type BackupView struct {
	Backup
	State string `json:"state"` // idle, partial, looking, copying, uploading, paused, missing, error
	Error string `json:"error,omitempty"`
	Files int    `json:"files"` // found in the last round
	Bytes int64  `json:"bytes"`
	// Copied in this round.
	Copied      int   `json:"copied"`
	CopiedBytes int64 `json:"copiedBytes"`
	// Not copied: CloudOnly are files another service keeps in its cloud,
	// Skipped links and other things that aren't files.
	// OtherDisk are folders where another disk is mounted. Only what Failed
	// or is CloudOnly keeps a round from being complete: the rest isn't part
	// of the folder.
	CloudOnly int      `json:"cloudOnly"`
	Skipped   int      `json:"skipped"`
	OtherDisk int      `json:"otherDisk"`
	Failed    int      `json:"failed"`
	Problems  []string `json:"problems,omitempty"`

	lost bool // the last round found a copy that went bad
}

// backups runs them for a connected drive.
type backups struct {
	e      *Engine
	t      *fp.Tree
	up     *uploader
	file   string
	kick   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}

	mu   sync.Mutex
	list []*BackupView
}

func (e *Engine) backupFile(vaultID string) string {
	return filepath.Join(e.cfg.SupportDir, "backups-"+vaultID+".json")
}

func (e *Engine) startBackups(vaultID string) {
	t, err := e.fpTreeOrErr()
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &backups{e: e, t: t, up: e.up, file: e.backupFile(vaultID), kick: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	raw, err := os.ReadFile(b.file)
	if err == nil {
		var list []Backup
		if err = json.Unmarshal(raw, &list); err == nil {
			for _, x := range list {
				b.list = append(b.list, &BackupView{Backup: x, State: "idle"})
			}
		} else {
			_ = os.Rename(b.file, b.file+".damaged")
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		e.setErr(errors.New("Lockling couldn't read which folders to back up; add them again. The copies made so far are safe."))
	}
	e.mu.Lock()
	e.backups = b
	e.mu.Unlock()
	go b.run(ctx)
}

func (e *Engine) stopBackups() {
	e.mu.Lock()
	b := e.backups
	e.backups = nil
	e.mu.Unlock()
	if b != nil {
		b.cancel()
		select {
		case <-b.done:
		case <-time.After(10 * time.Second):
			// Reading one big file. What it does from here on fails.
		}
	}
}

// save writes the list. Call with mu held.
func (b *backups) save() error {
	list := make([]Backup, len(b.list))
	for i, v := range b.list {
		list[i] = v.Backup
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.file + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, b.file)
}

// ---- what the app asks for ----------------------------------------------

func (e *Engine) backupsOrErr() (*backups, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backups == nil {
		return nil, ErrNotConnected
	}
	return e.backups, nil
}

// Backups lists them.
func (e *Engine) Backups() ([]BackupView, error) {
	b, err := e.backupsOrErr()
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]BackupView, len(b.list))
	for i, v := range b.list {
		out[i] = *v
		out[i].Problems = append([]string(nil), v.Problems...)
	}
	return out, nil
}

// AddBackup starts backing up a folder of this Mac.
func (e *Engine) AddBackup(source string) error {
	b, err := e.backupsOrErr()
	if err != nil {
		return err
	}
	src, err := filepath.EvalSymlinks(source)
	if err != nil {
		return badRequest{fmt.Errorf("that folder can't be opened: %w", err)}
	}
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return badRequest{errors.New("choose a folder")}
	}
	for _, own := range e.ownFolders() {
		if queue.Inside(src, own) {
			return badRequest{errors.New("this folder belongs to Lockling or another cloud drive; choose one that is only on this Mac")}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	taken := map[string]bool{}
	for _, v := range b.list {
		if queue.Inside(src, v.Source) || queue.Inside(v.Source, src) {
			return badRequest{fmt.Errorf("%s is backed up already, or is inside a folder that is", filepath.Base(src))}
		}
		taken[strings.ToLower(v.Folder)] = true
	}
	host := b.t.Host()
	name := filepath.Base(src)
	if src == "/" {
		name = "Mac"
	}
	folder := path.Join(BackupFolder, host, name)
	for i := 2; taken[strings.ToLower(folder)]; i++ {
		folder = path.Join(BackupFolder, host, fmt.Sprintf("%s %d", name, i))
	}
	v := &BackupView{Backup: Backup{ID: newBackupID(), Source: src, Folder: folder}, State: "idle"}
	b.list = append(b.list, v)
	if err := b.save(); err != nil {
		b.list = b.list[:len(b.list)-1]
		return err
	}
	b.poke()
	return nil
}

var backupIDs atomic.Int64

func newBackupID() string { return fmt.Sprintf("%x-%d", time.Now().UnixNano(), backupIDs.Add(1)) }

// RemoveBackup stops backing up a folder. The copies stay.
func (e *Engine) RemoveBackup(id string) error {
	b, err := e.backupsOrErr()
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, v := range b.list {
		if v.ID == id {
			old := b.list
			b.list = append(append([]*BackupView(nil), old[:i]...), old[i+1:]...)
			if err := b.save(); err != nil {
				b.list = old
				return err
			}
			return nil
		}
	}
	return badRequest{errors.New("that folder isn't backed up")}
}

// RunBackups starts a round now.
func (e *Engine) RunBackups() error {
	b, err := e.backupsOrErr()
	if err == nil {
		b.poke()
	}
	return err
}

func (b *backups) poke() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// ownFolders are Lockling's own and those of cloud drives. Copying them
// would copy the backup into itself, or download everything in them.
func (e *Engine) ownFolders() []string {
	out := []string{e.cfg.SupportDir, e.cfg.CacheDir, e.cfg.OldCacheDir, e.cfg.HandoffDir, e.cfg.QueueDir, e.cfg.LocalDir}
	e.mu.Lock()
	if e.vf != nil {
		out = append(out, filepath.Dir(e.queueDir(e.vf.VaultID)))
	}
	e.mu.Unlock()
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, "Library", "CloudStorage"), filepath.Join(home, ".Trash"))
	}
	var real []string
	for _, d := range out {
		if d == "" {
			continue
		}
		if r, err := filepath.EvalSymlinks(d); err == nil {
			d = r
		}
		real = append(real, d)
	}
	return real
}

// ---- running ------------------------------------------------------------

func (b *backups) run(ctx context.Context) {
	defer close(b.done)
	for {
		// Before the drive has been listed, every file would look new.
		for !b.t.FullSynced() {
			if !sleep(ctx, backupPoll) {
				return
			}
		}
		b.mu.Lock()
		ids := make([]string, len(b.list))
		for i, v := range b.list {
			ids[i] = v.ID
		}
		b.mu.Unlock()
		for _, id := range ids {
			b.round(ctx, id)
		}
		select {
		case <-ctx.Done():
			return
		case <-b.kick:
		case <-time.After(backupEvery):
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// set changes a view. It returns false if the person removed it.
func (b *backups) set(id string, fn func(v *BackupView)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, v := range b.list {
		if v.ID == id {
			fn(v)
			return true
		}
	}
	return false
}

var errRemoved = errors.New("not backed up any more")

type job struct {
	src, dst string
	seen     fp.Seen
}

// round looks through one folder and copies what changed.
func (b *backups) round(ctx context.Context, id string) {
	began := time.Now()
	var src, folder string
	if !b.set(id, func(v *BackupView) {
		v.State, v.Error, v.Problems = "looking", "", nil
		v.Files, v.Bytes, v.Copied, v.CopiedBytes, v.CloudOnly, v.Skipped, v.Failed, v.OtherDisk = 0, 0, 0, 0, 0, 0, 0, 0
		src, folder = v.Source, v.Folder
	}) {
		return
	}
	err := b.copyAll(ctx, id, src, folder)
	if err == nil {
		err = b.drained(ctx, id, folder)
	}
	if err == nil {
		// Empty isn't the same as uploaded: a copy that went bad on this Mac
		// leaves the queue too. The next round makes a new one.
		var lost []string
		if lost, err = b.t.LostUnder(folder); err == nil && len(lost) > 0 {
			again := false
			b.set(id, func(v *BackupView) { again, v.lost = !v.lost, true })
			if again {
				err = errors.New("a copy went bad on this Mac before it uploaded; the original is copied again")
				b.poke()
			} else { // the original is gone as well, or it would be back
				for _, p := range lost {
					b.problem(id, strings.TrimPrefix(p, folder+"/"), errors.New("its copy went bad before it uploaded, and the original is gone; delete the entry in Lockling to clear this"))
				}
			}
		} else if err == nil {
			b.set(id, func(v *BackupView) { v.lost = false })
		}
	}
	b.set(id, func(v *BackupView) {
		switch {
		case err == nil:
			if v.State = "idle"; v.Failed+v.CloudOnly > 0 {
				v.State, v.Tried = "partial", began
			} else {
				v.Done, v.Tried = began, time.Time{}
			}
			if serr := b.save(); serr != nil {
				log.Printf("backup: %v", serr)
			}
		case ctx.Err() != nil || errors.Is(err, errRemoved):
			v.State = "idle"
		case errors.Is(err, os.ErrNotExist):
			v.State = "missing"
			v.Error = "The folder isn't there now. Its copies in Lockling are safe."
		default:
			v.State, v.Error = "error", err.Error()
		}
	})
}

func (b *backups) problem(id, p string, err error) {
	log.Printf("backup: a file couldn't be copied: %v", errors.Unwrap(err))
	b.set(id, func(v *BackupView) {
		v.Failed++
		if len(v.Problems) < backupProblems {
			reason := err
			var pe *fs.PathError
			if errors.As(err, &pe) {
				reason = pe.Err
			}
			v.Problems = append(v.Problems, p+": "+reason.Error())
		}
	})
}

// fatal says whether an error is one that every other file would meet too.
func fatal(err error) bool {
	return errors.Is(err, fp.ErrNoRoom) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, context.Canceled) || errors.Is(err, errRemoved)
}

func (b *backups) copyAll(ctx context.Context, id, src, folder string) error {
	root, err := os.Stat(src)
	if err != nil {
		return err
	}
	dev := root.Sys().(*syscall.Stat_t).Dev
	own := b.e.ownFolders()
	var (
		portion []job
		bytes   int64
	)
	send := func() error {
		if len(portion) == 0 {
			return nil
		}
		err := b.copy(ctx, id, portion)
		portion, bytes = nil, 0
		if err != nil {
			return err
		}
		return nil
	}
	if _, err := b.mkdirs(ctx, folder); err != nil {
		return err
	}
	return errors.Join(filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		if err != nil {
			if rel == "." {
				return err
			}
			if !errors.Is(err, os.ErrNotExist) { // else deleted meanwhile
				b.problem(id, rel, err)
			}
			return nil
		}
		if rel == "." {
			return nil
		}
		if fp.Junk(d.Name()) {
			if d.IsDir() {
				b.problem(id, rel, errors.New("Lockling doesn't show folders with such a name"))
				return fs.SkipDir
			}
			if d.Name() != ".DS_Store" {
				b.set(id, func(v *BackupView) { v.Skipped++ })
			}
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			return nil // deleted meanwhile
		}
		st := info.Sys().(*syscall.Stat_t)
		dst := path.Join(folder, filepath.ToSlash(rel))
		switch {
		case d.IsDir():
			for _, o := range own {
				if queue.Inside(p, o) {
					return fs.SkipDir
				}
			}
			if st.Dev != dev {
				b.set(id, func(v *BackupView) { v.OtherDisk++ })
				return fs.SkipDir
			}
			if err := b.follow(ctx, p, dst); err != nil {
				b.problem(id, rel, err)
				return fs.SkipDir
			}
			if r, err := b.t.S.ByPath(dst); err == nil && !r.Dir {
				if err := b.t.SetAside(ctx, dst); err != nil {
					b.problem(id, rel, err)
					return fs.SkipDir
				}
			}
			if _, err := b.mkdirs(ctx, dst); err != nil {
				if fatal(err) {
					return err
				}
				b.problem(id, rel, err)
				return fs.SkipDir
			}
			return nil
		case !info.Mode().IsRegular():
			b.set(id, func(v *BackupView) { v.Skipped++ })
			return nil
		case st.Flags&unix.SF_DATALESS != 0:
			b.set(id, func(v *BackupView) { v.CloudOnly++ })
			return nil
		}
		if !b.set(id, func(v *BackupView) { v.Files++; v.Bytes += info.Size() }) {
			return errRemoved
		}
		j := job{src: p, dst: dst, seen: fp.Seen{Size: info.Size(), ModTime: info.ModTime(), Changed: time.Unix(st.Ctimespec.Unix())}}
		if err := b.follow(ctx, p, dst); err != nil {
			b.problem(id, rel, err)
			return nil
		}
		if r, err := b.t.S.ByPath(dst); err == nil {
			if r.Dir {
				if err := b.t.SetAside(ctx, dst); err != nil {
					b.problem(id, rel, err)
					return nil
				}
			} else if b.t.Copied(dst, j.seen) {
				return nil
			}
		}
		if age := time.Since(j.seen.ModTime); age >= 0 && age < backupSettle {
			if !sleep(ctx, backupSettle-age) {
				return ctx.Err()
			}
		}
		portion = append(portion, j)
		if bytes += j.seen.Size; len(portion) >= backupPortion || bytes >= backupPortionBytes {
			return send()
		}
		return nil
	}), send())
}

// mkdirs finds or makes a folder of the drive.
func (b *backups) mkdirs(ctx context.Context, p string) (string, error) {
	if r, err := b.t.S.ByPath(p); err == nil {
		if !r.Dir {
			return "", errors.New("a file of this name was backed up before")
		}
		return r.ID, nil
	}
	parent := fp.RootID
	if d := path.Dir(p); d != "." {
		var err error
		if parent, err = b.mkdirs(ctx, d); err != nil {
			return "", err
		}
	}
	if b.t.Twin(p) != "" {
		return "", fp.ErrTwin
	}
	r, err := b.t.MakeDir(ctx, parent, path.Base(p))
	if err != nil {
		return "", err
	}
	return r.ID, nil
}

// copy puts a portion in the upload queue, once the one before has left it.
func (b *backups) copy(ctx context.Context, id string, list []job) error {
	if err := b.drained(ctx, id, BackupFolder); err != nil {
		return err
	}
	if !b.set(id, func(v *BackupView) { v.State = "copying" }) {
		return errRemoved
	}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	next := make(chan job)
	for range backupWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range next {
				mu.Lock()
				stop := first != nil || ctx.Err() != nil
				mu.Unlock()
				if stop {
					continue
				}
				copied, err := b.one(ctx, j)
				switch {
				case err == nil:
					if !b.set(id, func(v *BackupView) {
						if copied {
							v.Copied++
							v.CopiedBytes += j.seen.Size
						}
					}) {
						err = errRemoved
					}
				case errors.Is(err, os.ErrNotExist) && gone(j.src):
					continue // deleted meanwhile
				}
				if err == nil {
					continue
				}
				if fatal(err) || ctx.Err() != nil {
					mu.Lock()
					first = err
					mu.Unlock()
					continue
				}
				b.problem(id, filepath.Base(j.src), err)
			}
		}()
	}
	for _, j := range list {
		next <- j
	}
	close(next)
	wg.Wait()
	if first == nil {
		first = ctx.Err()
	}
	return first
}

// follow renames the copy of an item whose original only changed its name in
// a way the Mac's disk ignores, "Photo.jpg" to "photo.jpg".
func (b *backups) follow(ctx context.Context, src, dst string) error {
	if _, err := b.t.S.ByPath(dst); err == nil {
		return nil
	}
	old := b.t.Twin(dst)
	if old == "" {
		return nil
	}
	here, err := os.ReadDir(filepath.Dir(src))
	if err != nil {
		return err
	}
	for _, d := range here {
		if d.Name() == old {
			return nil // both are there: a disk that tells them apart
		}
	}
	r, err := b.t.S.ByPath(path.Join(path.Dir(dst), old))
	if err != nil {
		return err
	}
	name := path.Base(dst)
	_, err = b.t.Update(ctx, r.ID, fp.ItemChange{Name: &name})
	return err
}

func gone(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, os.ErrNotExist)
}

func (b *backups) one(ctx context.Context, j job) (copied bool, err error) {
	dir, err := b.mkdirs(ctx, path.Dir(j.dst))
	if err != nil {
		return false, err
	}
	return b.t.CopyOriginal(ctx, dir, path.Base(j.dst), &fp.Original{Path: j.src, Seen: j.seen})
}

// drained waits until the cloud has everything under folder.
func (b *backups) drained(ctx context.Context, id, folder string) error {
	for b.up.q.Under(folder) {
		state := "uploading"
		if b.e.ctl.Paused() {
			state = "paused"
		}
		if !b.set(id, func(v *BackupView) { v.State = state }) {
			return errRemoved
		}
		if !sleep(ctx, backupPoll) {
			return ctx.Err()
		}
	}
	return nil
}
