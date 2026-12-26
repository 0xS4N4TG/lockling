package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rclone/rclone/backend/crypt"
	"github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
	rwalk "github.com/rclone/rclone/fs/walk"
	"github.com/rclone/rclone/lib/encoder"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/gate"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// ErrTaken means the cloud has another file at that path, which the queued
// one isn't an edit of. It was left alone.
var ErrTaken = errors.New("another file is in the cloud at that path")

// ErrDamaged means a queued file no longer has the content it was saved
// with: the disk returned something else.
var ErrDamaged = errors.New("the file on this Mac no longer has the content it was saved with")

// Upload sends one file from the queue. It returns only when the provider's
// checksum of what it received, if it gives one, matches what was sent, and
// what was sent is what Finder saved. An upload that an earlier run finished isn't repeated;
// one that was cut off is sent again as a whole.
func (s *Stack) Upload(ctx context.Context, e queue.Entry, at string) (queue.Cloud, error) {
	dst, err := s.Crypt.NewObject(ctx, e.Path)
	switch {
	case err == nil:
		tag := queue.TagOf(ctx, dst)
		if e.Base == "" || e.Base == queue.Unknown || !queue.SameVersion(e.Base, tag) {
			got, err := s.compare(ctx, dst, e, at)
			if err != nil {
				return queue.Cloud{}, err
			}
			switch got {
			case storedSame:
				// Its answer got lost, so the signed list may take it for
				// one that never arrived.
				if s.names.plain(e.Path) {
					return cloudOf(ctx, dst), nil
				}
				return cloudOf(ctx, dst), s.Gate.Accept(ctx, s.names.encFile(e.Path))
			case storedOther:
				return queue.Cloud{}, ErrTaken
			case storedStart:
				// Another Mac may have cut the file down on purpose while
				// this one edited it. Keep both.
				if e.Base != "" {
					return queue.Cloud{}, ErrTaken
				}
			}
			// Broken, or only the start of this new file: replacing it
			// loses nothing.
		}
	case errors.Is(err, fs.ErrorIsDir), errors.Is(err, fs.ErrorNotAFile):
		return queue.Cloud{}, ErrTaken
	case gone(err):
		dst = nil
	default:
		return queue.Cloud{}, err
	}
	// Before anything in the cloud changes: is this still what was saved?
	if sum, err := hashOf(ctx, at); err != nil {
		return queue.Cloud{}, err
	} else if sum != e.SHA256 {
		return queue.Cloud{}, ErrDamaged
	}
	raw, err := localObject(ctx, at)
	if err != nil {
		return queue.Cloud{}, err
	}
	src := &source{Object: raw, remote: e.Path, mod: e.ModTime}
	in, err := src.Open(ctx)
	if err != nil {
		return queue.Cloud{}, err
	}
	// Straight to the encryption layer, which compares the checksum. rclone's
	// own copy step would send a file up to ten times over before it gave up;
	// the queue tries again by itself, and later.
	o := dst
	if dst == nil {
		o, err = s.Crypt.Put(gate.Absent(ctx), in, src)
	} else {
		err = dst.Update(ctx, in, src)
	}
	_ = in.Close()
	if err != nil {
		return queue.Cloud{}, err
	}
	if o == nil {
		return queue.Cloud{}, errors.New("the upload returned no file")
	}
	if hex.EncodeToString(src.read.Sum(nil)) != e.SHA256 {
		// Not ErrDamaged: the file was right a moment ago. Try again.
		return queue.Cloud{}, errors.New("what was read for the upload isn't what was saved")
	}
	if o.Size() != e.Size {
		return queue.Cloud{}, fmt.Errorf("the cloud has %d bytes of %d", o.Size(), e.Size)
	}
	if s.names.plain(e.Path) {
		// The encryption layer does this for the others.
		if same, known, err := s.samePlain(ctx, o, at); err != nil {
			return queue.Cloud{}, err
		} else if known && !same {
			if dst == nil {
				_ = o.Remove(ctx)
			}
			return queue.Cloud{}, errors.New("the cloud got something else than what was sent")
		}
	}
	// Without a checksum from the provider nothing was compared yet. Found
	// does it, by reading the file, before the copy on this Mac may go.
	return cloudOf(ctx, o), nil
}

