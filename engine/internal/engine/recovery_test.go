package engine

import (
	"net/http"
	"strings"
	"testing"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedrive"
)

// A new recovery key must never cost the old one before it is in use, and
// whoever is told that it is must be able to rely on it.
func TestNewRecoveryKeyLeavesTheOldOneUntilUsed(t *testing.T) {
	quick(t)
	srv := useDrive(t)
	a := driveMac(t, t.TempDir(), nil)
	opens := func(key string) bool {
		t.Helper()
		// From the cloud, as another Mac would.
		b := New(a.cfg)
		if _, err := b.OpenSession(t.Context(), fakedrive.Token()); err != nil {
			t.Fatal(err)
		}
		k, err := b.Recover(t.Context(), key, "")
		return err == nil && k.MasterKey == a.keys.MasterKey
	}
	fresh := func() string {
		var out struct{ RecoveryKey string }
		if code := a.c.do("POST", "/vault/recovery-key/new", map[string]string{}, &out); code != 200 || out.RecoveryKey == "" {
			t.Fatalf("new key: %d", code)
		}
		return out.RecoveryKey
	}
	use := func(key string) (int, string) {
		code, _, b := a.c.raw("POST", "/vault/recovery-key", jsonBody(map[string]string{"masterKey": a.keys.MasterKey, "recoveryKey": key}), nil)
		return code, string(b)
	}
	old, next := a.keys.RecoveryKey, fresh()
	if !opens(old) || opens(next) {
		t.Fatal("making a key changed which one works")
	}
	// The cloud refuses: the old one stays.
	srv.Hook = func(kind string, w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(kind, "upload.") || strings.HasPrefix(kind, "app.upload") {
			fakedrive.Fail(w, 403, "forbidden", "no")
			return true
		}
		return false
	}
	if code, b := use(next); code == 200 {
		t.Errorf("said it is in use though nothing was saved: %s", b)
	}
	srv.Hook = nil
	if !opens(old) || opens(next) {
		t.Fatal("after a failed save the old key must still work")
	}
	// Saved, but the older copies can't be removed: it is in use.
	srv.Hook = func(kind string, w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/revisions") {
			fakedrive.Fail(w, 403, "forbidden", "no")
			return true
		}
		return false
	}
	if code, b := use(next); code != 200 {
		t.Errorf("in use, but reported as failed: %d %s", code, b)
	}
	srv.Hook = nil
	if !opens(next) || opens(old) {
		t.Fatal("the new key doesn't work after it was put to use")
	}
	if code, b := use(fresh()); code != 200 {
		t.Errorf("once more: %d %s", code, b)
	}
	if code, _ := use("not a key"); code == 200 {
		t.Error("accepted something that is no key")
	}
}
