// Package fakedrive: critic's in-memory Google Drive v3 behind a MITM proxy.
package fakedrive

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const folder = "application/vnd.google-apps.folder"

type File struct {
	ID, Name, Parent, Mime string
	Data                   []byte
	Size                   int64
	MD5                    string
	Mod                    string
	Trashed                bool
	Props                  map[string]string
	marked, out            time.Time
	Space                  string
	Revs                   [][]byte
	seq                    int
}

type session struct {
	id, fileID, name, parent, mod string
	size                          int64
	data                          []byte
	n                             int64
	h                             hash.Hash
	done                          *File
}

type Server struct {
	TLS   *httptest.Server
	Proxy *httptest.Server
	Mu    sync.Mutex
	Files map[string]*File
	next  int
	sess  map[string]*session
	Calls map[string]int
	// BytesUp counts upload bytes received.
	BytesUp  int64
	AppBytes int64
	Latency  time.Duration
	// Hook runs before a request is served, without the lock. True = handled.
	Hook func(kind string, w http.ResponseWriter, r *http.Request) bool
	// After runs once the request took effect, before the reply. True = handled (reply lost).
	After func(kind string, w http.ResponseWriter, r *http.Request) bool
	// Discard keeps only the first 1 MiB of uploads (for big ones).
	Discard bool
	// Lag is how long Google's lists take to know of a change: a mark, or
	// that something is out of the bin with the folder it is in.
	Lag          time.Duration
	Changes      []string
	active, Peak int
}

func New() *Server {
	s := &Server{Files: map[string]*File{}, sess: map[string]*session{}, Calls: map[string]int{}}
	s.Files["root"] = &File{ID: "root", Name: "My Drive", Mime: folder, Space: "drive"}
	s.Files["appDataFolder"] = &File{ID: "appDataFolder", Name: "Application Data", Mime: folder, Space: "appDataFolder"}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "x"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour * 24), DNSNames: []string{"www.googleapis.com", "oauth2.googleapis.com"}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	s.TLS = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.TLS.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	s.TLS.StartTLS()
	s.Proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(400)
			return
		}
		up, err := net.Dial("tcp", s.TLS.Listener.Addr().String())
		if err != nil {
			w.WriteHeader(502)
			return
		}
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, c); up.Close() }()
		_, _ = io.Copy(c, up)
		c.Close()
	}))
	return s
}

func (s *Server) Close() { s.TLS.CloseClientConnections(); s.Proxy.Close(); s.TLS.Close() }

func Token() string {
	return `{"access_token":"at","token_type":"Bearer","refresh_token":"rt","expiry":"2099-01-01T00:00:00Z"}`
}

func (s *Server) ResetCalls() map[string]int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	old := s.Calls
	s.Calls = map[string]int{}
	return old
}

func (s *Server) Snapshot() map[string]int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	o := map[string]int{}
	for k, v := range s.Calls {
		o[k] = v
	}
	return o
}

func Total(m map[string]int) (n int) {
	for _, v := range m {
		n += v
	}
	return
}

func (f *File) js() map[string]any {
	m := map[string]any{"id": f.ID, "name": f.Name, "mimeType": f.Mime, "modifiedTime": f.Mod, "createdTime": f.Mod, "trashed": f.Trashed, "parents": []string{f.Parent}, "spaces": []string{f.Space}, "appProperties": f.Props}
	if f.Mime != folder {
		m["size"], m["md5Checksum"], m["headRevisionId"] = strconv.FormatInt(f.Size, 10), f.MD5, fmt.Sprintf("r%d", len(f.Revs))
	}
	return m
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func Fail(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg, "errors": []map[string]any{{"reason": reason, "message": msg, "domain": "usageLimits"}}}})
}

