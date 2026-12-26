package storage

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/backend/crypt"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/gate"
)

// PlainFolder is the folder of the drive whose files are stored as they are,
// when the person allowed it. It has the same name in the cloud, next to the
// encrypted files. Encrypted names are lower-case letters and digits, so
// none of them can be this one.
const PlainFolder = "Not Encrypted"

// InPlain says whether a path of the drive is PlainFolder or in it.
func InPlain(p string) bool {
	return p == PlainFolder || strings.HasPrefix(p, PlainFolder+"/")
}

// plainRaw says whether a path in the cloud, or a key made from one, is of a
// file that isn't encrypted.
func plainRaw(raw string) bool {
	for _, part := range strings.Split(raw, "/") {
		if part == PlainFolder {
			return true
		}
	}
	return false
}

// names translates between paths of the drive and paths in the cloud.
type names struct {
	c *crypt.Cipher
	// on: PlainFolder isn't encrypted. Off, a folder of that name is one
	// like any other.
	on atomic.Bool
}

func (n *names) plain(p string) bool { return n.on.Load() && InPlain(p) }

func (n *names) encFile(p string) string {
	if n.plain(p) {
		return p
	}
	return n.c.EncryptFileName(p)
}

func (n *names) decFile(raw string) (string, error) {
	if plainRaw(raw) {
		return raw, nil
	}
	return n.c.DecryptFileName(raw)
}

func (n *names) decDir(raw string) (string, error) {
	if plainRaw(raw) {
		return raw, nil
	}
	return n.c.DecryptDirName(raw)
}

// SetPlain turns the folder for files that aren't encrypted on or off.
func (s *Stack) SetPlain(on bool) error {
	if on {
		if err := s.Gate.Mkdir(context.Background(), PlainFolder); err != nil {
			return err
		}
	}
	s.names.on.Store(on)
	if root, err := s.VFS.Root(); err == nil {
		root.ForgetAll()
	}
	return nil
}

// RawPlain says whether a path in the cloud is of a file that isn't encrypted.
func (s *Stack) RawPlain(raw string) bool { return plainRaw(raw) }

// Plain says whether a file at p is stored without encryption.
func (s *Stack) Plain(p string) bool { return s.names.plain(p) }

// FileSize is the size of a file whose object in the cloud has n bytes.
func (s *Stack) FileSize(raw string, n int64) int64 {
	if plainRaw(raw) {
		return n
	}
	if d, err := s.Cipher.DecryptedSize(n); err == nil {
		return d
	}
	return n
}

// ---- the file layer -----------------------------------------------------

// mixedFs is the encrypted drive with PlainFolder in it. What is in there
// goes to the cloud directly, everything else through the encryption.
type mixedFs struct {
	*crypt.Fs
	g        *gate.Fs
	names    *names
	features *fs.Features
	// trashFolder: see Backend.
	trashFolder func(ctx context.Context, id string) error
}

func newMixedFs(cf *crypt.Fs, g *gate.Fs, n *names) *mixedFs {
	m := &mixedFs{Fs: cf, g: g, names: n}
	f := *cf.Features()
	// These would pass PlainFolder by, and nothing needs them.
	f.ListR, f.ListP, f.PutUnchecked, f.MergeDirs, f.MkdirMetadata, f.DirSetModTime, f.PublicLink = nil, nil, nil, nil, nil, nil, nil
	if f.PutStream != nil {
		f.PutStream = m.PutStream
	}
	if f.Purge != nil {
		f.Purge = m.Purge
	}
	if f.Copy != nil {
		f.Copy = m.Copy
	}
	if f.Move != nil {
		f.Move = m.Move
	}
	if f.DirMove != nil {
		f.DirMove = m.DirMove
	}
	if f.ChangeNotify != nil {
		f.ChangeNotify = m.ChangeNotify
	}
	m.features = &f
	return m
}

func (m *mixedFs) Features() *fs.Features { return m.features }

// errAcross keeps rclone from moving a file between the two by itself. The
// item tree does it, through the upload queue.
var errAcross = errors.New("a file can't move in or out of the \"" + PlainFolder + "\" folder in one step")

func (m *mixedFs) wrap(o fs.Object, err error) (fs.Object, error) {
	if err != nil || o == nil {
		return nil, err
	}
	return &plainObject{Object: o, m: m}, nil
}

