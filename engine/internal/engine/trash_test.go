package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakeb2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedropbox"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakes3"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/r2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
	"github.com/rclone/rclone/fs"
)

// trashEnv is one fake provider and a way to start engines ("Macs") on it.
type trashEnv struct {
	name string
	// mac starts an engine signed in to the provider.
	mac func(t *testing.T) (*Engine, client)
	// files lists every stored file by path, without a leading slash.
	files func() []string
}

func (v trashEnv) under(prefix string) []string {
	var out []string
	for _, f := range v.files() {
		if strings.HasPrefix(f, prefix+"/") && !strings.HasSuffix(f, ".lockling-dir") {
			out = append(out, f)
		}
	}
	return out
}

func trashEnvs(t *testing.T, fn func(t *testing.T, v trashEnv)) {
	t.Run("r2", func(t *testing.T) {
		srv := fakes3.New("lockling-test")
		t.Cleanup(srv.Close)
		fn(t, trashEnv{
			name: "r2",
			mac: func(t *testing.T) (*Engine, client) {
				e, c := providerEngine(t, func(cfg *Config) {})
				bucket := r2.NewStaticBucket("lockling-test", srv.URL, "test-key", "test-secret")
				e.mu.Lock()
				b := &storage.Backend{TopFolder: "Sealdrive", R2: bucket}
				e.installR2Session(b, &r2.Session{Account: r2.Account{ID: "acct", Name: "Test"}, Bucket: "lockling-test"})
				e.mu.Unlock()
				return e, c
			},
			files: srv.Keys,
		})
	})
	t.Run("b2", func(t *testing.T) {
		srv := fakeb2.New(b2KeyID, b2KeyVal, "lockling-test")
		t.Cleanup(srv.Close)
		fn(t, trashEnv{
			name: "b2",
			mac: func(t *testing.T) (*Engine, client) {
				e, c := providerEngine(t, func(cfg *Config) { cfg.b2Endpoint = srv.URL })
				body := map[string]string{"keyId": b2KeyID, "applicationKey": b2KeyVal, "bucket": "lockling-test"}
				if code := c.do("POST", "/auth/backblaze/connect", body, nil); code != 200 {
					t.Fatalf("connect b2: %d", code)
				}
				return e, c
			},
			files: srv.Names,
		})
	})
	t.Run("dropbox", func(t *testing.T) {
		srv := fakedropbox.New(t, "appkey123456", "refresh-secret-1")
		ci := fs.GetConfig(context.Background())
		oldProxy, oldCA := ci.HTTPProxy, ci.CaCert
		ci.HTTPProxy, ci.CaCert = srv.Proxy.URL, srv.CACertFiles()
		t.Cleanup(func() { ci.HTTPProxy, ci.CaCert = oldProxy, oldCA })
		fn(t, trashEnv{
			name: "dropbox",
			mac: func(t *testing.T) (*Engine, client) {
				e, c := providerEngine(t, func(cfg *Config) { cfg.DropboxAppKey, cfg.dropboxAPIBase = "appkey123456", srv.HTTP.URL })
				if code := c.do("POST", "/session", map[string]string{"provider": "dropbox", "token": srv.Token()}, nil); code != 200 {
					t.Fatalf("dropbox session: %d", code)
				}
				return e, c
			},
			files: func() []string {
				var out []string
				for _, f := range srv.Files() {
					out = append(out, strings.TrimPrefix(f, "/"))
				}
				return out
			},
		})
	})
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func sum(b []byte) [32]byte { return sha256.Sum256(b) }

func trashList(t *testing.T, c client) []DeletedItem {
	t.Helper()
	var items []DeletedItem
	if code := c.do("GET", "/trash", nil, &items); code != 200 {
		t.Fatalf("GET /trash: %d", code)
	}
	return items
}

func trashItem(t *testing.T, c client, name string) DeletedItem {
	t.Helper()
	for _, it := range trashList(t, c) {
		if it.Name == name {
			return it
		}
	}
	t.Fatalf("%q isn't in Recently Deleted: %v", name, trashList(t, c))
	return DeletedItem{}
}

func readDrive(t *testing.T, e *Engine, name string) []byte {
	t.Helper()
	st, err := e.stackOrErr()
	if err != nil {
		t.Fatal(err)
	}
	st.VFS.FlushDirCache()
	b, err := load(e, name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return b
}

// The whole of Recently Deleted for R2, B2 and Dropbox through the engine's
// HTTP API: delete, list, restore, never overwrite, delete forever, shared
// between Macs, and the 30-day clean-up.
func TestRecentlyDeletedEndToEnd(t *testing.T) {
	oldEvery := trashEvery
	trashEvery = 150 * time.Millisecond
	t.Cleanup(func() { trashEvery = oldEvery })

	trashEnvs(t, func(t *testing.T, v trashEnv) {
		// A clock the test can move forward.
		var clockMu sync.Mutex
		now := time.Now()
		clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
		advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

		e1, c1 := v.mac(t)
		e1.trashNow = clock
		var keys Keys
		if code := c1.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys); code != 200 {
			t.Fatalf("create vault: %d", code)
		}
		// A cache size no other test uses: rclone shares one file layer
		// between connects with the same name and options.
		cacheSize := map[string]string{"r2": "5G", "b2": "6G", "dropbox": "7G"}[v.name]
		connect := func(c client) {
			t.Helper()
			if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey, "cacheMaxSize": cacheSize}, nil); code != 200 {
				t.Fatalf("connect drive: %d", code)
			}
		}
		connect(c1)

		st, _ := e1.stackOrErr()
		notes := randomBytes(150*1024 + 9)
		deep := randomBytes(40 * 1024)
		other := []byte("other file, first version")
		_ = st.VFS.MkdirAll("Projects/sub", 0o777)
		_ = st.VFS.MkdirAll("Projects/Empty", 0o777)
		save(t, e1, "Projects/notes.txt", notes)
		save(t, e1, "Projects/sub/deep.bin", deep)
		save(t, e1, "Other.txt", other)
		waitFor(t, "the files to reach storage", func() bool { return len(v.under("Sealdrive/data")) >= 3 })
		waitIdle(t, c1)

		// Delete a file: it leaves the drive and shows in Recently Deleted
		// with its real name, size and dates.
		start := time.Now()
		if code := c1.do("POST", "/files/delete", map[string]string{"path": "Other.txt"}, nil); code != 200 {
			t.Fatalf("delete: %d", code)
		}
		waitFor(t, "Recently Deleted to list the file", func() bool {
			for _, it := range trashList(t, c1) {
				if it.Name == "Other.txt" {
					return true
				}
			}
			return false
		})
		it := trashItem(t, c1, "Other.txt")
		if it.IsDir || it.Size != int64(len(other)) {
			t.Fatalf("item: %+v", it)
		}
		if it.DeletedAt.Before(start.Add(-time.Minute)) || it.DeletedAt.After(time.Now().Add(time.Minute)) {
			t.Fatalf("deletedAt: %v", it.DeletedAt)
		}
		if got := it.ExpiresAt.Sub(it.DeletedAt); got != 30*24*time.Hour {
			t.Fatalf("expires after %v, want 30 days", got)
		}
		for _, f := range v.under("Sealdrive/data") {
			if strings.Contains(f, "Other") {
				t.Fatalf("a plain name in storage: %s", f)
			}
		}

		// A folder is one item; the files inside are not listed apart.
		if code := c1.do("POST", "/files/delete", map[string]string{"path": "Projects"}, nil); code != 200 {
			t.Fatalf("delete folder: %d", code)
		}
		waitFor(t, "Recently Deleted to list the folder", func() bool { return len(trashList(t, c1)) == 2 })
		folder := trashItem(t, c1, "Projects")
		if !folder.IsDir {
			t.Fatalf("folder: %+v", folder)
		}
		if n := len(v.under("Sealdrive/data")); n != 0 {
			t.Fatalf("%d files left in the drive: %v", n, v.under("Sealdrive/data"))
		}
		// Finder's Trash lists the same two items.
		var kids struct{ Items []fp.Item }
		if code := c1.do("GET", "/fp/children?id=trash", nil, &kids); code != 200 || len(kids.Items) != 2 {
			t.Fatalf("Finder trash: %d %+v", code, kids)
		}
		waitIdle(t, c1)

		// Another Mac (a new engine on the same storage) sees both.
		if code := c1.do("POST", "/drive/eject", nil, nil); code != 200 {
			t.Fatalf("eject: %d", code)
		}
		e2, c2 := v.mac(t)
		e2.trashNow = clock
		if code := c2.do("POST", "/vault/unlock", map[string]string{"password": "a good long password"}, &keys); code != 200 {
			t.Fatalf("unlock: %d", code)
		}
		connect(c2)
		if items := trashList(t, c2); len(items) != 2 {
			t.Fatalf("the other Mac sees %v", items)
		}

		// Restore the folder: nested files come back with the same bytes
		// (read through the integrity check), and so does the empty folder.
		folder = trashItem(t, c2, "Projects")
		if code := c2.do("POST", "/trash/restore", map[string]string{"id": folder.ID}, nil); code != 200 {
			t.Fatalf("restore folder: %d", code)
		}
		if sum(readDrive(t, e2, "Projects/notes.txt")) != sum(notes) || sum(readDrive(t, e2, "Projects/sub/deep.bin")) != sum(deep) {
			t.Fatal("restored files differ")
		}
		st2, _ := e2.stackOrErr()
		if fi, err := st2.VFS.Stat("Projects/Empty"); err != nil || !fi.IsDir() {
			t.Fatalf("empty folder not restored: %v", err)
		}
		var files []FileInfo
		c2.do("GET", "/files?path=Projects", nil, &files)
		if len(files) != 3 {
			t.Fatalf("listing: %+v", files)
		}

		// Restore onto a name that is taken, here by a file still uploading:
		// nothing is overwritten.
		save(t, e2, "Other.txt", []byte("newer file"))
		other1 := trashItem(t, c2, "Other.txt")
		if code := c2.do("POST", "/trash/restore", map[string]string{"id": other1.ID}, nil); code != 200 {
			t.Fatalf("restore other: %d", code)
		}
		// (The new file hasn't uploaded yet; the restore keeps clear of its name.)
		waitIdle(t, c2)
		if got := readDrive(t, e2, "Other.txt"); string(got) != "newer file" {
			t.Fatalf("Other.txt was overwritten: %q", got)
		}
		if got := readDrive(t, e2, "Other (restored).txt"); !bytes.Equal(got, other) {
			t.Fatalf("restored copy: %q", got)
		}
		if n := len(trashList(t, c2)); n != 0 {
			t.Fatalf("%d items left after restoring both", n)
		}
		if n := len(v.under("Sealdrive/trash")); n != 0 {
			t.Fatalf("%d files left in the trash folder: %v", n, v.under("Sealdrive/trash"))
		}
		waitIdle(t, c2)

		// Delete forever, one and many.
		save(t, e2, "a.txt", []byte("a"))
		save(t, e2, "b.txt", []byte("b"))
		save(t, e2, "c.txt", []byte("c"))
		waitIdle(t, c2)
		var failed struct{ Failed []DeleteFailure }
		if code := c2.do("POST", "/files/delete", map[string]any{"paths": []string{"a.txt", "b.txt", "c.txt"}}, &failed); code != 200 || len(failed.Failed) != 0 {
			t.Fatalf("delete many: %d %+v", code, failed)
		}
		waitFor(t, "three deleted items", func() bool { return len(trashList(t, c2)) == 3 })
		a := trashItem(t, c2, "a.txt")
		if code := c2.do("POST", "/trash/delete", map[string]string{"id": a.ID}, nil); code != 200 {
			t.Fatalf("delete forever: %d", code)
		}
		if n := len(v.under("Sealdrive/trash")); n != 4 {
			t.Fatalf("trash folder holds %d files, want 2 items of 2", n)
		}
		rest := []string{trashItem(t, c2, "b.txt").ID, trashItem(t, c2, "c.txt").ID}
		if code := c2.do("POST", "/trash/delete", map[string]any{"ids": rest}, &failed); code != 200 || len(failed.Failed) != 0 {
			t.Fatalf("delete forever many: %d %+v", code, failed)
		}
		if n := len(trashList(t, c2)) + len(v.under("Sealdrive/trash")); n != 0 {
			t.Fatalf("not empty after delete forever: %d", n)
		}
		// An ID that isn't in the list is refused.
		if code := c2.do("POST", "/trash/restore", map[string]string{"id": "0123456789abcdef0123456789abcdef"}, nil); code != 400 {
			t.Fatalf("made-up ID: %d", code)
		}

		// After 30 days the engine empties Recently Deleted by itself.
		save(t, e2, "old.txt", []byte("old"))
		waitIdle(t, c2)
		c2.do("POST", "/files/delete", map[string]string{"path": "old.txt"}, nil)
		waitFor(t, "old.txt in Recently Deleted", func() bool { return len(trashList(t, c2)) == 1 })
		advance(29 * 24 * time.Hour)
		time.Sleep(3 * trashEvery)
		if n := len(trashList(t, c2)); n != 1 {
			t.Fatalf("removed too early: %d items", n)
		}
		advance(2 * 24 * time.Hour)
		waitFor(t, "the old item to be wiped", func() bool {
			return len(trashList(t, c2)) == 0 && len(v.under("Sealdrive/trash")) == 0
		})
		c2.do("POST", "/drive/eject", nil, nil)
	})
}

