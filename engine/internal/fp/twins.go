package fp

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"sync"

	"github.com/rclone/rclone/fs"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/text/unicode/norm"
)

// A Mac's disk takes "Photo.jpg" and "photo.jpg" for one name, and so it
// does the two spellings of "é". The cloud can hold both. The VFS caches
// files on the disk by name, so two such files would share one cached copy,
// and with the same size and date nothing would tell them apart.

func fold(name string) string { return strings.ToLower(norm.NFC.String(name)) }

// twin says whether the folder of p holds another name the disk would take
// for the one of p.
func (t *Tree) twin(p string) bool { return t.Twin(p) != "" }

// Twin is that other name, or "".
func (t *Tree) Twin(p string) string {
	if t.S == nil || p == "" {
		return ""
	}
	dir, err := t.S.ByPath(parentPath(p))
	if err != nil {
		return ""
	}
	name, found := path.Base(p), ""
	want := fold(name)
	_ = t.S.db.View(func(tx *bolt.Tx) error {
		kids := tx.Bucket(bKids).Bucket([]byte(dir.ID))
		if kids == nil {
			return nil
		}
		c := kids.Cursor()
		for k, _ := c.First(); k != nil && found == ""; k, _ = c.Next() {
			if len(k) > 0 && string(k) != name && fold(string(k)) == want {
				found = string(k)
			}
		}
		return nil
	})
	return found
}

// stored reads a file straight from the cloud. It keeps one download open
// and starts another when the reader jumps.
type stored struct {
	o fs.Object

	mu  sync.Mutex
	in  io.ReadCloser
	at  int64 // where in continues
	pos int64 // of Read
}

func (t *Tree) openStored(p string) (File, int64, error) {
	o, err := t.V.Fs().NewObject(context.Background(), p)
	if err != nil {
		return nil, 0, err
	}
	return &stored{o: o}, o.Size(), nil
}

func (s *stored) ReadAt(b []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if off >= s.o.Size() {
		return 0, io.EOF
	}
	if s.in == nil || s.at != off {
		s.close()
		in, err := s.o.Open(context.Background(), &fs.RangeOption{Start: off, End: -1})
		if err != nil {
			return 0, err
		}
		s.in, s.at = in, off
	}
	n, err := io.ReadFull(s.in, b)
	s.at += int64(n)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	if err != nil {
		s.close()
	}
	return n, err
}

func (s *stored) Read(b []byte) (int, error) {
	n, err := s.ReadAt(b, s.pos)
	s.pos += int64(n)
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

func (s *stored) close() {
	if s.in != nil {
		_ = s.in.Close()
		s.in = nil
	}
}

func (s *stored) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.close()
	return nil
}