func (m *mixedFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	if m.names.plain(dir) {
		entries, err := m.g.List(ctx, dir)
		if errors.Is(err, fs.ErrorDirNotFound) && dir == PlainFolder {
			return nil, nil // deleted in the cloud; the next upload makes it again
		}
		for i, e := range entries {
			if o, ok := e.(fs.Object); ok {
				entries[i] = &plainObject{Object: o, m: m}
			}
		}
		return entries, err
	}
	entries, err := m.Fs.List(ctx, dir)
	if err == nil && dir == "" && m.names.on.Load() {
		entries = append(entries, fs.NewDir(PlainFolder, time.Time{}))
	}
	return entries, err
}

func (m *mixedFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	if m.names.plain(remote) {
		return m.wrap(m.g.NewObject(ctx, remote))
	}
	return m.Fs.NewObject(ctx, remote)
}

func (m *mixedFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if m.names.plain(src.Remote()) {
		return m.wrap(m.g.Put(ctx, in, src, options...))
	}
	return m.Fs.Put(ctx, in, src, options...)
}

func (m *mixedFs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if m.names.plain(src.Remote()) {
		return m.wrap(m.g.PutStream(ctx, in, src, options...))
	}
	return m.Fs.PutStream(ctx, in, src, options...)
}

func (m *mixedFs) Mkdir(ctx context.Context, dir string) error {
	if m.names.plain(dir) {
		return m.g.Mkdir(ctx, dir)
	}
	return m.Fs.Mkdir(ctx, dir)
}

func (m *mixedFs) Rmdir(ctx context.Context, dir string) error {
	if m.names.plain(dir) {
		return m.g.Rmdir(ctx, dir)
	}
	return m.Fs.Rmdir(ctx, dir)
}

func (m *mixedFs) Purge(ctx context.Context, dir string) error {
	raw := dir
	if !m.names.plain(dir) {
		raw = m.names.c.EncryptDirName(dir)
	}
	err := m.g.Purge(ctx, raw)
	if err == nil || m.trashFolder == nil || !strings.Contains(err.Error(), "appNotAuthorizedToChild") {
		return err
	}
	id, ferr := m.dirID(ctx, raw)
	if ferr != nil {
		return errors.Join(err, ferr)
	}
	if err := m.trashFolder(ctx, id); err != nil {
		return err
	}
	m.g.Purged(raw)
	return nil
}

// dirID is the ID the provider gives a folder.
func (m *mixedFs) dirID(ctx context.Context, raw string) (string, error) {
	parent := path.Dir(raw)
	if parent == "." {
		parent = ""
	}
	entries, err := m.g.List(ctx, parent)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if d, ok := e.(fs.Directory); ok && d.Remote() == raw && d.ID() != "" {
			return d.ID(), nil
		}
	}
	return "", fs.ErrorDirNotFound
}

func (m *mixedFs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	p, isPlain := src.(*plainObject)
	switch {
	case isPlain != m.names.plain(remote):
		return nil, errAcross
	case isPlain:
		return m.wrap(m.g.Copy(ctx, p.Object, remote))
	}
	return m.Fs.Copy(ctx, src, remote)
}

func (m *mixedFs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	p, isPlain := src.(*plainObject)
	switch {
	case isPlain != m.names.plain(remote):
		return nil, errAcross
	case isPlain:
		return m.wrap(m.g.Move(ctx, p.Object, remote))
	}
	return m.Fs.Move(ctx, src, remote)
}

func (m *mixedFs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	from, ok := src.(*mixedFs)
	if !ok {
		return fs.ErrorCantDirMove
	}
	isPlain := m.names.plain(srcRemote)
	switch {
	case isPlain != m.names.plain(dstRemote):
		return errAcross
	case isPlain:
		return m.g.DirMove(ctx, from.g, srcRemote, dstRemote)
	}
	return m.Fs.DirMove(ctx, from.Fs, srcRemote, dstRemote)
}

func (m *mixedFs) ChangeNotify(ctx context.Context, fn func(string, fs.EntryType), poll <-chan time.Duration) {
	m.g.ChangeNotify(ctx, func(raw string, typ fs.EntryType) {
		dec := m.names.decFile
		if typ == fs.EntryDirectory {
			dec = m.names.decDir
		}
		if p, err := dec(raw); err == nil {
			fn(p, typ)
		}
	}, poll)
}

