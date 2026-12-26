package engine

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedrive"
)

// The signed list can't be written (its folder fails), files keep leaving the
// Mac, and the Mac is lost. What does a new Mac see?
func TestCriticListBehind(t *testing.T) {
	quick(t)
	srv := useDrive(t)
	a := driveMac(t, t.TempDir(), nil)
	save(t, a.e, "Old/x.txt", []byte("old"))
	a.idle(t, 20*time.Second)
	_ = a.e.man.Flush(context.Background())
	srv.Mu.Lock()
	srv.Hook = func(k string, w http.ResponseWriter, r *http.Request) bool {
		if k == "app.list" {
			fakedrive.Fail(w, 400, "badRequest", "hidden folder trouble")
			return true
		}
		return false
	}
	srv.Mu.Unlock()
	save(t, a.e, "Photos/a.jpg", []byte("only copy"))
	// It uploads, but must not leave this Mac: no other Mac could open it.
	time.Sleep(4 * time.Second)
	q, ok := a.e.up.q.At("Photos/a.jpg")
	if !ok || q.Cloud == nil {
		t.Fatalf("in the queue: %v, uploaded: %v; want both while the list can't be written", ok, q.Cloud != nil)
	}
	if a.e.Status().LastError == "" {
		t.Error("nobody is told why it doesn't finish")
	}
	srv.Mu.Lock()
	srv.Hook = nil
	srv.Mu.Unlock()
	a.idle(t, 30*time.Second)
	a.e.man.Close(0) // the Mac dies here
	b := driveMac(t, t.TempDir(), &a.keys)
	time.Sleep(time.Second)
	got, err := load(b.e, "Photos/a.jpg")
	if err != nil {
		t.Errorf("new Mac: %q %v", got, err)
	}
}

// Another file of another size is in the way: how much is downloaded to find
// that out?
func TestCriticConflictCost(t *testing.T) {
	quick(t)
	open, n := cloudFor(t, "drive")
	a := open(nil)
	save(t, a.e, "movie.mov", random(1<<20))
	a.idle(t, 30*time.Second)
	_ = a.e.man.Flush(context.Background())
	b := open(&a.keys)
	time.Sleep(time.Second)
	a.c.do("POST", "/uploads/pause", nil, nil)
	save(t, a.e, "movie.mov", random(2<<20))
	save(t, b.e, "movie.mov", random(60<<20))
	b.idle(t, 60*time.Second)
	_ = b.e.man.Flush(context.Background())
	time.Sleep(4 * time.Second)
	n.reset()
	a.c.do("POST", "/uploads/resume", nil, nil)
	a.idle(t, 60*time.Second)
	up, dn, _, _ := n.reset()
	l, _ := a.e.List("")
	t.Logf("sizes 2 MiB against 60 MiB: %d MiB downloaded, %d MiB sent, %d files now", dn>>20, up>>20, len(l))
}

// The app's Files tab looks at a folder after another Mac changed it; then
// Finder saves an edit of the version it still shows.
func TestCriticStaleBase(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "drive")
	a := open(nil)
	save(t, a.e, "Team/plan.txt", []byte("version 1"))
	a.idle(t, 20*time.Second)
	_ = a.e.man.Flush(context.Background())
	b := open(&a.keys)
	time.Sleep(time.Second)
	_ = a.tree(t).SyncAll(context.Background())
	r, err := a.tree(t).Lookup(context.Background(), "Team/plan.txt") // what Finder has open
	if err != nil {
		t.Fatal(err)
	}
	save(t, b.e, "Team/plan.txt", []byte("B: a week of work"))
	b.idle(t, 20*time.Second)
	_ = b.e.man.Flush(context.Background())
	// The VFS forgets a listing after a minute; the Files tab reads a new one.
	if root, err := a.tree(t).V.Root(); err == nil {
		root.ForgetAll()
	}
	_, _ = a.e.List("Team")
	code, _, body := a.c.raw("PUT", "/fp/content?id="+r.ID+"&base="+r.ContentVersion, strings.NewReader("A: small edit of version 1"), nil)
	t.Logf("save of an edit of version 1: %d conflict=%v", code, strings.Contains(string(body), "conflict"))
	a.idle(t, 20*time.Second)
	var all []string
	l, _ := a.e.List("Team")
	for _, f := range l {
		x, _ := load(a.e, f.Path)
		all = append(all, f.Name+"="+string(x))
	}
	if !strings.Contains(strings.Join(all, "|"), "a week of work") {
		t.Errorf("B's version is gone: %q", all)
	}
}

// Sizes that are whole multiples of the read-ahead buffer.
func TestCriticMultiples(t *testing.T) {
	quick(t)
	open, n := cloudFor(t, "drive")
	m := open(nil)
	n.reset()
	total := 0
	for i := range 60 {
		sz := (8 + i%5) << 20
		total += sz
		save(t, m.e, fmt.Sprintf("m/%d.bin", i), bytes.Repeat([]byte{byte(i)}, sz))
		for len(m.e.up.q.Waiting()) > 4 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	m.idle(t, 120*time.Second)
	up, _, _, _ := n.reset()
	files, _ := m.e.up.q.Deleted()
	lost, _ := m.tree(t).Unsent()
	t.Logf("%d MiB of files, %d MiB sent; files declared damaged: %d, unsent: %d", total>>20, up>>20, files, len(lost))
}

// Names that are fine on a Mac.
func TestCriticNames(t *testing.T) {
	open, _ := cloudFor(t, "drive")
	m := open(nil)
	for _, n := range []string{strings.Repeat("a", 143), strings.Repeat("a", 144), strings.Repeat("a", 255), strings.Repeat("नमस्ते", 8)} {
		enc := m.e.stack.Cipher.EncryptFileName(n)
		t.Logf("name of %d characters, %d bytes: %d bytes encrypted", len([]rune(n)), len(n), len(enc))
	}
	deep := strings.TrimSuffix(strings.Repeat(strings.Repeat("Folder name of fifty characters, quite ordinary xx", 1)+"/", 10), "/")
	t.Logf("ten folders of 50 characters: %d bytes, %d encrypted", len(deep), len(m.e.stack.Cipher.EncryptFileName(deep)))
	_ = os.Stdout
}

// No fault at all: the app's own waits. The folder is released 15 s after the
// last file; the signed list goes out at most once a minute. The Mac dies between.
func TestCriticMacLost(t *testing.T) {
	srv := useDrive(t)
	_ = srv
	a := driveMac(t, t.TempDir(), nil)
	save(t, a.e, "Old/x.txt", []byte("old"))
	time.Sleep(4 * time.Second) // the first write of the list
	save(t, a.e, "Photos/a.jpg", []byte("only copy"))
	a.idle(t, 40*time.Second)
	t.Logf("released from this Mac; %d changes of the signed list not in the cloud", a.e.man.Pending())
	a.e.man.Close(0)
	b := driveMac(t, t.TempDir(), &a.keys)
	time.Sleep(time.Second)
	got, err := load(b.e, "Photos/a.jpg")
	if err != nil {
		t.Errorf("new Mac: %q %v", got, err)
	}
}
