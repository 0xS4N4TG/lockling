package fp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rclone/rclone/vfs"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// PageSize is how many items a page of children, changes or the working
// set holds.
var PageSize = 200

// Classifier maps engine errors to an HTTP status and a kind the
// extension understands. It returns 0 for errors it doesn't know.
type Classifier func(error) (int, string)

// Handler serves the /fp/* API. tree returns the current tree, or an
// error when the drive isn't open (the extension then reports the server
// as unreachable or the user as signed out).
func Handler(tree func() (*Tree, error), classify Classifier) http.Handler {
	h := &handler{tree: tree, classify: classify}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /fp/item", h.item)
	mux.HandleFunc("GET /fp/lookup", h.lookup)
	mux.HandleFunc("GET /fp/children", h.children)
	mux.HandleFunc("GET /fp/workingset", h.workingSet)
	mux.HandleFunc("GET /fp/changes", h.changes)
	mux.HandleFunc("GET /fp/anchor", h.anchor)
	mux.HandleFunc("GET /fp/content", h.getContent)
	mux.HandleFunc("PUT /fp/content", h.putContent)
	mux.HandleFunc("POST /fp/item", h.postItem)
	mux.HandleFunc("POST /fp/delete", h.delete)
	mux.HandleFunc("POST /fp/pin", h.pin)
	mux.HandleFunc("POST /fp/renew", h.renew)
	mux.HandleFunc("GET /fp/unsent", h.unsent)
	return mux
}

type handler struct {
	tree     func() (*Tree, error)
	classify Classifier
}

func (h *handler) fail(w http.ResponseWriter, err error) {
	code, kind := http.StatusInternalServerError, "error"
	var br badRequest
	switch {
	case errors.As(err, &br):
		code, kind = http.StatusBadRequest, "badRequest"
	case errors.Is(err, ErrNoSuchItem), errors.Is(err, vfs.ENOENT), errors.Is(err, os.ErrNotExist):
		code, kind = http.StatusNotFound, "noSuchItem"
	case errors.Is(err, ErrAnchorExpired):
		code, kind = http.StatusGone, "anchorExpired"
	case errors.Is(err, ErrVersionChanged):
		code, kind = http.StatusConflict, "versionChanged"
	case errors.Is(err, ErrExists), errors.Is(err, vfs.EEXIST):
		code, kind = http.StatusConflict, "exists"
	case errors.Is(err, syscall.ENOSPC):
		code, kind = http.StatusInsufficientStorage, "diskFull"
	case errors.Is(err, queue.ErrNameTooLong):
		code, kind = http.StatusBadRequest, "nameTooLong"
	case errors.Is(err, ErrOffline):
		code, kind = http.StatusGatewayTimeout, "offline" // 503 means signed out to the extension
	case errors.Is(err, ErrUnsent):
		code, kind = http.StatusInternalServerError, "unsent"
	case errors.Is(err, ErrNoRoom), strings.Contains(err.Error(), "storageQuotaExceeded"):
		code, kind = http.StatusInsufficientStorage, "noRoom"
	default:
		if h.classify != nil {
			if c, k := h.classify(err); c != 0 {
				code, kind = c, k
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "kind": kind})
}

type badRequest struct{ error }

func ok(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (t *Tree) itemView(r *Record) Item {
	item := r.Item()
	item.NoTrash = t.opt.Bin == nil
	item.ReadOnly = r.Parent != TrashID && t.opt.ReadOnly != nil && t.opt.ReadOnly(r.Path)
	item.Fixed = r.Parent == RootID && t.fixed(r.Path)
	if r.Dir || r.Parent == TrashID {
		return item
	}
	if r.Unsent || r.InQueue {
		item.Waiting = true
		item.MetadataVersion += "-w" // so the system notices when it ends
	}
	return item
}

func (t *Tree) items(rs []*Record) []Item {
	out := make([]Item, 0, len(rs))
	for _, r := range rs {
		out = append(out, t.itemView(r))
	}
	return out
}

func (h *handler) open(w http.ResponseWriter) *Tree {
	t, err := h.tree()
	if err != nil {
		h.fail(w, err)
		return nil
	}
	return t
}

func (h *handler) item(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	rec, err := t.S.Get(r.URL.Query().Get("id"))
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, t.itemView(rec))
}

// lookup finds the item at a decrypted path, for the app's Open and Show
// in Finder. The parent folders are listed on the way if needed.
func (h *handler) lookup(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	rec, err := t.Lookup(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, t.itemView(rec))
}

type page struct {
	Items []Item `json:"items"`
	Next  string `json:"next,omitempty"`
}

func (h *handler) children(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	q := r.URL.Query()
	id, pg := q.Get("id"), q.Get("page")
	if id == "" {
		id = RootID
	}
	if pg == "" {
		// A first page is a fresh look: list the folder now unless the
		// watcher is already keeping it current.
		var err error
		if id == TrashID {
			err = t.SyncBin(r.Context())
		} else if !t.Listed(id) {
			err = t.SyncIDs(r.Context(), id)
		}
		if err != nil {
			h.fail(w, err)
			return
		}
	}
	rs, next, err := t.S.Children(id, pg, PageSize)
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, page{Items: t.items(rs), Next: next})
}