// AcceptUnder puts a file, or all files of a folder, in the signed list:
// something the person put back under another name than it had. raw is its
// path in the cloud.
func (s *Stack) AcceptUnder(ctx context.Context, raw string) error {
	if raw == "" {
		return errors.New("its place in the cloud isn't known")
	}
	if plainRaw(raw) {
		return nil
	}
	f := s.Gate.UnWrap()
	if flush := f.Features().DirCacheFlush; flush != nil {
		flush() // it still knows the old name
	}
	if _, err := f.NewObject(ctx, raw); err == nil {
		return s.Gate.Accept(ctx, raw)
	} else if !errors.Is(err, fs.ErrorIsDir) && !errors.Is(err, fs.ErrorNotAFile) && !gone(err) {
		return err
	}
	var errs []error
	err := rwalk.ListR(ctx, f, raw, true, -1, rwalk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			errs = append(errs, s.Gate.Accept(ctx, e.Remote()))
		}
		return nil
	})
	return errors.Join(append(errs, err)...)
}

func hashOf(ctx context.Context, p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return "", err
		}
	}
}

// HasSame says whether the cloud has a file with exactly this content at
// e.Path; at is the content on this Mac.
func (s *Stack) HasSame(ctx context.Context, e queue.Entry, at string) (bool, error) {
	tag, err := s.SameTag(ctx, e, at)
	return tag != "", err
}

// SameTag is HasSame, with the version the cloud has it as; "" if it hasn't.
func (s *Stack) SameTag(ctx context.Context, e queue.Entry, at string) (string, error) {
	o, err := s.Crypt.NewObject(ctx, e.Path)
	if gone(err) || errors.Is(err, fs.ErrorIsDir) || errors.Is(err, fs.ErrorNotAFile) {
		return "", nil
	}
	if err != nil || o.Size() != e.Size {
		return "", err
	}
	if got, err := s.compare(ctx, o, e, at); err != nil || got != storedSame {
		return "", err
	}
	return queue.TagOf(ctx, o), nil
}

func gone(err error) bool {
	return errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound)
}

func cloudOf(ctx context.Context, o fs.Object) queue.Cloud {
	c := queue.Cloud{Tag: queue.TagOf(ctx, o), ModTime: o.ModTime(ctx)}
	if ider, ok := o.(fs.IDer); ok {
		c.DriveID = ider.ID()
	}
	if raw := fs.UnWrapObject(o); raw != nil && raw.Fs().Hashes().Contains(hash.MD5) {
		if sum, err := raw.Hash(ctx, hash.MD5); err == nil {
			c.MD5 = sum
		}
	}
	return c
}

func localObject(ctx context.Context, at string) (fs.Object, error) {
	lf, err := local.NewFs(ctx, "queue", filepath.Dir(at), configmap.Simple{"encoding": "None"})
	if err != nil {
		return nil, err
	}
	return lf.NewObject(ctx, filepath.Base(at))
}

// source is a queued file under its path in the drive. It hashes what is
// read from it.
type source struct {
	fs.Object
	remote string
	mod    time.Time
	read   hash256
}

func (s *source) Remote() string                    { return s.remote }
func (s *source) String() string                    { return s.remote }
func (s *source) ModTime(context.Context) time.Time { return s.mod }

func (s *source) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	in, err := s.Object.Open(ctx, options...)
	if err != nil {
		return nil, err
	}
	// Whoever reads may stop at the last byte without asking for more, so
	// the hash is there at any time and doesn't wait for the end.
	s.read = sha256.New()
	return struct {
		io.Reader
		io.Closer
	}{io.TeeReader(in, s.read), in}, nil
}

type hash256 = interface {
	io.Writer
	Sum([]byte) []byte
}

// ---- comparing ----------------------------------------------------------

type stored int

const (
	storedSame   stored = iota // the same content, compared in full
	storedOther                // someone's file, with other content
	storedBroken               // no file of this drive: it can't be decrypted
	storedStart                // the start of this file, or empty: nothing that isn't in it
)

