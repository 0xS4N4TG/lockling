package engine

import (
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedrive"
	"github.com/rclone/rclone/fs"
)

func useDrive(t testing.TB) *fakedrive.Server {
	srv := fakedrive.New()
	ci := fs.GetConfig(context.Background())
	op, oi := ci.HTTPProxy, ci.InsecureSkipVerify
	ci.HTTPProxy, ci.InsecureSkipVerify = srv.Proxy.URL, true
	dt := http.DefaultTransport.(*http.Transport)
	old := dt.Clone()
	pu, _ := url.Parse(srv.Proxy.URL)
	dt.Proxy, dt.TLSClientConfig = func(r *http.Request) (*url.URL, error) {
		if r.URL.Hostname() == "127.0.0.1" {
			return nil, nil
		}
		return pu, nil
	}, &tls.Config{InsecureSkipVerify: true}
	t.Cleanup(func() {
		ci.HTTPProxy, ci.InsecureSkipVerify = op, oi
		dt.Proxy, dt.TLSClientConfig = old.Proxy, old.TLSClientConfig
		srv.Close()
	})
	return srv
}

type mac struct {
	e    *Engine
	c    client
	cfg  Config
	keys Keys
	size string
}

var macN = 100

// driveMac opens an engine on the fake Drive. keys nil makes the vault.
func driveMac(t *testing.T, dir string, keys *Keys) *mac {
	t.Helper()
	cfg := Config{APIToken: "0123456789abcdef0123", SupportDir: filepath.Join(dir, "support"), CacheDir: filepath.Join(dir, "cache"),
		HandoffDir: filepath.Join(dir, "handoff"), TopFolder: "Sealdrive", ClientID: "cid", ClientSecret: "sec"}
	return openMac(t, cfg, keys, func(c client) {
		if code, _, b := c.raw("POST", "/session", jsonBody(map[string]string{"token": fakedrive.Token(), "provider": "google"}), nil); code != 200 {
			t.Fatalf("session: %d %s", code, b)
		}
	})
}

func openMac(t *testing.T, cfg Config, keys *Keys, sign func(client)) *mac {
	t.Helper()
	e := New(cfg)
	srv := httptest.NewServer(e.Handler(func() {}))
	t.Cleanup(srv.Close)
	m := &mac{e: e, c: client{t, srv.URL, cfg.APIToken}, cfg: cfg}
	sign(m.c)
	if keys == nil {
		if code := m.c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &m.keys); code != 200 {
			t.Fatalf("vault: %d", code)
		}
	} else {
		m.keys = *keys
	}
	macN++
	m.size = fs.SizeSuffix(int64(macN) << 20).String() // each its own VFS
	m.connect(t)
	t.Cleanup(func() { e.Hurry(); _ = e.Eject() })
	return m
}

func (m *mac) connect(t *testing.T) {
	t.Helper()
	code, _, b := m.c.raw("POST", "/drive/connect", jsonBody(map[string]string{"masterKey": m.keys.MasterKey, "cacheMaxSize": m.size}), nil)
	if code != 200 {
		t.Fatalf("connect: %d %s", code, b)
	}
}

func (m *mac) idle(t *testing.T, d time.Duration) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if m.e.up.q.Count() == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("queue not empty after %v: %+v problem=%q", d, m.e.up.q.List(), m.e.up.problem())
}

func quick(t testing.TB) {
	a, b, c, d := groupQuiet, retryFirst, groupAgain, uploadTick
	groupQuiet, retryFirst = 300*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { groupQuiet, retryFirst, groupAgain, uploadTick = a, b, c, d })
}

func jsonBody(v any) *strings.Reader { return strings.NewReader(mustJSON(v)) }

// ---- Drive: API calls per file ----

