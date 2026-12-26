// Package fakedropbox is a small in-memory Dropbox server for tests. It
// speaks the part of the Dropbox HTTP API that rclone's dropbox backend
// uses, with an "App folder" as its root.
//
// rclone's Dropbox backend always talks to api.dropboxapi.com over HTTPS, so
// the fake also runs a proxy and a certificate for those host names. A test
// calls Context to get a context whose rclone clients use them.
package fakedropbox

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

// Server is a fake Dropbox account.
type Server struct {
	// TLS is the fake Dropbox itself.
	TLS *httptest.Server
	// Proxy is where rclone's HTTPS requests go.
	Proxy *httptest.Server
	// HTTP serves the same API over plain HTTP, for clients that take a
	// base URL.
	HTTP *httptest.Server

	// AppKey is the app key the token endpoint expects.
	AppKey string
	// Refresh is the refresh token it accepts.
	Refresh string
	// Used and Allocated are the space numbers the account reports.
	Used, Allocated int64

	mu       sync.Mutex
	nodes    map[string]*node // by lower-case path; "" is the app folder
	sessions map[string]*session
	valid    map[string]bool // access tokens that work
	next     int
	// Refreshes counts token refreshes. Forms holds each token request's
	// form, so a test can check what was and wasn't sent.
	Refreshes int
	Forms     []url.Values
	// Calls counts API calls by route.
	Calls map[string]int

	certFile string
}

type node struct {
	display string
	isDir   bool
	data    []byte
	id      string
	rev     string
	mod     time.Time
}

type session struct {
	data []byte
}

// New starts the fake. A token source with the refresh token works; the
// access token Dropbox "issued" first is not valid, so the first call must
// refresh.
func New(t testing.TB, appKey, refresh string) *Server {
	t.Helper()
	s := &Server{
		AppKey: appKey, Refresh: refresh, Used: 1 << 20, Allocated: 2 << 30,
		nodes: map[string]*node{}, sessions: map[string]*session{}, valid: map[string]bool{},
		Calls: map[string]int{},
	}
	cert, pemBytes := certificate(t)
	s.TLS = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.TLS.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	s.TLS.StartTLS()
	s.Proxy = httptest.NewServer(http.HandlerFunc(s.connect))
	s.HTTP = httptest.NewServer(http.HandlerFunc(s.serve))
	f, err := os.CreateTemp(t.TempDir(), "fakedropbox-*.pem")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(pemBytes); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	s.certFile = f.Name()
	t.Cleanup(s.Close)
	return s
}

// Close stops the fake.
func (s *Server) Close() {
	s.Proxy.Close()
	s.HTTP.Close()
	s.TLS.Close()
}

// Context returns ctx set so rclone's HTTP clients reach this server for
// every Dropbox host.
func (s *Server) Context(ctx context.Context) context.Context {
	ctx, ci := fs.AddConfig(ctx)
	ci.HTTPProxy = s.Proxy.URL
	ci.CaCert = []string{s.certFile}
	return ctx
}

// CACertFiles is the certificate file rclone must trust for the fake.
func (s *Server) CACertFiles() []string { return []string{s.certFile} }

func certificate(t testing.TB) (tls.Certificate, []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake dropbox"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
		DNSNames: []string{"api.dropboxapi.com", "content.dropboxapi.com", "notify.dropboxapi.com", "www.dropbox.com"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair, certPEM
}

// connect tunnels every CONNECT request to the fake, whatever host it names.
func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "proxy only", http.StatusMethodNotAllowed)
		return
	}
	up, err := net.Dial("tcp", s.TLS.Listener.Addr().String())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	_, _ = rw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
	_ = rw.Flush()
	go pipe(up, rw.Reader, conn)
	go func() { _, _ = io.Copy(conn, up); _ = conn.Close(); _ = up.Close() }()
}

func pipe(dst net.Conn, src *bufio.Reader, c net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
	_ = c.Close()
}

// ---- test helpers ----------------------------------------------------------

// Token returns a token JSON for the sign-in the test starts with: an
// access token that is already expired and the refresh token.
func (s *Server) Token() string {
	b, _ := json.Marshal(map[string]any{
		"access_token": "expired-access", "token_type": "bearer",
		"refresh_token": s.Refresh, "expiry": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})
	return string(b)
}