// compare says whether a file in the cloud has the content of a queued one.
// The local file is encrypted again with the nonce of the one in the cloud,
// which must give the provider's checksum. If it doesn't, or there is none,
// the file is read. Reads go around the signed list: a file it doesn't know
// yet may be another Mac's edit, whose list is still on its way, and must
// not count as broken.
func (s *Stack) compare(ctx context.Context, o fs.Object, e queue.Entry, at string) (stored, error) {
	raw, err := s.Gate.UnWrap().NewObject(ctx, s.names.encFile(o.Remote()))
	if err != nil {
		return 0, err
	}
	if o.Size() < e.Size {
		if start, err := s.startsWith(ctx, raw, at); broken(err) {
			return storedBroken, nil
		} else if err != nil {
			return 0, err
		} else if start {
			return storedStart, nil
		}
	}
	if s.names.plain(e.Path) {
		if o.Size() != e.Size {
			return storedOther, nil
		}
		if same, known, err := s.samePlain(ctx, raw, at); err != nil || known {
			if same {
				return storedSame, nil
			}
			return storedOther, err
		}
	} else if o.Size() != e.Size {
		// Other content for sure. Its ends show whether it is whole.
		for _, off := range []int64{0, max(0, o.Size()-1)} {
			if err := s.readRaw(ctx, raw, off, 1, io.Discard); broken(err) {
				return storedBroken, nil
			} else if err != nil {
				return 0, err
			}
		}
		return storedOther, nil
	}
	if same, err := s.sameHash(ctx, o, raw, at); err == nil && same {
		return storedSame, nil
	} else if err != nil && !broken(err) {
		return 0, err
	}
	h := sha256.New()
	if err := s.readRaw(ctx, raw, 0, -1, h); broken(err) {
		return storedBroken, nil
	} else if err != nil {
		return 0, err
	}
	if hex.EncodeToString(h.Sum(nil)) == e.SHA256 {
		return storedSame, nil
	}
	return storedOther, nil
}

// startsWith says whether the local file starts with all of a stored one. It
// stops reading at the first difference.
func (s *Stack) startsWith(ctx context.Context, raw fs.Object, at string) (bool, error) {
	f, err := os.Open(at)
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = s.readRaw(ctx, raw, 0, -1, &sameAs{f: f})
	if errors.Is(err, errDiffers) {
		return false, nil
	}
	return err == nil, err
}

var errDiffers = errors.New("the content differs")

// sameAs fails the first write that isn't what comes next in f.
type sameAs struct {
	f   io.Reader
	buf []byte
}

func (w *sameAs) Write(p []byte) (int, error) {
	if len(w.buf) < len(p) {
		w.buf = make([]byte, len(p))
	}
	if _, err := io.ReadFull(w.f, w.buf[:len(p)]); err == io.EOF || err == io.ErrUnexpectedEOF {
		return 0, errDiffers
	} else if err != nil {
		return 0, err
	}
	if !bytes.Equal(p, w.buf[:len(p)]) {
		return 0, errDiffers
	}
	return len(p), nil
}

// readRaw decrypts part of a stored file.
func (s *Stack) readRaw(ctx context.Context, raw fs.Object, offset, limit int64, w io.Writer) error {
	if plainRaw(raw.Remote()) { // always asked for as a whole
		in, err := raw.Open(ctx)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, in)
		return errors.Join(err, in.Close())
	}
	in, err := s.Cipher.DecryptDataSeek(ctx, func(ctx context.Context, off, lim int64) (io.ReadCloser, error) {
		if off == 0 && lim < 0 {
			return raw.Open(ctx)
		}
		end := int64(-1)
		if lim >= 0 {
			end = off + lim - 1
		}
		return raw.Open(ctx, &fs.RangeOption{Start: off, End: end})
	}, offset, limit)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, in)
	return errors.Join(err, in.Close())
}

// samePlain compares a file that isn't encrypted with the local one by the
// provider's checksum. known is false if there is none.
func (s *Stack) samePlain(ctx context.Context, o fs.Object, at string) (same, known bool, err error) {
	raw := fs.UnWrapObject(o)
	typ := raw.Fs().Hashes().GetOne()
	if typ == hash.None {
		return false, false, nil
	}
	want, err := raw.Hash(ctx, typ)
	if err != nil || want == "" {
		return false, false, nil
	}
	got, err := sumOf(ctx, at, typ)
	return err == nil && hash.Equals(got, want), err == nil, err
}

func broken(err error) bool {
	for _, b := range []error{crypt.ErrorEncryptedBadBlock, crypt.ErrorEncryptedBadMagic,
		crypt.ErrorEncryptedFileTooShort, crypt.ErrorEncryptedFileBadHeader} {
		if errors.Is(err, b) {
			return true
		}
	}
	return false
}

func (s *Stack) sameHash(ctx context.Context, o, raw fs.Object, at string) (bool, error) {
	co, ok := o.(*crypt.Object)
	if !ok {
		return false, nil
	}
	typ := co.Object.Fs().Hashes().GetOne()
	if typ == hash.None {
		return false, nil
	}
	want, err := co.Object.Hash(ctx, typ)
	if err != nil || want == "" {
		return false, nil
	}
	src, err := localObject(ctx, at)
	if err != nil {
		return false, err
	}
	around := *co // reads the nonce from raw, not through the signed list
	around.Object = raw
	got, err := s.Crypt.(*mixedFs).ComputeHash(ctx, &around, src, typ)
	return err == nil && hash.Equals(got, want), err
}

