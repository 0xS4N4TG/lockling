package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/cloud"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakeb2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedropbox"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakes3"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/r2"
	"github.com/rclone/rclone/fs"
)

// wire is a bad network in front of a fake provider.
type wire struct {
	down     atomic.Bool
	up, dn   atomic.Int64 // body bytes that passed
	perMB    atomic.Int64 // ns to wait per MiB sent
	latency  atomic.Int64
	reqs     atomic.Int64
	mu       sync.Mutex
	kinds    map[string]int
	next     http.Handler
	requests func(r *http.Request) string
}

func (n *wire) put(srv *httptest.Server) {
	n.next = srv.Config.Handler
	n.kinds = map[string]int{}
	srv.Config.Handler = n
}

type wireBody struct {
	io.ReadCloser
	n *wire
}

func (b wireBody) Read(p []byte) (int, error) {
	if b.n.down.Load() {
		return 0, io.ErrUnexpectedEOF
	}
	if len(p) > 256<<10 {
		p = p[:256<<10]
	}
	k, err := b.ReadCloser.Read(p)
	b.n.up.Add(int64(k))
	if d := b.n.perMB.Load(); d > 0 {
		time.Sleep(time.Duration(d * int64(k) >> 20))
	}
	return k, err
}

type countW struct {
	http.ResponseWriter
	n *wire
}

func (c countW) Write(p []byte) (int, error) {
	c.n.dn.Add(int64(len(p)))
	return c.ResponseWriter.Write(p)
}