// Files returns the display paths of every file, sorted.
func (s *Server) Files() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, n := range s.nodes {
		if !n.isDir {
			out = append(out, s.display(n))
		}
	}
	sort.Strings(out)
	return out
}

// Folders returns the display paths of every folder, sorted.
func (s *Server) Folders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, n := range s.nodes {
		if n.isDir {
			out = append(out, s.display(n))
		}
	}
	sort.Strings(out)
	return out
}

// Everything returns every stored file, for checks that nothing readable
// was stored.
func (s *Server) Everything() (paths []string, data [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		paths = append(paths, n.display)
		data = append(data, append([]byte(nil), n.data...))
	}
	return
}

func (s *Server) display(n *node) string { return n.display }

// ---- the API -----------------------------------------------------------------

func apiError(w http.ResponseWriter, status int, summary string, tagged map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error_summary": summary, "error": tagged})
}

func notFound(w http.ResponseWriter, outer string) {
	apiError(w, http.StatusConflict, outer+"/not_found/.", map[string]any{
		".tag": outer, outer: map[string]any{".tag": "not_found"},
	})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// byRef finds a node by path, or by file ID ("id:...") as rclone does when
// it downloads.
func (s *Server) byRef(ref string) (*node, bool) {
	if strings.HasPrefix(ref, "id:") {
		for _, n := range s.nodes {
			if n.id == ref {
				return n, true
			}
		}
		return nil, false
	}
	n, ok := s.nodes[lower(ref)]
	return n, ok
}

func lower(p string) string { return strings.ToLower(strings.TrimSuffix(path.Clean("/"+p), "/")) }

func (s *Server) meta(n *node) map[string]any {
	m := map[string]any{
		"name": path.Base(n.display), "path_lower": lower(n.display), "path_display": n.display, "id": n.id,
	}
	if n.isDir {
		m[".tag"] = "folder"
		return m
	}
	m[".tag"] = "file"
	m["client_modified"] = n.mod.UTC().Format("2006-01-02T15:04:05Z")
	m["server_modified"] = n.mod.UTC().Format("2006-01-02T15:04:05Z")
	m["content_hash"] = contentHash(n.data)
	m["rev"], m["size"], m["is_downloadable"] = n.rev, len(n.data), true
	return m
}

// mkdirs makes a folder and its parents.
func (s *Server) mkdirs(p string) {
	for p != "/" && p != "" && p != "." {
		l := lower(p)
		if _, ok := s.nodes[l]; !ok {
			s.next++
			s.nodes[l] = &node{display: path.Clean("/" + p), isDir: true, id: "id:" + strconv.Itoa(s.next), mod: time.Now()}
		}
		p = path.Dir(p)
	}
}

func (s *Server) put(p string, data []byte, mod time.Time) *node {
	s.mkdirs(path.Dir(p))
	s.next++
	n := &node{display: path.Clean("/" + p), data: data, id: "id:" + strconv.Itoa(s.next), rev: "rev" + strconv.Itoa(s.next), mod: mod}
	s.nodes[lower(p)] = n
	return n
}

// children returns the direct children of a folder.
func (s *Server) children(dir string) []*node {
	prefix := lower(dir) + "/"
	var out []*node
	for l, n := range s.nodes {
		if strings.HasPrefix(l, prefix) && !strings.Contains(l[len(prefix):], "/") {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].display < out[j].display })
	return out
}