// Found asks the cloud for a fresh listing of the folders of these uploaded
// files, and returns the ones it has as they were uploaded. It is the last
// check before the copies on this Mac go. One request covers a folder, not
// a file; only one without a checksum, or with another than the upload's, is
// read and compared in full. at says where the content of a file is on this Mac.
func (s *Stack) Found(ctx context.Context, list []queue.Entry, at func(queue.Entry) string) (map[string]bool, error) {
	dirs := map[string][]queue.Entry{}
	for _, e := range list {
		d := path.Dir(e.Path)
		if d == "." {
			d = ""
		}
		dirs[d] = append(dirs[d], e)
	}
	ok := map[string]bool{}
	for d, es := range dirs {
		entries, err := s.Crypt.List(ctx, d)
		if err != nil {
			if gone(err) {
				continue
			}
			return nil, err
		}
		have := map[string]fs.Object{}
		for _, en := range entries {
			if o, is := en.(fs.Object); is {
				have[o.Remote()] = o
			}
		}
		for _, e := range es {
			o := have[e.Path]
			if o == nil || o.Size() != e.Size || e.Cloud == nil {
				continue
			}
			if tag := queue.TagOf(ctx, o); queue.Hashed(tag) && queue.SameVersion(e.Cloud.Tag, tag) {
				ok[e.ID] = true
				continue
			}
			seen := e.ID + " " + queue.TagOf(ctx, o)
			if _, done := s.readBack.Load(seen); !done {
				got, err := s.compare(ctx, o, e, at(e))
				if err != nil {
					return nil, err
				}
				if got != storedSame {
					continue
				}
				s.readBack.Store(seen, true) // not again while its folder waits
			}
			ok[e.ID] = true
		}
	}
	return ok, nil
}

// ---- files left by older versions --------------------------------------

// Adopt moves files into the queue that a version before it left waiting in
// rclone's cache at cacheDir. Nothing may be using the cache. A file leaves
// the cache only once the queue has it.
func Adopt(cacheDir string, q *queue.Queue) error {
	meta := filepath.Join(cacheDir, cacheMeta, cryptName)
	return filepath.WalkDir(meta, func(p string, d iofs.DirEntry, err error) error {
		if errors.Is(err, iofs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(meta, p)
		if err != nil {
			return err
		}
		data := filepath.Join(cacheDir, cacheData, cryptName, rel)
		if waiting, err := waitingFile(data, p); err != nil || !waiting {
			return err
		}
		name := encoder.OS.ToStandardPath(filepath.ToSlash(rel))
		if err := adopt(q, name, data, p); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, f := range []string{data, p} {
			if err := os.Remove(f); err != nil {
				return err
			}
		}
		return nil
	})
}

func adopt(q *queue.Queue, name, data, meta string) error {
	raw, err := os.ReadFile(meta)
	if err != nil {
		return err
	}
	var info struct{ ModTime time.Time }
	_ = json.Unmarshal(raw, &info)
	s, err := q.StageFile(path.Base(name), data, info.ModTime)
	if err != nil {
		return err
	}
	if have, ok := q.At(name); ok {
		if have.SHA256 == s.Entry().SHA256 {
			s.Discard() // taken in before a crash
			return nil
		}
		// Two versions of one file were waiting. Keep both.
		ext := path.Ext(name)
		name = fmt.Sprintf("%s (recovered %s)%s", name[:len(name)-len(ext)], s.Entry().ID[:6], ext)
	}
	_, err = s.Commit(name, queue.Unknown)
	return err
}

// Limits of the providers for an encrypted name and path. Google has none
// that a name in Finder can reach.
func (b *Backend) limits() (name, path int) {
	switch {
	case b.IsLocal(), b.Provider() == Dropbox:
		return 255, 0
	case b.Provider() == Google:
		return 0, 0
	}
	return 0, 1024 - len(b.top()+"/"+DataFolder+"/") - 64 // room for the bin's prefix
}

// NameFits says whether the provider can store a file or folder at p.
func (s *Stack) NameFits(p string) error {
	enc := s.names.encFile(p)
	if s.maxPath > 0 && len(enc) > s.maxPath {
		return queue.ErrNameTooLong
	}
	for _, part := range strings.Split(enc, "/") {
		if s.maxName > 0 && len(part) > s.maxName {
			return queue.ErrNameTooLong
		}
	}
	return nil
}
