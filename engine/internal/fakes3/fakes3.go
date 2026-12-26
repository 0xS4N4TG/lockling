// Package fakes3 is a small in-memory S3 server with one bucket, for tests.
// It speaks the part of the S3 API that Lockling's R2 backend uses: put,
// copy, get and head (with ranges), delete, and list with a prefix and a
// delimiter.
package fakes3

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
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

// Server is a fake bucket.
type Server struct {
	*httptest.Server
	Bucket string

	mu      sync.Mutex
	objects map[string]*object
	parts   map[string]map[int][]byte
}

type object struct {
	multi string
	data  []byte
	mod   time.Time
}

// New starts a server for a bucket. Call Close when done.
func New(bucket string) *Server {
	s := &Server{Bucket: bucket, objects: map[string]*object{}, parts: map[string]map[int][]byte{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

func etag(b []byte) string {
	sum := md5.Sum(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// Keys returns every object key, sorted.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Get returns an object's bytes.
func (s *Server) Get(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), o.data...), true
}

// Everything returns every key and its bytes, for checks that nothing
// readable was stored.
func (s *Server) Everything() (keys []string, data [][]byte) {
	for _, k := range s.Keys() {
		b, _ := s.Get(k)
		keys = append(keys, k)
		data = append(data, b)
	}
	return
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.Contains(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	if r.URL.Path == "/"+s.Bucket && q.Get("list-type") == "2" {
		s.list(w, q.Get("prefix"), q.Get("delimiter"))
		return
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/"+s.Bucket+"/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if id := q.Get("uploadId"); id != "" || q.Has("uploads") {
		s.multipart(w, r, key, id, q)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			s.copy(w, r, key, src)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.objects[key] = &object{data: body, mod: time.Now()}
		w.Header().Set("ETag", etag(body))
	case http.MethodHead, http.MethodGet:
		o, ok := s.objects[key]
		if !ok {
			noSuchKey(w, r.Method == http.MethodHead)
			return
		}
		body := o.data
		h := w.Header()
		h.Set("ETag", o.etag())
		h.Set("Last-Modified", o.mod.UTC().Format(http.TimeFormat))
		if rng := r.Header.Get("Range"); rng != "" && r.Method == http.MethodGet {
			start, end, ok := parseRange(rng, int64(len(body)))
			if !ok {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(body)))
			body = body[start:end]
			h.Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			h.Set("Content-Length", strconv.Itoa(len(body)))
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	case http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func noSuchKey(w http.ResponseWriter, head bool) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	if !head {
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
	}
}

// parseRange reads "bytes=a-b" or "bytes=a-" and returns [start, end).
func parseRange(h string, size int64) (start, end int64, ok bool) {
	spec, found := strings.CutPrefix(h, "bytes=")
	if !found {
		return 0, 0, false
	}
	a, b, _ := strings.Cut(spec, "-")
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start >= size {
		return 0, 0, false
	}
	end = size
	if b != "" {
		last, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		end = min(last+1, size)
	}
	return start, end, true
}

func (s *Server) copy(w http.ResponseWriter, r *http.Request, key, src string) {
	src, err := url.PathUnescape(src)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	from, ok := strings.CutPrefix(strings.TrimPrefix(src, "/"), s.Bucket+"/")
	o, found := s.objects[from]
	if !ok || !found {
		noSuchKey(w, false)
		return
	}
	if want := r.Header.Get("X-Amz-Copy-Source-If-Match"); want != "" && want != o.etag() {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	s.objects[key] = &object{data: append([]byte(nil), o.data...), multi: o.multi, mod: time.Now()}
	w.Header().Set("Content-Type", "application/xml")
	fmt.Fprintf(w, `<CopyObjectResult><ETag>%s</ETag><LastModified>%s</LastModified></CopyObjectResult>`,
		xmlEscape(o.etag()), time.Now().UTC().Format(time.RFC3339))
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (s *Server) list(w http.ResponseWriter, prefix, delimiter string) {
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
	groups := map[string]bool{}
	for _, k := range keys {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		if dir, _, found := strings.Cut(rest, "/"); found && delimiter == "/" {
			g := prefix + dir + "/"
			if !groups[g] {
				groups[g] = true
				fmt.Fprintf(w, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", xmlEscape(g))
			}
			continue
		}
		o := s.objects[k]
		fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>%d</Size><ETag>%s</ETag><LastModified>%s</LastModified></Contents>",
			xmlEscape(k), len(o.data), xmlEscape(o.etag()), o.mod.UTC().Format(time.RFC3339))
	}
	_, _ = io.WriteString(w, "</ListBucketResult>")
}

func (o *object) etag() string {
	if o.multi != "" {
		return o.multi
	}
	return etag(o.data)
}

// Open counts unfinished multipart uploads and their bytes.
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

func (s *Server) multipart(w http.ResponseWriter, r *http.Request, key, id string, q url.Values) {
	switch {
	case r.Method == "POST" && id == "":
		id = fmt.Sprintf("up%d", time.Now().UnixNano())
		s.parts[id] = map[int][]byte{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>", s.Bucket, xmlEscape(key), id)
	case r.Method == "PUT":
		n, _ := strconv.Atoi(q.Get("partNumber"))
		s.mu.Unlock()
		b, err := io.ReadAll(r.Body)
		s.mu.Lock()
		if err != nil {
			w.WriteHeader(400)
			return
		}
		s.parts[id][n] = b
		w.Header().Set("ETag", etag(b))
	case r.Method == "POST":
		_, _ = io.ReadAll(r.Body)
		p := s.parts[id]
		var all, sums []byte
		for i := 1; i <= len(p); i++ {
			all = append(all, p[i]...)
			x := md5.Sum(p[i])
			sums = append(sums, x[:]...)
		}
		x := md5.Sum(sums)
		o := &object{data: all, multi: fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(x[:]), len(p)), mod: time.Now()}
		s.objects[key] = o
		delete(s.parts, id)
		fmt.Fprintf(w, "<CompleteMultipartUploadResult><Key>%s</Key><ETag>%s</ETag></CompleteMultipartUploadResult>", xmlEscape(key), xmlEscape(o.multi))
	case r.Method == "DELETE":
		delete(s.parts, id)
		w.WriteHeader(204)
	}
}