func (s *Server) subtree(p string) []string {
	root := lower(p)
	var keys []string
	for l := range s.nodes {
		if l == root || strings.HasPrefix(l, root+"/") {
			keys = append(keys, l)
		}
	}
	sort.Strings(keys)
	return keys
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	route := strings.TrimPrefix(r.URL.Path, "/2/")
	if r.URL.Path == "/oauth2/token" {
		s.token(w, r)
		return
	}
	if !s.valid[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
		apiError(w, http.StatusUnauthorized, "expired_access_token/.", map[string]any{".tag": "expired_access_token"})
		return
	}
	s.Calls[route]++
	arg := map[string]any{}
	if h := r.Header.Get("Dropbox-API-Arg"); h != "" {
		_ = json.Unmarshal([]byte(h), &arg)
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	if strings.HasPrefix(route, "files/upload_session/") && route != "files/upload_session/finish_batch_v2" {
		// content upload routes: argument in the header, bytes in the body
	} else if route != "files/download" && len(body) > 0 {
		_ = json.Unmarshal(body, &arg)
	}
	str := func(k string) string { v, _ := arg[k].(string); return v }

	switch route {
	case "users/get_space_usage":
		reply(w, map[string]any{"used": s.Used, "allocation": map[string]any{".tag": "individual", "allocated": s.Allocated}})
	case "users/get_current_account":
		reply(w, map[string]any{"account_id": "dbid:AAFake", "email": "person@example.invalid", "name": map[string]any{"display_name": "Test Person"}})
	case "files/get_metadata":
		if str("path") == "" {
			reply(w, map[string]any{".tag": "folder", "name": "", "path_lower": "", "id": "id:root"})
			return
		}
		n, ok := s.nodes[lower(str("path"))]
		if !ok {
			notFound(w, "path")
			return
		}
		reply(w, s.meta(n))
	case "files/list_folder":
		p := str("path")
		if p != "" {
			n, ok := s.nodes[lower(p)]
			if !ok {
				notFound(w, "path")
				return
			}
			if !n.isDir {
				apiError(w, http.StatusConflict, "path/not_folder/.", map[string]any{".tag": "path", "path": map[string]any{".tag": "not_folder"}})
				return
			}
		}
		entries := []map[string]any{}
		for _, n := range s.children(p) {
			entries = append(entries, s.meta(n))
		}
		reply(w, map[string]any{"entries": entries, "cursor": "cursor-1", "has_more": false})
	case "files/list_folder/get_latest_cursor":
		reply(w, map[string]any{"cursor": "cursor-1"})
	case "files/list_folder/longpoll":
		s.mu.Unlock()
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
		s.mu.Lock()
		reply(w, map[string]any{"changes": false, "backoff": 1})
	case "files/create_folder_v2":
		p := str("path")
		if n, ok := s.nodes[lower(p)]; ok {
			tag := "folder"
			if !n.isDir {
				tag = "file"
			}
			apiError(w, http.StatusConflict, "path/conflict/"+tag+"/.", map[string]any{
				".tag": "path", "path": map[string]any{".tag": "conflict", "conflict": map[string]any{".tag": tag}},
			})
			return
		}
		s.mkdirs(p)
		reply(w, map[string]any{"metadata": s.meta(s.nodes[lower(p)])})
	case "files/delete_v2":
		keys := s.subtree(str("path"))
		if len(keys) == 0 {
			notFound(w, "path_lookup")
			return
		}
		m := s.meta(s.nodes[lower(str("path"))])
		for _, k := range keys {
			delete(s.nodes, k)
		}
		reply(w, map[string]any{"metadata": m})
	case "files/move_v2", "files/copy_v2":
		from, to := str("from_path"), str("to_path")
		keys := s.subtree(from)
		if len(keys) == 0 {
			notFound(w, "from_lookup")
			return
		}
		if _, ok := s.nodes[lower(to)]; ok {
			apiError(w, http.StatusConflict, "to/conflict/file/.", map[string]any{
				".tag": "to", "to": map[string]any{".tag": "conflict", "conflict": map[string]any{".tag": "file"}},
			})
			return
		}
		s.mkdirs(path.Dir(to))
		srcDisplay := s.nodes[lower(from)].display
		moved := map[string]*node{}
		for _, k := range keys {
			n := *s.nodes[k]
			rest := strings.TrimPrefix(n.display, srcDisplay)
			n.display = path.Clean("/" + to + rest)
			if route == "files/copy_v2" {
				s.next++
				n.id = "id:" + strconv.Itoa(s.next)
			}
			moved[lower(n.display)] = &n
			if route == "files/move_v2" {
				delete(s.nodes, k)
			}
		}
		for k, n := range moved {
			s.nodes[k] = n
		}
		reply(w, map[string]any{"metadata": s.meta(s.nodes[lower(to)])})
	case "files/upload_session/start":
		s.next++
		id := "session" + strconv.Itoa(s.next)
		s.sessions[id] = &session{}
		reply(w, map[string]any{"session_id": id})
	case "files/upload_session/append_v2":
		cur, _ := arg["cursor"].(map[string]any)
		sess := s.sessions[fmt.Sprint(cur["session_id"])]
		if sess == nil {
			apiError(w, http.StatusConflict, "not_found/.", map[string]any{".tag": "not_found"})
			return
		}
		if off, _ := cur["offset"].(float64); int(off) != len(sess.data) {
			apiError(w, http.StatusConflict, "incorrect_offset/.", map[string]any{
				".tag": "incorrect_offset", "incorrect_offset": map[string]any{"correct_offset": len(sess.data)},
			})
			return
		}
		sess.data = append(sess.data, body...)
	case "files/upload_session/finish":
		cur, _ := arg["cursor"].(map[string]any)
		commit, _ := arg["commit"].(map[string]any)
		n, err := s.commit(cur, commit, body)
		if err != "" {
			apiError(w, http.StatusConflict, err, map[string]any{".tag": "lookup_failed"})
			return
		}
		reply(w, s.meta(n))
	case "files/upload_session/finish_batch_v2":
		var in struct {
			Entries []struct {
				Cursor map[string]any `json:"cursor"`
				Commit map[string]any `json:"commit"`
			} `json:"entries"`
		}
		_ = json.Unmarshal(body, &in)
		out := []map[string]any{}
		for _, e := range in.Entries {
			n, err := s.commit(e.Cursor, e.Commit, nil)
			if err != "" {
				out = append(out, map[string]any{".tag": "failure", "failure": map[string]any{".tag": "lookup_failed"}})
				continue
			}
			m := s.meta(n)
			m[".tag"] = "success"
			out = append(out, m)
		}
		reply(w, map[string]any{"entries": out})
	case "files/download":
		n, ok := s.byRef(str("path"))
		if !ok || n.isDir {
			notFound(w, "path")
			return
		}
		mj, _ := json.Marshal(s.meta(n))
		w.Header().Set("Dropbox-API-Result", string(mj))
		data, status := n.data, http.StatusOK
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			lo, hi, _ := strings.Cut(strings.TrimPrefix(rng, "bytes="), "-")
			start, _ := strconv.Atoi(lo)
			end := len(data) - 1
			if hi != "" {
				end, _ = strconv.Atoi(hi)
			}
			end = min(end, len(data)-1)
			if start > end {
				start, end = 0, -1
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(n.data)))
			data, status = data[start:end+1], http.StatusPartialContent
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(status)
		_, _ = w.Write(data)
	default:
		apiError(w, http.StatusBadRequest, "fakedropbox doesn't know "+route, map[string]any{".tag": "other"})
	}
}