func TestCriticDriveCalls(t *testing.T) {
	quick(t)
	srv := useDrive(t)
	m := driveMac(t, t.TempDir(), nil)
	save(t, m.e, "seed/x.txt", []byte("x"))
	m.idle(t, 30*time.Second)
	time.Sleep(3 * time.Second)

	n := 30
	report := func(what string, start time.Time) {
		m.idle(t, 120*time.Second)
		el := time.Since(start)
		time.Sleep(4 * time.Second)
		c := srv.ResetCalls()
		data := 0
		for k, v := range c {
			if !strings.HasPrefix(k, "app.") {
				data += v
			}
		}
		t.Logf("%s: %d files in %v; total calls %d (%.1f/file) %v", what, n, el.Round(time.Millisecond), fakedrive.Total(c), float64(fakedrive.Total(c))/float64(n), c)
	}
	srv.ResetCalls()
	st := time.Now()
	for i := range n {
		save(t, m.e, fmt.Sprintf("seed/new%03d.txt", i), []byte(fmt.Sprint("new", i)))
	}
	t.Logf("saves took %v", time.Since(st))
	report("new", st)
	st = time.Now()
	for i := range n {
		save(t, m.e, fmt.Sprintf("seed/new%03d.txt", i), []byte(fmt.Sprint("edited", i)))
	}
	report("edited", st)
}

// Many small new files on a Drive with a realistic delay.
func TestCriticDriveMany(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("N"))
	if n == 0 {
		t.Skip()
	}
	ms, _ := strconv.Atoi(os.Getenv("LAT"))
	srv := useDrive(t)
	m := driveMac(t, t.TempDir(), nil)
	pre, _ := strconv.Atoi(os.Getenv("PRE"))
	if pre > 0 { // a drive that already has files: fill the signed list
		h := append([]byte("RCLONE\x00\x00"), make([]byte, 24)...)
		for i := range pre {
			_, _ = crand.Read(h[8:])
			nm := m.e.stack.Cipher.EncryptFileName(fmt.Sprintf("old/file number %d.jpg", i))
			m.e.man.Commit(nm, append([]byte(nil), h...), 100)
		}
		_ = m.e.man.Flush(context.Background())
	}
	m.c.do("POST", "/uploads/pause", nil, nil)
	st := time.Now()
	for i := range n {
		save(t, m.e, fmt.Sprintf("Photos/d%02d/new%05d.txt", i%20, i), []byte(fmt.Sprint("new", i)))
	}
	t.Logf("saved %d in %v = %.0f/s", n, time.Since(st), float64(n)/time.Since(st).Seconds())
	srv.Mu.Lock()
	srv.Latency = time.Duration(ms) * time.Millisecond
	srv.BytesUp, srv.AppBytes, srv.Peak = 0, 0, 0
	srv.Mu.Unlock()
	srv.ResetCalls()
	st = time.Now()
	m.c.do("POST", "/uploads/resume", nil, nil)
	for len(m.e.up.q.Waiting()) > 0 {
		time.Sleep(100 * time.Millisecond)
	}
	el := time.Since(st)
	c := srv.ResetCalls()
	app, data := 0, 0
	for k, v := range c {
		if strings.HasPrefix(k, "app.") {
			app += v
		} else {
			data += v
		}
	}
	srv.Mu.Lock()
	t.Logf("%d uploaded in %v = %.1f files/s; data calls %d (%.1f/file), signed-list calls %d (%.1f/file), signed-list bytes %d of %d total, peak parallel %d; %v", n, el.Round(time.Millisecond), float64(n)/el.Seconds(), data, float64(data)/float64(n), app, float64(app)/float64(n), srv.AppBytes, srv.BytesUp, srv.Peak, c)
	shards := 0
	for _, f := range srv.Files {
		if strings.HasPrefix(f.Name, "manifest-") {
			shards++
		}
	}
	t.Logf("shard files left in the hidden folder: %d", shards)
	srv.Latency = 0
	srv.Mu.Unlock()
}

func jsonInto(b []byte, v any) error { return json.Unmarshal(b, v) }
