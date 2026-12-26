package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// putCached writes a cached file the way rclone lays it out.
func putCached(t *testing.T, dir, name, body string, waiting bool) {
	t.Helper()
	for _, f := range [][2]string{
		{filepath.Join(dir, cacheData, cryptName, name), body},
		{filepath.Join(dir, cacheMeta, cryptName, name), fmt.Sprintf(`{"Size":%d,"Dirty":%v}`, len(body), waiting)},
	} {
		if err := os.MkdirAll(filepath.Dir(f[0]), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f[0], []byte(f[1]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func wantWaiting(t *testing.T, dir string, want int) {
	t.Helper()
	if n, err := WaitingInCache(dir); err != nil || n != want {
		t.Errorf("%s: %d files waiting, %v, want %d", filepath.Base(dir), n, err, want)
	}
}

// What a version before the upload queue left waiting moves into it, also
// when an earlier try was cut short or two versions of a file were waiting.
func TestAdopt(t *testing.T) {
	dir := t.TempDir()
	q, err := queue.Open(filepath.Join(dir, "queue"))
	if err != nil {
		t.Fatal(err)
	}
	from := filepath.Join(dir, "old")
	if err := Adopt(from, q); err != nil {
		t.Fatalf("with no old cache: %v", err)
	}
	putCached(t, from, "Trip/a.jpg", "a", true)
	putCached(t, from, "seen.jpg", "seen", false)
	if err := Adopt(from, q); err != nil {
		t.Fatal(err)
	}
	wantWaiting(t, from, 0)
	putCached(t, from, "Trip/a.jpg", "a", true) // the same again
	putCached(t, from, "Trip/b.jpg", "b", true) // new
	if err := Adopt(from, q); err != nil {
		t.Fatal(err)
	}
	putCached(t, from, "Trip/a.jpg", "another a", true)
	if err := Adopt(from, q); err != nil {
		t.Fatal(err)
	}
	if q, err = queue.Open(filepath.Join(dir, "queue")); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range q.Waiting() {
		b, err := os.ReadFile(q.File(e))
		if err != nil {
			t.Fatal(err)
		}
		got[string(b)] = true
	}
	if len(got) != 3 || !got["a"] || !got["b"] || !got["another a"] {
		t.Fatalf("in the queue: %v", got)
	}
}