func (n *wire) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if n.down.Load() {
		panic(http.ErrAbortHandler)
	}
	n.reqs.Add(1)
	k := r.Method + " " + strings.Split(r.URL.Path, "/")[1]
	if r.URL.Query().Get("list-type") != "" {
		k = "LIST"
	}
	n.mu.Lock()
	n.kinds[k]++
	n.mu.Unlock()
	if d := n.latency.Load(); d > 0 {
		time.Sleep(time.Duration(d))
	}
	raw, err := io.ReadAll(wireBody{r.Body, n})
	if err != nil || n.down.Load() {
		panic(http.ErrAbortHandler) // cut off: the provider never had it whole
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	// Answer from a buffer: the fakes hold their lock while they write.
	rec := httptest.NewRecorder()
	n.next.ServeHTTP(rec, r)
	for h, v := range rec.Header() {
		w.Header()[h] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = countW{w, n}.Write(rec.Body.Bytes())
	if n.down.Load() {
		panic(http.ErrAbortHandler)
	}
}

func (n *wire) reset() (up, dn, reqs int64, kinds map[string]int) {
	n.mu.Lock()
	kinds, n.kinds = n.kinds, map[string]int{}
	n.mu.Unlock()
	return n.up.Swap(0), n.dn.Swap(0), n.reqs.Swap(0), kinds
}

func baseCfg(dir string) Config {
	return Config{APIToken: "0123456789abcdef0123", SupportDir: filepath.Join(dir, "support"), CacheDir: filepath.Join(dir, "cache"),
		HandoffDir: filepath.Join(dir, "handoff"), TopFolder: "Sealdrive"}
}

// cloudFor returns how to open Macs on one fake provider, and its network.
func cloudFor(t *testing.T, which string) (open func(keys *Keys) *mac, n *wire) {
	t.Helper()
	n = &wire{}
	switch which {
	case "drive":
		srv := useDrive(t)
		n.put(srv.TLS)
		return func(k *Keys) *mac { return driveMac(t, t.TempDir(), k) }, n
	case "r2":
		srv := fakes3.New("bkt")
		t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
		n.put(srv.Server)
		return func(k *Keys) *mac { return r2Mac(t, srv, k) }, n
	case "b2":
		srv := fakeb2.New(b2KeyID, b2KeyVal, "lockling-test")
		t.Cleanup(srv.Close)
		srv.Restricted = true
		n.put(srv.Server)
		return func(k *Keys) *mac {
			cfg := baseCfg(t.TempDir())
			cfg.b2Endpoint = srv.URL
			return openMac(t, cfg, k, func(c client) {
				if code, _, b := c.raw("POST", "/auth/backblaze/connect", jsonBody(map[string]string{"keyId": b2KeyID, "applicationKey": b2KeyVal, "bucket": "lockling-test"}), nil); code != 200 {
					t.Fatalf("b2: %d %s", code, b)
				}
			})
		}, n
	case "dropbox":
		srv := fakedropbox.New(t, "appkey123456", "refresh-secret-1")
		ci := fs.GetConfig(context.Background())
		op, oc := ci.HTTPProxy, ci.CaCert
		ci.HTTPProxy, ci.CaCert = srv.Proxy.URL, srv.CACertFiles()
		t.Cleanup(func() { ci.HTTPProxy, ci.CaCert = op, oc })
		n.put(srv.TLS)
		return func(k *Keys) *mac {
			cfg := baseCfg(t.TempDir())
			cfg.DropboxAppKey, cfg.dropboxAPIBase = "appkey123456", srv.HTTP.URL
			return openMac(t, cfg, k, func(c client) {
				if code, _, b := c.raw("POST", "/session", jsonBody(map[string]string{"provider": "dropbox", "token": srv.Token()}), nil); code != 200 {
					t.Fatalf("dropbox: %d %s", code, b)
				}
			})
		}, n
	}
	return nil, nil
}

func r2Mac(t *testing.T, srv *fakes3.Server, k *Keys) *mac {
	cfg := baseCfg(t.TempDir())
	cfg.ClientID = "x"
	return openMacWith(t, cfg, k, func(e *Engine) {
		b := e.newBackend("")
		b.R2, b.R2Account, b.R2Bucket = r2.NewStaticBucket("bkt", srv.URL, "ak", "sk"), "acc", "bkt"
		acct := &cloud.Account{UserID: "r2:acc:bkt", Name: "x", Bucket: "bkt"}
		e.backend, e.ops, e.account = b, accountOps{account: acct}, acct
	})
}

func openMacWith(t *testing.T, cfg Config, keys *Keys, set func(*Engine)) *mac {
	var m *mac
	e := New(cfg)
	set(e)
	srv := httptest.NewServer(e.Handler(func() {}))
	t.Cleanup(srv.Close)
	m = &mac{e: e, c: client{t, srv.URL, cfg.APIToken}, cfg: cfg}
	if keys == nil {
		if code, _, b := m.c.raw("POST", "/vault/create", jsonBody(map[string]string{"password": "a good long password"}), nil); code != 200 {
			t.Fatalf("vault: %d %s", code, b)
		} else if err := jsonInto(b, &m.keys); err != nil {
			t.Fatal(err)
		}
	} else {
		m.keys = *keys
	}
	macN++
	m.size = fs.SizeSuffix(int64(macN) << 20).String()
	m.connect(t)
	t.Cleanup(func() { e.Hurry(); _ = e.Eject() })
	return m
}

var providers = []string{"drive", "r2", "b2", "dropbox"}

func which(t *testing.T) []string {
	if v := os.Getenv("P"); v != "" {
		return strings.Split(v, ",")
	}
	return providers
}

// Everything that goes up must come back, whole and in pieces, here and on a
// second Mac, cold and warm.
func TestCriticRoundTrip(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, n := cloudFor(t, p)
			a := open(nil)
			sizes := []int{0, 1, 15, 16, 17, 65535, 65536, 65537, 1 << 20, 8<<20 - 1, 8 << 20, 8<<20 + 1, 16 << 20, 33<<20 + 7}
			want := map[string][]byte{}
			for _, s := range sizes {
				nm := fmt.Sprintf("Round/f%d.bin", s)
				want[nm] = random(s)
				save(t, a.e, nm, want[nm])
			}
			a.idle(t, 120*time.Second)
			up, dn, reqs, _ := n.reset()
			t.Logf("sent %d MiB, read back %d MiB, %d requests", up>>20, dn>>20, reqs)
			_ = a.e.man.Flush(context.Background())
			b := open(&a.keys)
			check := func(who string, m *mac) {
				for nm, body := range want {
					// ranges first: a cold sparse cache
					for _, rg := range [][2]int{{len(body) - 100, len(body) - 1}, {len(body) / 2, len(body)/2 + 70000}, {0, 10}} {
						if rg[0] < 0 || rg[0] >= len(body) {
							continue
						}
						end := min(rg[1], len(body)-1)
						r, err := m.tree(t).Lookup(context.Background(), nm)
						if err != nil {
							t.Fatal(err)
						}
						code, _, got := m.c.raw("GET", "/fp/content?id="+r.ID, nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", rg[0], end)})
						if code != 206 || !bytes.Equal(got, body[rg[0]:end+1]) {
							t.Errorf("%s %s range %v: code %d, %d bytes, same=%v", who, nm, rg, code, len(got), false)
						}
					}
					got, err := load(m.e, nm)
					if err != nil || !bytes.Equal(got, body) {
						t.Errorf("%s %s: %d bytes, err %v", who, nm, len(got), err)
					}
				}
			}
			check("this Mac cold", a)
			check("this Mac warm", a)
			check("second Mac cold", b)
			// A changes everything; B must see the new content, not its warm cache.
			for nm, body := range want {
				if len(body) == 0 {
					continue
				}
				nb := append([]byte(nil), body...)
				nb[len(nb)-1] ^= 1 // same size, last byte
				want[nm] = nb
				save(t, a.e, nm, nb)
			}
			a.idle(t, 120*time.Second)
			_ = a.e.man.Flush(context.Background())
			if root, err := b.tree(t).V.Root(); err == nil {
				root.ForgetAll()
			}
			_ = b.tree(t).SyncAll(context.Background())
			check("second Mac after an edit elsewhere", b)
			check("this Mac after its edit", a)
		})
	}
}

