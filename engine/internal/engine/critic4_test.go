package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedrive"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakes3"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// Google says "slow down": how many requests before the queue rests?
func TestCriticRateLimit(t *testing.T) {
	for _, reason := range []string{"userRateLimitExceeded", "storageQuotaExceeded"} {
		t.Run(reason, func(t *testing.T) {
			srv := useDrive(t)
			m := driveMac(t, t.TempDir(), nil)
			save(t, m.e, "seed.txt", []byte("s"))
			for len(m.e.up.q.Waiting()) > 0 {
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(4 * time.Second)
			m.c.do("POST", "/uploads/pause", nil, nil)
			body := random(100 << 10)
			for i := range 40 {
				save(t, m.e, fmt.Sprintf("f%d.bin", i), body)
			}
			srv.Mu.Lock()
			srv.Hook = func(k string, w http.ResponseWriter, r *http.Request) bool {
				if strings.HasPrefix(k, "upload.") {
					_, _ = copyDiscard(r)
					fakedrive.Fail(w, 403, reason, "nope")
					return true
				}
				return false
			}
			srv.Mu.Unlock()
			srv.ResetCalls()
			m.c.do("POST", "/uploads/resume", nil, nil)
			for _, at := range []time.Duration{10 * time.Second, 60 * time.Second, 150 * time.Second} {
				t0 := time.Now()
				_ = t0
				time.Sleep(at - since(m, at))
				m.e.up.mu.Lock()
				until, tries := m.e.up.until, 0
				for _, r := range m.e.up.retry {
					tries += r.tries
				}
				m.e.up.mu.Unlock()
				t.Logf("%s after %v: requests %s; failed tries %d; resting=%v; shown to the person: %q", reason, at, sorted(srv.Snapshot()), tries, time.Until(until) > 0, m.e.Status().LastError)
			}
		})
	}
}

var began = map[*mac]time.Time{}

func since(m *mac, _ time.Duration) time.Duration {
	if began[m].IsZero() {
		began[m] = time.Now()
	}
	return time.Since(began[m])
}

func copyDiscard(r *http.Request) (int64, error) {
	b := make([]byte, 64<<10)
	var n int64
	for {
		k, err := r.Body.Read(b)
		n += int64(k)
		if err != nil {
			return n, nil
		}
	}
}

// A new folder while there is no network.
func TestCriticFolderOffline(t *testing.T) {
	open, n := cloudFor(t, "drive")
	m := open(nil)
	save(t, m.e, "seed.txt", []byte("s"))
	n.down.Store(true)
	t0 := time.Now()
	code, _, b := m.c.raw("PUT", "/fp/content?parent=root&name=file.txt", strings.NewReader("offline file"), nil)
	t.Logf("new file offline: %d in %v", code, time.Since(t0).Round(time.Millisecond))
	t0 = time.Now()
	code, _, b = m.c.raw("POST", "/fp/item", strings.NewReader(`{"dir":true,"name":"New Folder","parent":"root"}`), nil)
	t.Logf("new folder offline: %d in %v: %s", code, time.Since(t0).Round(time.Millisecond), b)
	r, _ := m.tree(t).Lookup(context.Background(), "seed.txt")
	t0 = time.Now()
	code, _, b = m.c.raw("POST", "/fp/item", strings.NewReader(`{"id":"`+r.ID+`","name":"renamed.txt"}`), nil)
	t.Logf("rename offline: %d in %v: %s", code, time.Since(t0).Round(time.Millisecond), b)
	n.down.Store(false)
}

// The cost of a long queue.
func TestCriticScale(t *testing.T) {
	for _, n := range []int{1000, 10000, 50000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			dir := os.Getenv("TMPDIR") + fmt.Sprintf("/scale%d", n)
			_ = os.MkdirAll(dir, 0o700)
			cfg := Config{APIToken: "0123456789abcdef0123", SupportDir: filepath.Join(dir, "support"), CacheDir: filepath.Join(dir, "cache"), LocalDir: filepath.Join(dir, "cloud")}
			e := New(cfg)
			if _, err := e.OpenSession(context.Background(), "{}"); err != nil {
				t.Fatal(err)
			}
			keys, err := e.CreateVault(context.Background(), "a good long password")
			if err != nil {
				t.Fatal(err)
			}
			// Fill the queue on disk, without the store.
			qd := e.queueDir(keys.VaultID)
			t0 := time.Now()
			for i := range n {
				id := fmt.Sprintf("%024x", i)
				_ = os.MkdirAll(filepath.Join(qd, id, "file"), 0o700)
				_ = os.WriteFile(filepath.Join(qd, id, "file", "a.txt"), []byte("x"), 0o600)
				en := queue.Entry{ID: id, Path: fmt.Sprintf("Big/d%03d/f%05d.txt", i%200, i), Name: "a.txt", Size: 1, SHA256: "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881", ModTime: time.Now(), Added: time.Now().Add(time.Duration(i))}
				b, _ := json.Marshal(en)
				_ = os.WriteFile(filepath.Join(qd, id, "entry.json"), b, 0o600)
			}
			t.Logf("made in %v", time.Since(t0).Round(time.Millisecond))
			e.SetPaused(true)
			var m0, m1 runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m0)
			t0 = time.Now()
			if err := e.Connect(context.Background(), ConnectOptions{MasterKey: keys.MasterKey, CacheMaxSize: fmt.Sprintf("%dM", 700+n/1000)}); err != nil {
				t.Fatal(err)
			}
			t.Logf("connect %v", time.Since(t0).Round(time.Millisecond))
			tree, _ := e.fpTreeOrErr()
			t0 = time.Now()
			for !tree.FullSynced() && time.Since(t0) < 5*time.Minute {
				time.Sleep(20 * time.Millisecond)
			}
			t.Logf("first full listing %v", time.Since(t0).Round(time.Millisecond))
			runtime.GC()
			runtime.ReadMemStats(&m1)
			t.Logf("heap grew %d MiB", (int64(m1.HeapAlloc)-int64(m0.HeapAlloc))>>20)
			bench := func(what string, k int, fn func()) {
				t0 := time.Now()
				for range k {
					fn()
				}
				t.Logf("%-34s %v", what, (time.Since(t0) / time.Duration(k)).Round(time.Microsecond))
			}
			bench("Status()", 10, func() { e.Status() })
			bench("uploader.step() paused", 10, func() { e.up.step(groupQuiet) })
			bench("queue.In(one folder)", 10, func() { e.up.q.In("Big/d001") })
			bench("Files tab List(one folder)", 5, func() { _, _ = e.List("Big/d001") })
			bench("SyncAll (200 folders)", 2, func() { _ = tree.SyncAll(context.Background()) })
			if r, err := tree.Lookup(context.Background(), "Big/d001"); err == nil {
				i := 0
				bench("save a small file", 30, func() {
					i++
					if _, err := tree.CreateFile(context.Background(), r.ID, fmt.Sprintf("new%d", i), strings.NewReader("abc"), 3, time.Now()); err != nil {
						t.Fatal(err)
					}
				})
				bench("  of it, Commit's scan (waiting)", 10, func() { e.up.q.Waiting() })
			} else {
				t.Log(err)
			}
			e.Hurry()
			t0 = time.Now()
			_ = e.Eject()
			t.Logf("quit %v", time.Since(t0).Round(time.Millisecond))
		})
	}
}

