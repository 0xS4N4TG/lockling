// Package fakeb2 is a small in-memory Backblaze B2 server for tests. It
// speaks the part of the native B2 API that rclone's b2 backend uses, and
// keeps every version of a file like the real service does.
package fakeb2

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server is a fake B2 account with one bucket.
type Server struct {
	*httptest.Server

	KeyID, Key       string
	Bucket, BucketID string
	// Restricted limits the key to the bucket (the key lists no others).
	Restricted bool
	// Capabilities the key has; New gives it all of them.
	Capabilities []string
	// NamePrefix limits the key to file names with this prefix.
	NamePrefix string

	large map[string]*file
	parts map[string]map[int][]byte
	mu    sync.Mutex
	files []*file // every version, in upload order
	next  int
	// Calls counts API calls by route name.
	Calls map[string]int
	// Auths is the number of b2_authorize_account calls.
	Auths int
}

type file struct {
	large    bool
	id, name string
	data     []byte
	ts       int64
	action   string
	ctype    string
	info     map[string]string
}

// New starts a server. Call Close when done.
func New(keyID, key, bucket string) *Server {
	s := &Server{
		KeyID: keyID, Key: key, Bucket: bucket, BucketID: "bucket-id-1",
		Capabilities: []string{"listBuckets", "listFiles", "readFiles", "writeFiles", "deleteFiles"},
		Calls:        map[string]int{},
		large:        map[string]*file{}, parts: map[string]map[int][]byte{},
		next: 1,
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Names returns the names of the files that are visible now.
func (s *Server) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, f := range s.current() {
		out = append(out, f.name)
	}
	sort.Strings(out)
	return out
}

// Versions returns how many versions the server holds of every file name
// (hidden markers included).
func (s *Server) Versions() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for _, f := range s.files {
		out[f.name]++
	}
	return out
}

// Everything returns every stored name and byte, for checks that nothing
// readable was stored.
func (s *Server) Everything() (names []string, data [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		names = append(names, f.name)
		data = append(data, append([]byte(nil), f.data...))
	}
	return
}

// Content returns the newest content of a file, or false.
func (s *Server) Content(name string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.current() {
		if f.name == name {
			return append([]byte(nil), f.data...), true
		}
	}
	return nil, false
}