func (h *handler) workingSet(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	rs, next, err := t.S.All(r.URL.Query().Get("page"), PageSize)
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, page{Items: t.items(rs), Next: next})
}

func (h *handler) changes(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	up, del, next, more, err := t.S.ChangesSince(r.URL.Query().Get("anchor"), PageSize)
	if err != nil {
		h.fail(w, err)
		return
	}
	if del == nil {
		del = []string{}
	}
	ok(w, map[string]any{"updated": t.items(up), "deleted": del, "anchor": next, "moreComing": more})
}

func (h *handler) anchor(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	ok(w, map[string]string{"anchor": t.S.Anchor()})
}

// parseRange reads a single "bytes=a-b", "bytes=a-" or "bytes=-n" range.
func parseRange(h string, size int64) (start, end int64, partial bool, err error) {
	if h == "" {
		return 0, size - 1, false, nil
	}
	spec, found := strings.CutPrefix(h, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false, fmt.Errorf("unsupported range %q", h)
	}
	a, b, _ := strings.Cut(spec, "-")
	switch {
	case a == "":
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false, fmt.Errorf("bad range %q", h)
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true, nil
	default:
		start, err = strconv.ParseInt(a, 10, 64)
		if err != nil || start < 0 || start >= size {
			return 0, 0, false, fmt.Errorf("bad range %q", h)
		}
		end = size - 1
		if b != "" {
			if end, err = strconv.ParseInt(b, 10, 64); err != nil || end < start {
				return 0, 0, false, fmt.Errorf("bad range %q", h)
			}
			if end > size-1 {
				end = size - 1
			}
		}
		return start, end, true, nil
	}
}

