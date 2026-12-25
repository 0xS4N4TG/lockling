package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	rfs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscache/writeback"
)

// The staging cache under a cache folder: rclone keeps each file's data in
// vfs/ and a small JSON file about it, at the same path, in vfsMeta/.
const (
	cacheData = "vfs"
	cacheMeta = "vfsMeta"
)

// WaitingInCache counts the files in a cache folder that still have to
// upload. They exist nowhere else: Finder was told they are saved. The next
// Open with the same cache folder uploads them.
func WaitingInCache(cacheDir string) (int, error) {
	return walkCache(cacheDir, false)
}

// ClearUploaded deletes the decrypted copies in a cache folder, except of
// files that still have to upload. It returns how many of those there are.
// Nothing may be using the cache.
func ClearUploaded(cacheDir string) (int, error) {
	return walkCache(cacheDir, true)
}

func walkCache(cacheDir string, clear bool) (waiting int, err error) {
	meta, data := filepath.Join(cacheDir, cacheMeta), filepath.Join(cacheDir, cacheData)
	var dirs []string
	err = filepath.WalkDir(meta, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(meta, p)
		if err != nil {
			return err
		}
		copyPath := filepath.Join(data, rel)
		if d.IsDir() {
			dirs = append(dirs, p, copyPath)
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var info struct{ Dirty bool }
		if json.Unmarshal(b, &info) != nil {
			return nil // can't tell whether it was uploaded: leave it
		}
		if info.Dirty {
			_, err := os.Stat(copyPath)
			if err == nil {
				waiting++
				return nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		if !clear {
			return nil
		}
		// The data first: if this stops halfway, what is left still says
		// what it is.
		for _, f := range []string{copyPath, p} {
			if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	if clear {
		// Deepest first. A folder that still holds something stays.
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = os.Remove(dirs[i])
		}
	}
	return waiting, err
}

// holdBack is the upload delay while leftover files are being taken up: long
// enough that none starts to upload before relink is done with it.
const holdBack = time.Hour

// relink takes up the files an earlier run left in the upload queue. rclone
// queues them itself, but doesn't tell its file listing when they have
// uploaded. The listing then has no stored file for them, takes the cached
// copy for stale and drops it, and they read as empty. Opening and closing
// each one through the VFS makes that connection. v must have been opened
// with the holdBack delay; writeBack is the normal one.
func relink(ctx context.Context, v *vfs.VFS, writeBack time.Duration) error {
	v.Opt.WriteBack = rfs.Duration(writeBack)
	name := rfs.ConfigString(v.Fs())
	out, err := rc.Calls.Get("vfs/queue").Fn(ctx, rc.Params{"fs": name})
	if err != nil {
		return err
	}
	queue, ok := out["queue"].([]writeback.QueueInfo)
	if !ok {
		return errors.New("unexpected upload queue format")
	}
	var errs []error
	for _, it := range queue {
		if err := reopen(v, it.Name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", it.Name, err))
		}
		// Upload it even so: that is what keeps it safe.
		_, err := rc.Calls.Get("vfs/queue-set-expiry").Fn(ctx, rc.Params{"fs": name, "id": int64(it.ID), "expiry": writeBack.Seconds()})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", it.Name, err))
		}
	}
	return errors.Join(errs...)
}

func reopen(v *vfs.VFS, name string) error {
	h, err := v.OpenFile(name, os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	// Opening is put off until the file is used; seeking to the end counts.
	_, err = h.Seek(0, io.SeekEnd)
	return errors.Join(err, h.Close())
}

// MoveCache moves a cache folder to a new place, with the files in it that
// still have to upload. When there is already a cache at the new place, only
// those files move, and one that is waiting at both places stays at the old
// one too: neither may be lost. Nothing may be using either folder. It can
// be stopped at any point and run again.
func MoveCache(from, to string) error {
	if _, err := os.Stat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := os.Stat(to); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		return os.Rename(from, to)
	} else if err != nil {
		return err
	}
	// What is left after this still has to upload.
	if _, err := ClearUploaded(from); err != nil {
		return err
	}
	meta := filepath.Join(from, cacheMeta)
	return filepath.WalkDir(meta, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(meta, p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var info struct{ Dirty bool }
		if json.Unmarshal(b, &info) != nil || !info.Dirty {
			return nil
		}
		newData, newMeta := filepath.Join(to, cacheData, rel), filepath.Join(to, cacheMeta, rel)
		if taken, err := waitingFile(newData, newMeta); err != nil || taken {
			return err
		}
		for _, f := range []string{newData, newMeta} {
			if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
				return err
			}
		}
		// The note that it has to upload is at the new place before the
		// data is, and leaves the old one last, so a file is never without.
		if err := os.WriteFile(newMeta, b, 0o600); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(from, cacheData, rel), newData); err != nil {
			return err
		}
		return os.Remove(p)
	})
}

// waitingFile says whether the cached file with this data and note still
// has to upload.
func waitingFile(data, meta string) (bool, error) {
	b, err := os.ReadFile(meta)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var info struct{ Dirty bool }
	if json.Unmarshal(b, &info) != nil || !info.Dirty {
		return false, nil
	}
	_, err = os.Stat(data)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
