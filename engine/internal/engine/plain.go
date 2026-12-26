package engine

import (
	"context"
	"errors"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
)

// Files that aren't encrypted: a folder of the drive that the person can
// turn on. See storage.PlainFolder.

func (e *Engine) plainFile(vaultID string) string {
	return filepath.Join(e.cfg.SupportDir, "unencrypted-"+vaultID)
}

func (e *Engine) plainAllowed(vaultID string) bool {
	_, err := os.Stat(e.plainFile(vaultID))
	return err == nil
}

// SetPlainAllowed shows or hides the folder. Hiding it deletes nothing.
func (e *Engine) SetPlainAllowed(ctx context.Context, on bool) error {
	e.driveMu.Lock() // not while the drive connects or closes
	defer e.driveMu.Unlock()
	t, err := e.fpTreeOrErr()
	if err != nil {
		return err
	}
	e.mu.Lock()
	st, vf, up := e.stack, e.vf, e.up
	e.mu.Unlock()
	if st == nil || vf == nil || up == nil {
		return ErrNotConnected
	}
	if on == e.plainAllowed(vf.VaultID) && on == st.Plain(storage.PlainFolder) {
		return nil
	}
	file := e.plainFile(vf.VaultID)
	if on {
		// A private folder of that name would seem to lose its files.
		list, err := t.ReadDir(ctx, "")
		if err != nil {
			return err
		}
		for _, n := range list {
			if strings.EqualFold(n.Name, storage.PlainFolder) {
				return badRequest{errors.New("you already have a \"" + n.Name + "\" in Lockling; rename it first")}
			}
		}
	}
	err = t.Locked(func() error {
		// A move that is under way was planned for how it was until now.
		if t.Moving(storage.PlainFolder) {
			return badRequest{errors.New("something is being moved to or from \"" + storage.PlainFolder + "\"; try again when it is done")}
		}
		// Files on their way there would end up on the other side.
		if up.q.Under(storage.PlainFolder) {
			if on {
				return badRequest{errors.New("files are still uploading to a folder with that name; try again when they are done")}
			}
			return badRequest{errors.New("files in \"" + storage.PlainFolder + "\" are still uploading; try again when they are done")}
		}
		if on {
			// Private files that were in a private folder of this name and
			// were deleted before they uploaded must not come back to it.
			if err := up.q.MoveKept(storage.PlainFolder, storage.PlainFolder+" (private)"); err != nil {
				return err
			}
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				return err
			}
			if err := st.SetPlain(true); err != nil {
				_ = os.Remove(file)
				return err
			}
			return nil
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return st.SetPlain(false)
	})
	if err != nil {
		return err
	}
	e.invalidateIndex()
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := t.SyncIDs(sctx, fp.RootID); err != nil {
		log.Printf("show the change in Finder: %v", err) // the next look at the drive does
	} else if r, err := t.S.ByPath(storage.PlainFolder); err == nil && on {
		if err := t.SyncUnder(sctx, r.ID); err != nil {
			log.Printf("list the folder for files that aren't encrypted: %v", err)
		}
	}
	return nil
}

// exposed notes that something private moved to where it isn't encrypted,
// for the app to say so.
func (e *Engine) exposed(name string) {
	e.mu.Lock()
	e.exposedN++
	e.exposedName = name
	e.mu.Unlock()
}

func (e *Engine) stayed(name string, plain bool) {
	msg := "\"" + name + "\" moved, but its old copy couldn't be deleted. Both are in Lockling now."
	if plain {
		msg = "\"" + name + "\" is encrypted now, but its readable copy is still in \"" + storage.PlainFolder + "\" because it couldn't be deleted. Delete it there."
	}
	e.setErr(errors.New(msg))
}

// otherKind refuses to put something back where it would be out of sight: a
// private item in the folder that isn't encrypted now, or the reverse.
func (e *Engine) otherKind(st *storage.Stack, id, p string) error {
	on := st.Plain(storage.PlainFolder)
	switch plain := e.plainInTrash(id); {
	case plain && !on:
		return badRequest{errors.New("this file isn't encrypted; turn on \"Allow unencrypted files\" in Settings to put it back")}
	case !plain && on && storage.InPlain(p):
		return badRequest{errors.New("this comes from a private folder named \"" + storage.PlainFolder + "\"; turn off \"Allow unencrypted files\" in Settings to put it back")}
	}
	return nil
}

// restoredName is the name of something put back while another item has its
// name. raw and the answer are as the cloud has them.
func (e *Engine) restoredName(st *storage.Stack, id string) func(raw string) (string, error) {
	e.mu.Lock()
	dir := e.trashDirs[id]
	e.mu.Unlock()
	return func(raw string) (string, error) {
		name, err := raw, error(nil)
		plain := e.plainInTrash(id)
		if !plain {
			if name, err = st.Cipher.DecryptFileName(raw); err != nil {
				return "", err
			}
		}
		ext := path.Ext(name)
		if dir || ext == name {
			ext = ""
		}
		end := " (restored " + time.Now().Format("2006-01-02 150405") + ")" + ext
		stem := []rune(strings.TrimSuffix(name, ext))
		for len(stem) > 1 && len(string(stem))+len(end) > 255 {
			stem = stem[:len(stem)-1]
		}
		name = string(stem) + end
		if !plain {
			name = st.Cipher.EncryptFileName(name)
		}
		return name, nil
	}
}

// wasPlain says whether a deleted item, whose name isn't encrypted, comes
// from the folder where that is so.
func (e *Engine) wasPlain(ctx context.Context, st *storage.Stack, id, parentID string) bool {
	if parentID != "" && parentID == st.PlainID(ctx) {
		return true
	}
	e.mu.Lock()
	s := e.fpStore
	e.mu.Unlock()
	if s == nil {
		return false
	}
	for _, x := range []string{id, parentID} {
		if x == "" {
			continue
		}
		if r, err := s.ByDriveID(x); err == nil && (storage.InPlain(r.Path) || storage.InPlain(r.Origin)) {
			return true
		}
	}
	return false
}

func (e *Engine) plainInTrash(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.plainTrash[id]
}

func (e *Engine) isTrashDir(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.trashDirs[id]
}

// relistAfter is when a folder that came out of Google's bin is listed
// again. Google takes what is inside out one after the other, and until then
// it doesn't list it. Files that come late would seem lost.
var relistAfter = []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// relist lists a folder again a few times, or the drive if p is "".
func (e *Engine) relist(p string) {
	t, err := e.fpTreeOrErr()
	if err != nil {
		return
	}
	began := time.Now()
	go func() {
		for _, at := range relistAfter {
			time.Sleep(time.Until(began.Add(at)))
			if now, err := e.fpTreeOrErr(); err != nil || now != t {
				return // the drive closed
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			if err := t.Relist(ctx, p); err != nil {
				log.Printf("list a restored folder again: %v", err)
			}
			e.fpSyncBin() // finds parts that Restore missed
			cancel()
		}
	}()
}

func (e *Engine) backendIs(any ...storage.Provider) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range any {
		if e.backend != nil && e.backend.Provider() == p {
			return true
		}
	}
	return false
}
