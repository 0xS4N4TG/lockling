package engine

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/object"
)

// Two files whose names differ only in capitals can be in the cloud (another
// system made them, or an older version). The Mac's disk takes the names for
// one, so a cache by name mixes their content up.
func TestNamesThatDifferInCaseKeepTheirContent(t *testing.T) {
	quick(t)
	e, c, _ := newTestEngine(t)
	var keys Keys
	c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys)
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	st, _ := e.stackOrErr()
	want := map[string][]byte{"odd/entry.json": bytes.Repeat([]byte("a"), 3000), "odd/Entry.JSON": bytes.Repeat([]byte("B"), 3000)}
	for p, b := range want {
		info := object.NewStaticObjectInfo(p, time.Unix(1700000000, 0), int64(len(b)), true, nil, st.Crypt)
		if _, err := st.Crypt.Put(context.Background(), bytes.NewReader(b), info); err != nil {
			t.Fatal(err)
		}
	}
	st.VFS.FlushDirCache()
	tree, _ := e.fpTreeOrErr()
	if err := tree.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 2 { // cold, then with whatever was cached
		for p, b := range want {
			got, err := load(e, p)
			if err != nil || !bytes.Equal(got, b) {
				t.Errorf("%s: %d bytes of %q..., %v; want %d", p, len(got), got[:min(3, len(got))], err, len(b))
			}
		}
	}
	// One more from this Mac gets a name of its own.
	save(t, e, "odd/ENTRY.json", []byte("third"))
	for p, b := range want {
		if got, err := load(e, p); err != nil || !bytes.Equal(got, b) {
			t.Errorf("after a third one, %s: %d bytes, %v", p, len(got), err)
		}
	}
}
