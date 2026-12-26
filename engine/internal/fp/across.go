package fp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/vfs"
	bolt "go.etcd.io/bbolt"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// Moving something in or out of the folder that isn't encrypted changes how
// it is stored, so the cloud can't do it. The files are taken into the upload
// queue under their new path, all of them, and only then does the old copy
// go, to the bin. From there on the queue keeps them until the cloud has
// them, like any file saved in Finder.

// ErrFixed is the refusal to rename, move or delete the folder itself.
var ErrFixed = badRequest{errors.New("this folder can't be renamed, moved or deleted; turn it off in Lockling's settings")}

func (t *Tree) fixed(p string) bool { return t.opt.Fixed != nil && t.opt.Fixed(p) }

func (t *Tree) plain(p string) bool { return t.opt.Plain != nil && t.opt.Plain(p) }

// across says whether a move from op to np changes how the file is stored.
func (t *Tree) across(op, np string) bool { return t.plain(op) != t.plain(np) }

type carried struct {
	from, to string
	e        entry
	staged   *queue.Staged
	waiting  bool // only the queue has it, so its path is all that changes
}

// moveAcross does such a move. Both paths are held; call it without mu.
func (t *Tree) moveAcross(ctx context.Context, op, np string) error {
	q := t.opt.Queue
	if q == nil {
		return errors.New("moving in or out of this folder needs the upload queue")
	}
	if t.taken2(np, op) {
		return ErrExists
	}
	if t.opt.Hold != nil {
		defer t.opt.Hold(op, np)()
	}
	Forget(t.V, op)
	files, dirs, err := t.under(ctx, op, np)
	if err != nil {
		return err
	}
	var total int64
	for _, f := range files {
		if err := t.fits(f.to); err != nil {
			return err
		}
		if !f.waiting {
			total += f.e.Size
		}
	}
	if t.opt.Room != nil {
		if err := t.opt.Room(total); err != nil {
			return err
		}
	}
	if err := q.Room(total, spare(total)); err != nil {
		return err
	}
	defer func() {
		for _, f := range files {
			if f.staged != nil {
				f.staged.Discard()
			}
		}
	}()
	if err := t.carry(ctx, files); err != nil {
		return fmt.Errorf("nothing was moved: %w", err)
	}
	for _, d := range dirs {
		if err := t.V.Mkdir(d, 0o700); err != nil && !errors.Is(err, vfs.EEXIST) {
			return err
		}
	}
	for _, f := range files {
		if f.waiting {
			err = q.Moved(f.from, f.to)
		} else {
			_, err = f.staged.Commit(f.to, "")
			f.staged = nil
		}
		if err != nil {
			return err
		}
	}
	if err := q.Settle(); err != nil {
		return err // the old copy stays
	}
	opt := t.opt
	opt.Hold = nil // held already
	for try := range removeTries {
		if err = RemoveQueued(ctx, t.V, op, nil, opt); err == nil || errors.Is(err, vfs.ENOENT) {
			return nil
		}
		log.Printf("remove the old copy of something that moved: %v", err)
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(try+1) * removeAgain):
		}
		Forget(t.V, op)
	}
	// Both are there now, which loses nothing, and the next listing shows
	// it. But who made something private must know that it isn't yet.
	if t.opt.Stayed != nil {
		t.opt.Stayed(path.Base(op), t.plain(op))
	}
	return nil
}

// under lists the files at or below op, with where they go, and the folders
// to make there, outer ones first.
func (t *Tree) under(ctx context.Context, op, np string) (files []*carried, dirs []string, err error) {
	n, err := t.Stat(op)
	if err != nil {
		return nil, nil, err
	}
	add := func(p string, e entry) {
		w := false
		if q, ok := t.queued(p); ok {
			w = q.Waiting()
		}
		files = append(files, &carried{from: p, to: np + strings.TrimPrefix(p, op), e: e, waiting: w})
	}
	if !n.Dir {
		add(op, entry{Name: n.Name, Size: n.Size, ModTime: n.ModTime})
		return files, nil, nil
	}
	todo := []string{op}
	for len(todo) > 0 {
		d := todo[0]
		todo = todo[1:]
		dirs = append(dirs, np+strings.TrimPrefix(d, op))
		list, err := t.list(ctx, d)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range list {
			if e.Dir {
				todo = append(todo, join(d, e.Name))
			} else {
				add(join(d, e.Name), e)
			}
		}
	}
	return files, dirs, nil
}

// carry takes in the content of the files the queue doesn't have yet. It
// changes nothing in the drive.
func (t *Tree) carry(ctx context.Context, files []*carried) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, f := range files {
		if f.waiting {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if ctx.Err() != nil {
				return
			}
			var err error
			if q, ok := t.queued(f.from); ok {
				f.staged, err = t.opt.Queue.StageFile(path.Base(f.to), t.opt.Queue.File(q), f.e.ModTime)
			} else {
				var in File
				var size int64
				if in, size, err = t.openStored(f.from); err == nil {
					f.staged, err = t.opt.Queue.Stage(path.Base(f.to), in, size, f.e.ModTime)
					_ = in.Close()
				}
			}
			if err != nil {
				cancel(fmt.Errorf("%s: %w", path.Base(f.from), err))
			}
		}()
	}
	wg.Wait()
	return context.Cause(ctx)
}

// anew makes the records at or below r those of files that have yet to
// upload. Their old objects are in the bin: a record that kept the ID of one
// would be taken for deleted.
func anew(tx *bolt.Tx, r *Record) error {
	if r.DriveID != "" {
		if id := tx.Bucket(bDrive).Get([]byte(r.DriveID)); string(id) == r.ID {
			if err := tx.Bucket(bDrive).Delete([]byte(r.DriveID)); err != nil {
				return err
			}
		}
	}
	r.DriveID, r.MD5, r.Tag = "", "", ""
	if !r.Dir {
		r.Unsent, r.InQueue = true, true
	}
	if err := putRecord(tx, r, r.Path); err != nil {
		return err
	}
	if !r.Dir {
		return journal(tx, r.ID, false)
	}
	for _, id := range childIDs(tx, r.ID) {
		kid, err := getRecord(tx, id)
		if err != nil {
			continue
		}
		if err := anew(tx, kid); err != nil {
			return err
		}
	}
	return nil
}

// How often and how soon the old copy is tried again.
const removeTries = 4

var removeAgain = 500 * time.Millisecond

// acrossTime is how long such a move may take: it downloads the files.
const acrossTime = 12 * time.Hour

// Moving says whether p, or something it is in or that is in it, is being
// moved. Such a move doesn't hold mu all the time. Call it within Locked.
func (t *Tree) Moving(p string) bool {
	if t.isHeld(p) {
		return true
	}
	for q := range t.hold {
		if strings.HasPrefix(q, p+"/") {
			return true
		}
	}
	return false
}

// Locked runs fn while nothing is saved, moved or deleted.
func (t *Tree) Locked(fn func() error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++
	return fn()
}