// current returns the newest version of each name that is not hidden.
// The caller holds mu.
func (s *Server) current() []*file {
	latest := map[string]*file{}
	for _, f := range s.files {
		if p, ok := latest[f.name]; !ok || f.ts >= p.ts {
			latest[f.name] = f
		}
	}
	var out []*file
	for _, f := range latest {
		if f.action == "upload" {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (s *Server) hasCap(c string) bool {
	for _, x := range s.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code, "message": msg})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) fileJSON(f *file) map[string]any {
	sha := sum(f.data)
	if f.large {
		sha = "none"
	}
	return map[string]any{
		"fileId": f.id, "fileName": f.name, "action": f.action, "accountId": "acct-1",
		"bucketId": s.BucketID, "contentLength": len(f.data), "size": len(f.data),
		"uploadTimestamp": f.ts, "contentSha1": sha, "contentType": f.ctype, "fileInfo": f.info,
	}
}

func sum(b []byte) string {
	h := sha1.Sum(b)
	return hex.EncodeToString(h[:])
}

func (s *Server) newVersion(name string, data []byte, action, ctype string, info map[string]string) *file {
	f := &file{id: fmt.Sprintf("id%06d", s.next), name: name, data: data, ts: time.Now().UnixMilli() + int64(s.next), action: action, ctype: ctype, info: info}
	s.next++
	s.files = append(s.files, f)
	return f
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	route := r.URL.Path
	switch {
	case route == "/b2api/v4/b2_authorize_account":
		s.Calls["authorize"]++
		s.Auths++
		user, pass, ok := r.BasicAuth()
		if !ok || user != s.KeyID || pass != s.Key {
			fail(w, 401, "unauthorized", "bad credentials")
			return
		}
		allowed := map[string]any{"capabilities": s.Capabilities, "buckets": nil, "namePrefix": nil}
		if s.Restricted {
			allowed["buckets"] = []map[string]string{{"id": s.BucketID, "name": s.Bucket}}
		}
		if s.NamePrefix != "" {
			allowed["namePrefix"] = s.NamePrefix
		}
		reply(w, map[string]any{
			"accountId": "acct-1", "authorizationToken": "token-1",
			"apiInfo": map[string]any{"storageApi": map[string]any{
				"apiUrl": s.URL, "downloadUrl": s.URL, "allowed": allowed,
				"absoluteMinimumPartSize": 5000000, "recommendedPartSize": 100000000,
			}},
		})
		return
	}
	if r.Header.Get("Authorization") != "token-1" && !strings.HasPrefix(route, "/upload/") {
		fail(w, 401, "bad_auth_token", "bad token")
		return
	}
	switch {
	case strings.HasPrefix(route, "/uploadpart/"):
		id := strings.TrimPrefix(route, "/uploadpart/")
		n, _ := strconv.Atoi(r.Header.Get("X-Bz-Part-Number"))
		s.mu.Unlock()
		body, err := io.ReadAll(r.Body)
		s.mu.Lock()
		if err != nil || len(body) < 40 && r.Header.Get("X-Bz-Content-Sha1") == "hex_digits_at_end" {
			fail(w, 400, "bad_request", "short")
			return
		}
		if r.Header.Get("X-Bz-Content-Sha1") == "hex_digits_at_end" {
			body = body[:len(body)-40]
		}
		s.parts[id][n] = body
		reply(w, map[string]any{"fileId": id, "partNumber": n, "contentLength": len(body), "contentSha1": sum(body)})
	case route == "/b2api/v1/b2_start_large_file":
		var raw struct {
			FileName, ContentType string
			FileInfo              map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&raw)
		f := &file{id: fmt.Sprintf("id%06d", s.next), name: raw.FileName, action: "upload", ctype: raw.ContentType, info: raw.FileInfo}
		s.next++
		s.large[f.id], s.parts[f.id] = f, map[int][]byte{}
		reply(w, s.fileJSON(f))
	case route == "/b2api/v1/b2_get_upload_part_url":
		var raw map[string]string
		_ = json.NewDecoder(r.Body).Decode(&raw)
		reply(w, map[string]any{"fileId": raw["fileId"], "uploadUrl": s.URL + "/uploadpart/" + raw["fileId"], "authorizationToken": "token-1"})
	case route == "/b2api/v1/b2_cancel_large_file":
		var raw map[string]string
		_ = json.NewDecoder(r.Body).Decode(&raw)
		delete(s.large, raw["fileId"])
		delete(s.parts, raw["fileId"])
		reply(w, map[string]any{"fileId": raw["fileId"]})
	case route == "/b2api/v1/b2_finish_large_file":
		var raw struct{ FileID string }
		_ = json.NewDecoder(r.Body).Decode(&raw)
		f := s.large[raw.FileID]
		if f == nil {
			fail(w, 400, "bad_request", "no such large file")
			return
		}
		for i := 1; i <= len(s.parts[f.id]); i++ {
			f.data = append(f.data, s.parts[f.id][i]...)
		}
		f.ts = time.Now().UnixMilli() + int64(s.next)
		f.large = true
		s.files = append(s.files, f)
		delete(s.large, f.id)
		delete(s.parts, f.id)
		reply(w, s.fileJSON(f))
	case route == "/b2api/v1/b2_list_buckets":
		s.Calls["list_buckets"]++
		reply(w, map[string]any{"buckets": []map[string]any{{
			"bucketId": s.BucketID, "accountId": "acct-1", "bucketName": s.Bucket, "bucketType": "allPrivate",
		}}})
	case route == "/b2api/v1/b2_list_file_names" || route == "/b2api/v1/b2_list_file_versions":
		s.Calls["list"]++
		s.list(w, r, route == "/b2api/v1/b2_list_file_versions")
	case route == "/b2api/v1/b2_get_upload_url":
		reply(w, map[string]any{"bucketId": s.BucketID, "uploadUrl": s.URL + "/upload/1", "authorizationToken": "upload-token"})
	case strings.HasPrefix(route, "/upload/"):
		s.Calls["upload"]++
		s.upload(w, r)
	case route == "/b2api/v1/b2_download_file_by_id" || strings.HasPrefix(route, "/file/"):
		s.Calls["download"]++
		s.download(w, r)
	case route == "/b2api/v1/b2_delete_file_version":
		s.Calls["delete"]++
		var in struct{ FileID, FileName string }
		var raw map[string]string
		_ = json.NewDecoder(r.Body).Decode(&raw)
		in.FileID, in.FileName = raw["fileId"], raw["fileName"]
		for i, f := range s.files {
			if f.id == in.FileID {
				s.files = append(s.files[:i], s.files[i+1:]...)
				reply(w, map[string]string{"fileId": in.FileID, "fileName": in.FileName})
				return
			}
		}
		fail(w, 400, "file_not_present", "no such file")
	case route == "/b2api/v1/b2_hide_file":
		s.Calls["hide"]++
		var raw map[string]string
		_ = json.NewDecoder(r.Body).Decode(&raw)
		f := s.newVersion(raw["fileName"], nil, "hide", "", nil)
		reply(w, s.fileJSON(f))
	case route == "/b2api/v1/b2_copy_file":
		s.Calls["copy"]++
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		src, _ := raw["sourceFileId"].(string)
		name, _ := raw["fileName"].(string)
		for _, f := range s.files {
			if f.id == src {
				nf := s.newVersion(name, append([]byte(nil), f.data...), "upload", f.ctype, f.info)
				reply(w, s.fileJSON(nf))
				return
			}
		}
		fail(w, 404, "not_found", "no such source file")
	default:
		fail(w, 404, "not_found", "fakeb2 doesn't know "+route)
	}
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, versions bool) {
	var in struct {
		BucketID      string `json:"bucketId"`
		StartFileName string `json:"startFileName"`
		MaxFileCount  int    `json:"maxFileCount"`
		Prefix        string `json:"prefix"`
		Delimiter     string `json:"delimiter"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if s.NamePrefix != "" && !strings.HasPrefix(in.Prefix, s.NamePrefix) {
		fail(w, 401, "unauthorized", "prefix not allowed")
		return
	}
	var all []*file
	if versions {
		all = append(all, s.files...)
		sort.SliceStable(all, func(i, j int) bool {
			if all[i].name != all[j].name {
				return all[i].name < all[j].name
			}
			return all[i].ts > all[j].ts
		})
	} else {
		all = s.current()
	}
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, f := range all {
		if !strings.HasPrefix(f.name, in.Prefix) || f.name < in.StartFileName {
			continue
		}
		if in.Delimiter != "" {
			rest := f.name[len(in.Prefix):]
			if i := strings.Index(rest, in.Delimiter); i >= 0 {
				folder := in.Prefix + rest[:i+1]
				if !seen[folder] {
					seen[folder] = true
					out = append(out, map[string]any{"fileId": nil, "fileName": folder, "action": "folder", "size": 0, "uploadTimestamp": 0})
				}
				continue
			}
		}
		j := s.fileJSON(f)
		out = append(out, j)
	}
	reply(w, map[string]any{"files": out, "nextFileName": nil, "nextFileId": nil})
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "upload-token" {
		fail(w, 401, "bad_auth_token", "bad upload token")
		return
	}
	name, err := url.PathUnescape(r.Header.Get("X-Bz-File-Name"))
	if err != nil || name == "" {
		fail(w, 400, "bad_request", "bad file name")
		return
	}
	if s.NamePrefix != "" && !strings.HasPrefix(name, s.NamePrefix) {
		fail(w, 401, "unauthorized", "name not allowed")
		return
	}
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("X-Bz-Content-Sha1") == "hex_digits_at_end" {
		if len(body) < 40 {
			fail(w, 400, "bad_request", "short body")
			return
		}
		want := string(body[len(body)-40:])
		body = body[:len(body)-40]
		if sum(body) != want {
			fail(w, 400, "bad_request", "sha1 mismatch")
			return
		}
	}
	info := map[string]string{}
	for k, v := range r.Header {
		if lk := strings.ToLower(k); strings.HasPrefix(lk, "x-bz-info-") {
			info[lk[len("x-bz-info-"):]] = v[0]
		}
	}
	f := s.newVersion(name, body, "upload", r.Header.Get("Content-Type"), info)
	reply(w, s.fileJSON(f))
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	var f *file
	if id := r.URL.Query().Get("fileId"); id != "" {
		for _, x := range s.files {
			if x.id == id {
				f = x
			}
		}
	} else {
		name := strings.TrimPrefix(r.URL.Path, "/file/"+s.Bucket+"/")
		for _, x := range s.current() {
			if x.name == name {
				f = x
			}
		}
	}
	if f == nil || f.action != "upload" {
		fail(w, 404, "not_found", "no such file")
		return
	}
	data := f.data
	status := http.StatusOK
	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		spec := strings.TrimPrefix(rng, "bytes=")
		lo, hi, _ := strings.Cut(spec, "-")
		start, _ := strconv.Atoi(lo)
		end := len(data) - 1
		if hi != "" {
			end, _ = strconv.Atoi(hi)
		}
		end = min(end, len(data)-1)
		if start > end {
			start, end = 0, -1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(f.data)))
		data = data[start : end+1]
		status = http.StatusPartialContent
	}
	h := w.Header()
	h.Set("X-Bz-File-Id", f.id)
	h.Set("X-Bz-File-Name", url.PathEscape(f.name))
	h.Set("X-Bz-Upload-Timestamp", strconv.FormatInt(f.ts, 10))
	h.Set("X-Bz-Content-Sha1", sum(f.data))
	h.Set("Content-Type", f.ctype)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	for k, v := range f.info {
		h.Set("X-Bz-Info-"+k, v)
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// Open counts unfinished large files and their bytes.
func (s *Server) Open() (n int, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.parts {
		n++
		for _, b := range p {
			bytes += int64(len(b))
		}
	}
	return
}