// Finder: moving an item to the Trash and back keeps its ID, and emptying
// the Trash deletes for good.
func TestRecentlyDeletedFromFinder(t *testing.T) {
	trashEnvs(t, func(t *testing.T, v trashEnv) {
		e, c := v.mac(t)
		var keys Keys
		c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys)
		cacheSize := map[string]string{"r2": "8G", "b2": "9G", "dropbox": "10G"}[v.name]
		if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey, "cacheMaxSize": cacheSize}, nil); code != 200 {
			t.Fatalf("connect: %d", code)
		}
		defer c.do("POST", "/drive/eject", nil, nil)

		clip := randomBytes(64 * 1024)
		code, _, body := c.raw("PUT", "/fp/content?parent=root&name=clip.mov", bytes.NewReader(clip), nil)
		var made struct{ Item fp.Item }
		_ = json.Unmarshal(body, &made)
		if code != 200 || made.Item.ID == "" {
			t.Fatalf("create: %d %s", code, body)
		}
		waitIdle(t, c)
		waitFor(t, "the file in storage", func() bool { return len(v.under("Sealdrive/data")) == 1 })

		// Finder offers "Move to Trash".
		var item struct{ NoTrash bool }
		if code := c.do("GET", "/fp/lookup?path=clip.mov", nil, &item); code != 200 || item.NoTrash {
			t.Fatalf("noTrash: %d %+v", code, item)
		}
		move := func(id, parent string) (int, fp.Item) {
			var out fp.Item
			buf, _ := json.Marshal(map[string]string{"id": id, "parent": parent})
			code, _, b := c.raw("POST", "/fp/item", bytes.NewReader(buf), nil)
			if code != 200 {
				t.Logf("POST /fp/item: %d %s", code, b)
			}
			_ = json.Unmarshal(b, &out)
			return code, out
		}
		code, moved := move(made.Item.ID, "trash")
		if code != 200 || moved.Parent != "trash" || moved.ID != made.Item.ID {
			t.Fatalf("move to Trash: %d %+v", code, moved)
		}
		waitFor(t, "the file to reach the trash folder", func() bool {
			return len(v.under("Sealdrive/data")) == 0 && len(v.under("Sealdrive/trash")) == 2
		})
		// It is the same item in Finder's Trash (same ID) and in the app.
		var kids struct{ Items []fp.Item }
		c.do("GET", "/fp/children?id=trash", nil, &kids)
		if len(kids.Items) != 1 || kids.Items[0].ID != made.Item.ID || kids.Items[0].Name != "clip.mov" || kids.Items[0].Trashed == nil {
			t.Fatalf("Finder trash: %+v", kids.Items)
		}
		if it := trashItem(t, c, "clip.mov"); it.Size != int64(len(clip)) {
			t.Fatalf("app list: %+v", it)
		}
		// Quick Look in the Trash reads the file.
		if code, _, b := c.raw("GET", "/fp/content?id="+made.Item.ID, nil, nil); code != 200 || !bytes.Equal(b, clip) {
			t.Fatalf("reading from the Trash: %d, %d bytes", code, len(b))
		}

		// Put Back.
		if code, _, b := c.raw("GET", "/fp/item?id="+made.Item.ID, nil, nil); code != 200 {
			t.Fatalf("item before Put Back: %d %s", code, b)
		}
		code, back := move(made.Item.ID, "root")
		if code != 200 || back.Parent != "root" || back.ID != made.Item.ID || back.Name != "clip.mov" {
			t.Fatalf("Put Back: %d %+v", code, back)
		}
		if got := readDrive(t, e, "clip.mov"); !bytes.Equal(got, clip) {
			t.Fatal("restored file differs")
		}
		if code, _, b := c.raw("GET", "/fp/content?id="+made.Item.ID, nil, nil); code != 200 || !bytes.Equal(b, clip) {
			t.Fatalf("reading after Put Back: %d, %d bytes", code, len(b))
		}
		c.do("GET", "/fp/children?id=trash", nil, &kids)
		if len(kids.Items) != 0 {
			t.Fatalf("Finder trash after Put Back: %+v", kids.Items)
		}
		waitFor(t, "the trash folder to empty", func() bool { return len(v.under("Sealdrive/trash")) == 0 })

		// Empty the Trash: trash it again, then delete it there.
		if code, _ := move(made.Item.ID, "trash"); code != 200 {
			t.Fatalf("trash again: %d", code)
		}
		waitFor(t, "the item in the Trash", func() bool {
			c.do("GET", "/fp/children?id=trash", nil, &kids)
			return len(kids.Items) == 1
		})
		code, _, b := c.raw("POST", "/fp/delete?id="+kids.Items[0].ID, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("delete from the Trash: %d %s", code, b)
		}
		waitFor(t, "storage to be empty", func() bool {
			return len(v.under("Sealdrive/trash"))+len(v.under("Sealdrive/data")) == 0
		})
		if n := len(trashList(t, c)); n != 0 {
			t.Fatalf("app list after emptying: %d", n)
		}
	})
}
