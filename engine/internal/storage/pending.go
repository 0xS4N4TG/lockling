package storage

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// The staging cache under a cache folder: rclone keeps each file's data in
// vfs/ and a small JSON file about it, at the same path, in vfsMeta/.
const (
	cacheData = "vfs"
	cacheMeta = "vfsMeta"
)

// WaitingInCache counts the files in a cache folder that still have to
// upload. Versions up to 0.1.7 left them there; Adopt moves them into the
// upload queue.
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