// commit finishes an upload session into a file.
func (s *Server) commit(cursor, commit map[string]any, tail []byte) (*node, string) {
	sess := s.sessions[fmt.Sprint(cursor["session_id"])]
	if sess == nil {
		return nil, "lookup_failed/not_found/."
	}
	data := append(sess.data, tail...)
	delete(s.sessions, fmt.Sprint(cursor["session_id"]))
	p, _ := commit["path"].(string)
	mod := time.Now()
	if cm, ok := commit["client_modified"].(string); ok {
		if t, err := time.Parse(time.RFC3339, cm); err == nil {
			mod = t
		}
	}
	return s.put(p, data, mod), ""
}

// token is the OAuth token endpoint: refresh grants for a public app.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.Forms = append(s.Forms, r.PostForm)
	if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != s.Refresh {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	// A public app sends its app key and no secret.
	user, pass, basic := r.BasicAuth()
	id := r.PostForm.Get("client_id")
	if basic {
		id = user
	}
	if id != s.AppKey || r.PostForm.Get("client_secret") != "" || pass != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
		return
	}
	s.Refreshes++
	tok := "access-" + strconv.Itoa(s.Refreshes)
	s.valid[tok] = true
	reply(w, map[string]any{"access_token": tok, "token_type": "bearer", "expires_in": 14400})
}

func contentHash(b []byte) string {
	var all []byte
	for len(b) > 0 {
		k := min(len(b), 4<<20)
		x := sha256.Sum256(b[:k])
		all = append(all, x[:]...)
		b = b[k:]
	}
	x := sha256.Sum256(all)
	return hex.EncodeToString(x[:])
}