func (h *handler) getContent(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	q := r.URL.Query()
	rec, err := t.S.Get(q.Get("id"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if !rec.Dir && rec.Parent == TrashID {
		h.binContent(w, r, t, rec)
		return
	}
	if rec.Dir || rec.Parent == TrashID {
		h.fail(w, fmt.Errorf("%w: not a file in the drive", ErrNoSuchItem))
		return
	}
	if v := q.Get("version"); v != "" && v != rec.ContentVersion {
		h.fail(w, ErrVersionChanged)
		return
	}
	if _, ok := t.queued(rec.Path); rec.Unsent && !ok {
		h.fail(w, ErrUnsent) // not the cloud's older version instead
		return
	}
	f, size, err := t.Open(rec.Path)
	if err != nil {
		h.fail(w, err)
		return
	}
	defer f.Close()
	w.Header().Set("X-Sealdrive-Content-Version", rec.ContentVersion)
	w.Header().Set("Accept-Ranges", "bytes")
	if size == 0 {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	start, end, partial, err := parseRange(r.Header.Get("Range"), size)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	// Read the first chunk before sending headers, so a failed download
	// or integrity check is reported as an error, not a short file.
	buf := make([]byte, 256*1024)
	want := end - start + 1
	first := int(min(int64(len(buf)), want))
	n, err := f.ReadAt(buf[:first], start)
	if n < first {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		h.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}
	off := start
	for {
		if _, werr := w.Write(buf[:n]); werr != nil {
			return
		}
		off += int64(n)
		left := end + 1 - off
		if left <= 0 {
			return
		}
		n, err = f.ReadAt(buf[:min(int64(len(buf)), left)], off)
		if n == 0 {
			_ = err
			// Headers are gone; cutting the body short tells the
			// extension the download failed.
			panic(http.ErrAbortHandler)
		}
	}
}

func modTime(q string) time.Time {
	if q == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, q); err == nil {
		return t
	}
	return time.Time{}
}

// binContent serves a file in the bin (Finder's Trash: Quick Look, open,
// copy out). Ranges are served by reading up to the start, as the bin is
// rarely read and Drive gives no random access to encrypted files here.
func (h *handler) binContent(w http.ResponseWriter, r *http.Request, t *Tree, rec *Record) {
	br, ok := t.opt.Bin.(BinReader)
	if !ok || rec.DriveID == "" {
		h.fail(w, fmt.Errorf("%w: this item in the bin can't be read from here", ErrNoSuchItem))
		return
	}
	size := rec.Size
	start, end, partial := int64(0), size-1, false
	if size > 0 {
		var err error
		start, end, partial, err = parseRange(r.Header.Get("Range"), size)
		if err != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
	}
	rc, err := br.OpenBin(r.Context(), rec.DriveID)
	if err != nil {
		h.fail(w, err)
		return
	}
	defer rc.Close()
	if start > 0 {
		if _, err := io.CopyN(io.Discard, rc, start); err != nil {
			h.fail(w, err)
			return
		}
	}
	w.Header().Set("X-Sealdrive-Content-Version", rec.ContentVersion)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	want := int64(0)
	if size > 0 {
		want = end - start + 1
	}
	w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = io.CopyN(w, rc, want)
}

func (h *handler) putContent(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	q := r.URL.Query()
	mod := modTime(q.Get("modTime"))
	size := r.ContentLength
	var (
		rec, conflict *Record
		err           error
		body          io.Reader = r.Body
	)
	if name := q.Get("handoff"); name != "" {
		// Only a plain name, so nothing outside the folder is ever moved.
		at := filepath.Join(t.opt.HandoffDir, name)
		st, serr := os.Lstat(at)
		if t.opt.HandoffDir == "" || t.opt.Queue == nil || filepath.Base(name) != name || serr != nil || !st.Mode().IsRegular() {
			h.fail(w, badRequest{errors.New("no such file to take over")})
			return
		}
		body, size = Handoff{at}, st.Size()
	}
	if id := q.Get("id"); id != "" {
		rec, conflict, err = t.WriteContent(r.Context(), id, q.Get("base"), body, size, mod)
	} else {
		rec, err = t.CreateFile(r.Context(), q.Get("parent"), q.Get("name"), body, size, mod)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	out := map[string]any{"item": t.itemView(rec)}
	if conflict != nil {
		out["conflict"] = t.itemView(conflict)
	}
	ok(w, out)
}

func (h *handler) postItem(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	var in struct {
		ID string `json:"id"`
		ItemChange
		Dir bool `json:"dir"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		h.fail(w, badRequest{err})
		return
	}
	var (
		rec *Record
		err error
	)
	if in.ID == "" {
		if !in.Dir || in.Name == nil {
			h.fail(w, badRequest{errors.New("new items need dir and name; files are created with PUT /fp/content")})
			return
		}
		parent := RootID
		if in.Parent != nil {
			parent = *in.Parent
		}
		rec, err = t.MakeDir(r.Context(), parent, *in.Name)
	} else {
		rec, err = t.Update(r.Context(), in.ID, in.ItemChange)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, t.itemView(rec))
}

func (h *handler) delete(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	q := r.URL.Query()
	if err := t.Delete(r.Context(), q.Get("id"), q.Get("base")); err != nil {
		h.fail(w, err)
		return
	}
	ok(w, map[string]any{})
}

func (h *handler) pin(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	q := r.URL.Query()
	keep, err := strconv.ParseBool(q.Get("keep"))
	if err != nil {
		h.fail(w, badRequest{errors.New("keep must be true or false")})
		return
	}
	rec, err := t.SetPinned(q.Get("id"), keep)
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, t.itemView(rec))
}

// renew gives the files in {"ids": [...]} a new content version.
func (h *handler) renew(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	var in struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		h.fail(w, badRequest{err})
		return
	}
	n, err := t.Renew(in.IDs)
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, map[string]int{"renewed": n})
}

// unsent lists the files only Finder has: they never reached the cloud, and
// the upload queue lost them. The app sends them again from Finder's copy.
func (h *handler) unsent(w http.ResponseWriter, r *http.Request) {
	t := h.open(w)
	if t == nil {
		return
	}
	list, err := t.Unsent()
	if err != nil {
		h.fail(w, err)
		return
	}
	ok(w, page{Items: t.items(list)})
}