// plainObject is a file in PlainFolder. It says it belongs to the whole
// drive, so that the VFS moves it like any other.
type plainObject struct {
	fs.Object
	m *mixedFs
}

func (o *plainObject) Fs() fs.Info       { return o.m }
func (o *plainObject) UnWrap() fs.Object { return o.Object }

func (o *plainObject) ID() string {
	if i, ok := o.Object.(fs.IDer); ok {
		return i.ID()
	}
	return ""
}

var (
	_ fs.Fs              = (*mixedFs)(nil)
	_ fs.IDer            = (*plainObject)(nil)
	_ fs.ObjectUnWrapper = (*plainObject)(nil)
)

// ---- what differs for these files ---------------------------------------

// sumOf is the provider's own checksum of a local file.
func sumOf(ctx context.Context, at string, typ hash.Type) (string, error) {
	o, err := localObject(ctx, at)
	if err != nil {
		return "", err
	}
	return o.Hash(ctx, typ)
}

// encryptedOnly keeps files that aren't encrypted out of the signed list:
// people edit those in the cloud too, which is no sign of tampering.
type encryptedOnly struct{ gate.Tracker }

func (t encryptedOnly) Intent(p string, h []byte, n int64) {
	if !plainRaw(p) {
		t.Tracker.Intent(p, h, n)
	}
}
func (t encryptedOnly) Commit(p string, h []byte, n int64) {
	if !plainRaw(p) {
		t.Tracker.Commit(p, h, n)
	}
}
func (t encryptedOnly) Abort(p string) {
	if !plainRaw(p) {
		t.Tracker.Abort(p)
	}
}
func (t encryptedOnly) Moved(a, b string) {
	if !plainRaw(a) && !plainRaw(b) {
		t.Tracker.Moved(a, b)
	}
}
func (t encryptedOnly) Copied(a, b string) {
	if !plainRaw(a) && !plainRaw(b) {
		t.Tracker.Copied(a, b)
	}
}
func (t encryptedOnly) DirMoved(a, b string) {
	if !plainRaw(a) && !plainRaw(b) {
		t.Tracker.DirMoved(a, b)
	}
}
func (t encryptedOnly) Removed(p string) {
	if !plainRaw(p) {
		t.Tracker.Removed(p)
	}
}
func (t encryptedOnly) Purged(p string) {
	if !plainRaw(p) {
		t.Tracker.Purged(p)
	}
}
func (t encryptedOnly) Restored(from, to string, h []byte, n int64) error {
	if plainRaw(from) || plainRaw(to) {
		return nil
	}
	return t.Tracker.Restored(from, to, h, n)
}
func (t encryptedOnly) CheckTrashed(from string, h []byte, n int64) error {
	if plainRaw(from) {
		return nil
	}
	return t.Tracker.CheckTrashed(from, h, n)
}
func (t encryptedOnly) CheckOpen(ctx context.Context, p string, h []byte, n int64) error {
	if plainRaw(p) {
		return nil
	}
	return t.Tracker.CheckOpen(ctx, p, h, n)
}

// decrypt undoes the encryption of a file's bytes, if it has one.
func (n *names) decrypt(raw string, rc io.ReadCloser) (io.ReadCloser, error) {
	if plainRaw(raw) {
		return rc, nil
	}
	return n.c.DecryptData(rc)
}

// encLeaf encrypts a new last name for something next to raw.
func (n *names) encLeaf(raw, name string, dir bool) string {
	switch {
	case plainRaw(raw):
		return name
	case dir:
		return n.c.EncryptDirName(name)
	}
	return n.c.EncryptFileName(name)
}

func (n *names) decLeaf(raw string, dir bool) (string, error) {
	leaf := path.Base(raw)
	switch {
	case plainRaw(raw):
		return leaf, nil
	case dir:
		return n.c.DecryptDirName(leaf)
	}
	return n.c.DecryptFileName(leaf)
}

// PlainID is the ID the provider gives PlainFolder, "" if it has none.
func (s *Stack) PlainID(ctx context.Context) string {
	s.plainMu.Lock()
	defer s.plainMu.Unlock()
	if s.plainID == "" {
		if entries, err := s.Gate.List(ctx, ""); err == nil {
			for _, e := range entries {
				if d, ok := e.(fs.Directory); ok && d.Remote() == PlainFolder {
					s.plainID = d.ID()
				}
			}
		}
	}
	return s.plainID
}
