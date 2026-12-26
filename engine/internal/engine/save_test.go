package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
)

// save puts a file in the drive the way Finder does: folder by folder, then
// the content, through the item store and the upload queue.
func save(t *testing.T, e *Engine, p string, body []byte) {
	t.Helper()
	tree, err := e.fpTreeOrErr()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	parent := fp.RootID
	at := ""
	parts := strings.Split(p, "/")
	for _, d := range parts[:len(parts)-1] {
		at = path.Join(at, d)
		r, err := tree.Lookup(ctx, at)
		if errors.Is(err, fp.ErrNoSuchItem) {
			r, err = tree.MakeDir(ctx, parent, d)
		}
		if err != nil {
			t.Fatalf("folder %s: %v", at, err)
		}
		parent = r.ID
	}
	if r, err := tree.Lookup(ctx, p); err == nil {
		if _, _, err := tree.WriteContent(ctx, r.ID, "", bytes.NewReader(body), int64(len(body)), time.Now()); err != nil {
			t.Fatalf("save %s: %v", p, err)
		}
		return
	}
	if _, err := tree.CreateFile(ctx, parent, parts[len(parts)-1], bytes.NewReader(body), int64(len(body)), time.Now()); err != nil {
		t.Fatalf("save %s: %v", p, err)
	}
}

// load reads a file as Finder would.
func load(e *Engine, p string) ([]byte, error) {
	st, err := e.stackOrErr()
	if err != nil {
		return nil, err
	}
	f, _, err := e.drive(st).Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