func (s *Server) kind(r *http.Request) string {
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/session/"):
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			return "session.query"
		}
		return "session.piece"
	case strings.HasPrefix(p, "/upload/"):
		k := "create"
		if r.Method == "PATCH" {
			k = "update"
		}
		if r.URL.Query().Get("uploadType") == "resumable" {
			return "upload." + k + ".start"
		}
		return "upload." + k
	case strings.HasSuffix(p, "/files") && r.Method == "GET":
		if r.URL.Query().Get("spaces") == "appDataFolder" || strings.Contains(r.URL.Query().Get("q"), "appDataFolder") {
			return "app.list"
		}
		if strings.Contains(r.URL.Query().Get("q"), "name='") {
			return "files.find"
		}
		return "files.list"
	case strings.HasSuffix(p, "/files"):
		return "files.create"
	case strings.Contains(p, "/files/"):
		if r.URL.Query().Get("alt") == "media" {
			return "files.download"
		}
		return "files." + strings.ToLower(r.Method)
	case strings.Contains(p, "/changes"):
		return "changes"
	}
	return "other"
}

var (
	reParent = regexp.MustCompile(`'([^']+)' in parents`)
	reName   = regexp.MustCompile(`name='((?:[^'\\]|\\.)*)'`)
	reProp   = regexp.MustCompile(`appProperties has \{ key='([^']*)' and value='([^']*)' \}`)
	reTrash  = regexp.MustCompile(`trashed\s*=\s*(true|false)`)
)

func (s *Server) newID() string { s.next++; return fmt.Sprintf("id%06d", s.next) }

func (s *Server) space(parent string) string {
	if p := s.Files[parent]; p != nil {
		return p.Space
	}
	return "drive"
}