// R2: what a big file costs, and another Mac's edit of the same size.
func TestCriticR2Big(t *testing.T) {
	quick(t)
	open, n := cloudFor(t, "r2")
	a := open(nil)
	n.reset()
	v1 := random(40 << 20)
	save(t, a.e, "disk.img", v1)
	a.idle(t, 60*time.Second)
	up, dn, _, k := n.reset()
	t.Logf("40 MiB new file: %d MiB up, %d MiB down again; %s", up>>20, dn>>20, sorted(k))
	_ = a.e.man.Flush(context.Background())
	b := open(&a.keys)
	time.Sleep(time.Second)
	_ = b.tree(t).SyncAll(context.Background())
	a.c.do("POST", "/uploads/pause", nil, nil)
	va := append([]byte("AAAA"), v1[4:]...)
	vb := append([]byte("BBBB"), v1[4:]...)
	save(t, a.e, "disk.img", va)
	save(t, b.e, "disk.img", vb)
	b.idle(t, 60*time.Second)
	_ = b.e.man.Flush(context.Background()) // B's list is out: no excuse
	time.Sleep(4 * time.Second)
	a.c.do("POST", "/uploads/resume", nil, nil)
	a.idle(t, 60*time.Second)
	l, _ := a.e.List("")
	found := false
	for _, f := range l {
		if got, err := load(b.e, f.Path); err == nil && len(got) > 4 && string(got[:4]) == "BBBB" {
			found = true
		}
		t.Logf("in the drive: %s", f.Name)
	}
	for _, f := range l {
		if f.Name != "disk.img" {
			found = true
		}
	}
	if !found {
		t.Error("B's edit was overwritten, no conflicted copy")
	}
}

// An idle drive on a store that reports no changes, and saving while it lists.
func TestCriticR2Polling(t *testing.T) {
	old := fpPoll
	fpPoll = 5 * time.Second // 30 s in the app
	defer func() { fpPoll = old }()
	srv := fakes3.New("bkt")
	defer srv.Close()
	n := &wire{}
	n.put(srv.Server)
	m := r2Mac(t, srv, nil)
	tr := m.tree(t)
	root, _ := tr.S.Get(fp.RootID)
	for i := range 200 {
		if _, err := tr.MakeDir(context.Background(), root.ID, fmt.Sprintf("folder%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(6 * time.Second)
	n.latency.Store(int64(100 * time.Millisecond))
	n.reset()
	time.Sleep(20 * time.Second)
	_, _, reqs, k := n.reset()
	t.Logf("idle, 200 folders, 4 polls: %d requests %s", reqs, sorted(k))
	// Now files upload while Finder saves.
	worst, total := time.Duration(0), 0
	end := time.Now().Add(30 * time.Second)
	for time.Now().Before(end) {
		t0 := time.Now()
		if _, err := tr.CreateFile(context.Background(), root.ID, fmt.Sprintf("n%d", total), strings.NewReader("abc"), 3, time.Now()); err != nil {
			t.Fatal(err)
		}
		worst = max(worst, time.Since(t0))
		total++
	}
	_, _, reqs, k = n.reset()
	t.Logf("saving for 30 s: %d saves, slowest %v; %d requests %s", total, worst.Round(time.Millisecond), reqs, sorted(k))
}