// How long an outage may last before a big upload starts from zero.
func TestCriticOutage(t *testing.T) {
	size := 400 << 20
	for _, p := range which(t) {
		for _, d := range strings.Split(os.Getenv("OUT"), ",") {
			dur, err := time.ParseDuration(d)
			if err != nil {
				t.Skip("OUT")
			}
			t.Run(p+"-"+d, func(t *testing.T) {
				open, n := cloudFor(t, p)
				m := open(nil)
				body := random(size)
				n.perMB.Store(int64(12 * time.Millisecond))
				n.reset()
				save(t, m.e, "big.bin", body)
				for n.up.Load() < int64(size)*8/10 {
					time.Sleep(5 * time.Millisecond)
				}
				before := n.up.Load()
				n.down.Store(true)
				t0 := time.Now()
				time.Sleep(dur)
				n.down.Store(false)
				for len(m.e.up.q.Waiting()) > 0 {
					time.Sleep(50 * time.Millisecond)
					if time.Since(t0) > dur+8*time.Minute {
						t.Fatal("never finished")
					}
				}
				up, _, _, _ := n.reset()
				verdict := "CONTINUED"
				if up-before > int64(size)*9/10 {
					verdict = "FROM ZERO"
				}
				t.Logf("%s outage %v after %d MiB: sent %d MiB in all for an %d MiB file, done %v after the outage began: %s", p, dur, before>>20, up>>20, size>>20, time.Since(t0).Round(time.Second), verdict)
			})
		}
	}
}

func sorted(m map[string]int) string {
	var l []string
	for k, v := range m {
		l = append(l, fmt.Sprintf("%s:%d", k, v))
	}
	sort.Strings(l)
	return strings.Join(l, " ")
}