func (s *Server) put(id, name, parent, mod string, data []byte, size int64, sum string) *File {
	f := s.Files[id]
	if f == nil {
		f = &File{ID: s.newID(), Name: name, Parent: parent, Mime: "application/octet-stream", Space: s.space(parent)}
		s.Files[f.ID] = f
	} else {
		f.Revs = append(f.Revs, f.Data)
	}
	if sum == "" {
		x := md5.Sum(data)
		sum = hex.EncodeToString(x[:])
	}
	f.Data, f.Size, f.MD5, f.seq = data, size, sum, s.next
	if mod != "" {
		f.Mod = mod
	} else {
		f.Mod = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return f
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	k := s.kind(r)
	s.Mu.Lock()
	s.Calls[k]++
	s.active++
	s.Peak = max(s.Peak, s.active)
	lat, hook, after := s.Latency, s.Hook, s.After
	s.Mu.Unlock()
	defer func() { s.Mu.Lock(); s.active--; s.Mu.Unlock() }()
	if lat > 0 {
		time.Sleep(lat)
	}
	if hook != nil && hook(k, w, r) {
		return
	}
	var body []byte
	if strings.HasPrefix(k, "session.") {
		s.session(k, w, r, after)
		return
	}
	body, _ = io.ReadAll(r.Body)
	rec := httptest.NewRecorder()
	s.Mu.Lock()
	s.api(k, rec, r, body)
	s.Mu.Unlock()
	if after != nil && after(k, w, r) {
		return
	}
	for h, v := range rec.Header() {
		w.Header()[h] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (s *Server) session(k string, w http.ResponseWriter, r *http.Request, after func(string, http.ResponseWriter, *http.Request) bool) {
	id := strings.TrimPrefix(r.URL.Path, "/session/")
	s.Mu.Lock()
	ss := s.sess[id]
	s.Mu.Unlock()
	if ss == nil {
		Fail(w, 404, "notFound", "no session")
		return
	}
	if k == "session.piece" {
		var a, b, t int64
		_, _ = fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &a, &b, &t)
		buf, _ := io.ReadAll(r.Body) // what came before a cut still counts
		s.Mu.Lock()
		s.BytesUp += int64(len(buf))
		if ss.done == nil && a == ss.n {
			keep := int64(len(buf))
			if a+keep < t {
				keep = keep / (256 << 10) * (256 << 10)
			}
			ss.h.Write(buf[:keep])
			if !s.Discard || ss.n < 1<<20 {
				ss.data = append(ss.data, buf[:keep]...)
			}
			ss.n += keep
			if ss.n == t {
				ss.done = s.put(ss.fileID, ss.name, ss.parent, ss.mod, ss.data, ss.n, hex.EncodeToString(ss.h.Sum(nil)))
			}
		}
		s.Mu.Unlock()
	}
	if after != nil && after(k, w, r) {
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if ss.done != nil {
		reply(w, ss.done.js())
		return
	}
	if ss.n > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", ss.n-1))
	}
	w.WriteHeader(308)
}

// Drop closes the connection without a reply.
func Drop(w http.ResponseWriter) { panic(http.ErrAbortHandler) }

func (s *Server) ExpireSessions() { s.Mu.Lock(); s.sess = map[string]*session{}; s.Mu.Unlock() }

func (s *Server) api(k string, w http.ResponseWriter, r *http.Request, body []byte) {
	q := r.URL.Query()
	id := ""
	if _, rest, ok := strings.Cut(r.URL.Path, "/files/"); ok {
		id, _, _ = strings.Cut(rest, "/")
	}
	var meta struct {
		Id, Name, ModifiedTime, MimeType string
		Parents                          []string
		Trashed                          *bool
		AppProperties                    map[string]*string
	}
	parent := func() string {
		if len(meta.Parents) > 0 {
			return meta.Parents[0]
		}
		return "root"
	}
	switch k {
	case "upload.create.start", "upload.update.start":
		_ = json.Unmarshal(body, &meta)
		sz, _ := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
		s.next++
		ss := &session{id: fmt.Sprintf("s%d", s.next), fileID: id, name: meta.Name, parent: parent(), mod: meta.ModifiedTime, size: sz, h: md5.New()}
		s.sess[ss.id] = ss
		w.Header().Set("Location", "https://www.googleapis.com/session/"+ss.id)
		w.WriteHeader(200)
	case "upload.create", "upload.update":
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(strings.NewReader(string(body)), params["boundary"])
		p1, err := mr.NextPart()
		if err != nil {
			Fail(w, 400, "bad", err.Error())
			return
		}
		_ = json.NewDecoder(p1).Decode(&meta)
		p2, err := mr.NextPart()
		if err != nil {
			Fail(w, 400, "bad", err.Error())
			return
		}
		data, err := io.ReadAll(p2)
		if err != nil {
			Fail(w, 400, "bad", err.Error())
			return
		}
		s.BytesUp += int64(len(data))
		if fo := s.Files[id]; s.space(parent()) == "appDataFolder" || fo != nil && fo.Space == "appDataFolder" {
			s.Calls["app."+k]++
			s.Calls[k]--
			s.AppBytes += int64(len(data))
		}
		reply(w, s.put(id, meta.Name, parent(), meta.ModifiedTime, data, int64(len(data)), "").js())
	case "files.create":
		_ = json.Unmarshal(body, &meta)
		f := &File{ID: s.newID(), Name: meta.Name, Parent: parent(), Mime: meta.MimeType, Space: s.space(parent()), Mod: time.Now().UTC().Format("2006-01-02T15:04:05.000Z")}
		s.Files[f.ID] = f
		reply(w, f.js())
	case "app.list", "files.list", "files.find":
		qs := q.Get("q")
		par := map[string]bool{}
		for _, m := range reParent.FindAllStringSubmatch(qs, -1) {
			par[m[1]] = true
		}
		names := map[string]bool{}
		for _, m := range reName.FindAllStringSubmatch(qs, -1) {
			names[m[1]] = true
		}
		tr := reTrash.FindStringSubmatch(qs)
		var out []*File
		for _, f := range s.Files {
			if f.ID == "root" || f.ID == "appDataFolder" || len(par) > 0 && !par[f.Parent] || len(names) > 0 && !names[f.Name] {
				continue
			}
			if len(tr) > 0 && f.Trashed != (tr[1] == "true") {
				continue
			}
			if strings.Contains(qs, "mimeType!='"+folder) && f.Mime == folder || strings.Contains(qs, "(mimeType='"+folder) && f.Mime != folder {
				continue
			}
			if m := reProp.FindStringSubmatch(qs); m != nil && (f.Props[m[1]] != m[2] || time.Since(f.marked) < s.Lag) {
				continue
			}
			if len(tr) > 0 && tr[1] == "false" && s.late(f.Parent) {
				continue
			}
			if q.Get("spaces") == "drive" && f.Space != "drive" {
				continue
			}
			out = append(out, f)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		off, _ := strconv.Atoi(q.Get("pageToken"))
		size, _ := strconv.Atoi(q.Get("pageSize"))
		if size <= 0 {
			size = 100
		}
		size = min(size, 1000)
		res := map[string]any{}
		if off+size < len(out) {
			res["nextPageToken"] = strconv.Itoa(off + size)
		}
		out = out[min(off, len(out)):min(off+size, len(out))]
		l := []any{}
		for _, f := range out {
			l = append(l, f.js())
		}
		res["files"] = l
		reply(w, res)
	case "files.get", "files.download":
		f := s.Files[id]
		if f == nil {
			Fail(w, 404, "notFound", "File not found")
			return
		}
		if k == "files.get" {
			reply(w, f.js())
			return
		}
		data := f.Data
		if h := r.Header.Get("Range"); strings.HasPrefix(h, "bytes=") {
			a, b, _ := strings.Cut(h[6:], "-")
			st, _ := strconv.Atoi(a)
			en := len(data) - 1
			if b != "" {
				en, _ = strconv.Atoi(b)
				en = min(en, len(data)-1)
			}
			if st >= len(data) {
				w.WriteHeader(416)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", st, en, len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(en-st+1))
			w.WriteHeader(206)
			_, _ = w.Write(data[st : en+1])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	case "files.patch":
		f := s.Files[id]
		if f == nil {
			Fail(w, 404, "notFound", "File not found")
			return
		}
		_ = json.Unmarshal(body, &meta)
		if meta.Name != "" {
			f.Name = meta.Name
		}
		if meta.Trashed != nil && *meta.Trashed && s.levels(f.ID) > MaxTrashLevels {
			Fail(w, 403, "appNotAuthorizedToChild", "The user may not have granted the app write access to all of the children of file "+f.ID+".")
			return
		}
		if len(meta.AppProperties) > 0 {
			f.marked = time.Now()
		}
		if meta.Trashed != nil && f.Trashed && !*meta.Trashed {
			f.out = time.Now()
		}
		for k, v := range meta.AppProperties {
			if f.Props == nil {
				f.Props = map[string]string{}
			}
			if v == nil {
				delete(f.Props, k)
			} else {
				f.Props[k] = *v
			}
		}
		if meta.Trashed != nil {
			f.Trashed = *meta.Trashed
		}
		if meta.ModifiedTime != "" {
			f.Mod = meta.ModifiedTime
		}
		if p := q.Get("addParents"); p != "" {
			f.Parent = p
		}
		reply(w, f.js())
	case "files.delete":
		delete(s.Files, id)
		w.WriteHeader(204)
	case "changes":
		if strings.HasSuffix(r.URL.Path, "startPageToken") {
			reply(w, map[string]any{"startPageToken": "1"})
			return
		}
		reply(w, map[string]any{"changes": []any{}, "newStartPageToken": "1"})
	default:
		if strings.HasSuffix(r.URL.Path, "/about") {
			reply(w, map[string]any{"user": map[string]any{"permissionId": "u1", "emailAddress": "a@example.invalid", "displayName": "T"}, "storageQuota": map[string]any{"limit": "1099511627776", "usage": "1000"}})
			return
		}
		reply(w, map[string]any{})
	}
}

// MaxTrashLevels is how many levels of folders a folder may have in it to go
// to the bin. Google doesn't document it; 4 worked and 5 didn't on
// 2026-12-26. Folders in the bin count too.
const MaxTrashLevels = 4

// late says whether a folder, or one it is in, just left the bin.
func (s *Server) late(id string) bool {
	for f := s.Files[id]; f != nil && s.Lag > 0; f = s.Files[f.Parent] {
		if time.Since(f.out) < s.Lag {
			return true
		}
	}
	return false
}

func (s *Server) levels(id string) int {
	n := 0
	for _, f := range s.Files {
		if f.Parent == id && f.Mime == folder {
			n = max(n, s.levels(f.ID)+1)
		}
	}
	return n
}

// DataFiles returns live files outside the hidden folder that aren't folders or the marker.
func (s *Server) DataFiles() []*File {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var out []*File
	for _, f := range s.Files {
		if f.Mime != folder && f.Space == "drive" && !f.Trashed && f.Name != "sealdrive.json" {
			c := *f
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

var _ = url.Parse
