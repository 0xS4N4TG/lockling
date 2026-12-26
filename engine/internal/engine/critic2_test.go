package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedrive"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
)

func (m *mac) tree(t *testing.T) *fp.Tree {
	t.Helper()
	tr, err := m.e.fpTreeOrErr()
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func (m *mac) rename(t *testing.T, p, name string) {
	t.Helper()
	r, err := m.tree(t).Lookup(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.tree(t).Update(context.Background(), r.ID, fp.ItemChange{Name: &name}); err != nil {
		t.Fatalf("rename: %v", err)
	}
}

// Quit while Google has the file but its answer isn't here yet; the next run
// recognises it; then the folder is renamed.
func TestCriticLostReplyThenRename(t *testing.T) {
	quick(t)
	srv := useDrive(t)
	m := driveMac(t, t.TempDir(), nil)
	save(t, m.e, "seed.txt", []byte("seed"))
	m.idle(t, 20*time.Second)
	_ = m.e.man.Flush(context.Background())
	var once sync.Once
	arrived := make(chan struct{})
	srv.Mu.Lock()
	srv.After = func(k string, w http.ResponseWriter, r *http.Request) bool {
		hang := false
		if k == "upload.create" && len(srv.DataFiles()) == 2 {
			once.Do(func() { hang = true })
		}
		if hang {
			close(arrived)
			time.Sleep(1500 * time.Millisecond)
			fakedrive.Drop(w)
		}
		return false
	}
	srv.Mu.Unlock()
	body := []byte("the only copy of my thesis")
	save(t, m.e, "Work/thesis.txt", body)
	<-arrived
	left, err := m.e.eject(10 * time.Millisecond)
	t.Logf("quit: %d left, %v; files in cloud %d", left, err, len(srv.DataFiles()))
	m.connect(t)
	m.idle(t, 20*time.Second)
	got, err := load(m.e, "Work/thesis.txt")
	t.Logf("after restart, queue empty: read %q %v", got, err)
	m.rename(t, "Work", "Work 2026")
	got, err = load(m.e, "Work 2026/thesis.txt")
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("AFTER RENAME: read %q, err=%v; still in queue: %d; problems: %+v", got, err, m.e.up.q.Count(), m.e.Status().Integrity.Problems)
	}
	_, _ = m.e.eject(time.Second)
	m.connect(t)
	time.Sleep(time.Second)
	got, err = load(m.e, "Work 2026/thesis.txt")
	t.Logf("after another restart: read %q, err=%v", got, err)
}

// Another Mac's newer version, whose signed list hasn't arrived yet, against a
// waiting edit here.
func TestCriticOtherMacsVersion(t *testing.T) {
	quick(t)
	srv := useDrive(t)
	a := driveMac(t, t.TempDir(), nil)
	save(t, a.e, "Shared/report.txt", []byte("version 1"))
	a.idle(t, 20*time.Second)
	_ = a.e.man.Flush(context.Background())
	b := driveMac(t, t.TempDir(), &a.keys)
	time.Sleep(time.Second)

	// A edits while paused/offline; B edits and uploads, and goes to sleep
	// before its signed list went out (its write waits a second or more).
	a.c.do("POST", "/uploads/pause", nil, nil)
	save(t, a.e, "Shared/report.txt", []byte("A's edit, longer"))
	save(t, b.e, "Shared/report.txt", []byte("B's edit, ONE WEEK OF WORK"))
	for len(b.e.up.q.Waiting()) > 0 {
		time.Sleep(5 * time.Millisecond)
	}
	b.e.man.Close(0) // asleep: nothing of the list goes out
	before := srv.DataFiles()
	a.c.do("POST", "/uploads/resume", nil, nil)
	a.idle(t, 30*time.Second)
	names := []string{}
	l, _ := a.e.List("Shared")
	for _, f := range l {
		b, _ := load(a.e, f.Path)
		names = append(names, f.Name+"="+string(b))
	}
	t.Logf("cloud files before %d after %d; A sees %q", len(before), len(srv.DataFiles()), names)
	if !strings.Contains(strings.Join(names, "|"), "ONE WEEK") {
		t.Errorf("B's version is gone from the drive: overwritten without a conflicted copy")
	}
}

func random(n int) []byte { b := make([]byte, n); _, _ = rand.Read(b); return b }

func hsum(b []byte) [32]byte { return sha256.Sum256(b) }
