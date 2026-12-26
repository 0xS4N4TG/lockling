// Package fp is the engine side of Sealdrive's File Provider extension.
// It gives every file and folder a stable ID,
// keeps a journal of changes the extension can follow with a sync anchor,
// and serves the /fp/* HTTP API.
package fp

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// RootID is the identifier of the drive's top folder. The extension maps
// it to NSFileProviderItemIdentifier.rootContainer.
const RootID = "root"

// TrashID is the identifier of the Drive bin, shown as Finder's Trash.
// The extension maps it to NSFileProviderItemIdentifier.trashContainer.
const TrashID = "trash"

// Record is one file or folder as the item store knows it.
type Record struct {
	ID      string    `json:"id"`
	Parent  string    `json:"parent"`
	Name    string    `json:"name"`
	Path    string    `json:"path"` // decrypted path inside the drive, "" for the root
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	DriveID string    `json:"driveId,omitempty"` // ID of the encrypted object in Drive, when the backend has IDs
	MD5     string    `json:"md5,omitempty"`     // MD5 of the encrypted object, when Drive gives it
	Gen     uint64    `json:"gen"`               // bumped when the content changes
	Pinned  bool      `json:"pinned,omitempty"`  // Keep Downloaded
	Trashed time.Time `json:"trashed,omitempty"` // when it went to the Drive bin (items under TrashID)
	Origin  string    `json:"origin,omitempty"`  // path it had before it went to the bin
	// Tag names the version in the cloud that this record describes (see
	// queue.TagOf). An edit of it replaces that version and no other.
	Tag string `json:"tag,omitempty"`
	// Unsent: the cloud isn't proven to have this content. It is kept here
	// and not only worked out from the upload queue, so that losing the
	// queue can't make the file look deleted: Finder still has its copy.
	Unsent bool `json:"unsent,omitempty"`
	// InQueue: the upload queue has it, maybe only until the rest of its
	// folder is in the cloud.
	InQueue bool `json:"inQueue,omitempty"`
	// From names the version of the file on this Mac that this is a backup
	// of, and the content here that came from it (see CopyOriginal).
	From string `json:"from,omitempty"`
	// Kept is when the version before this one was last put in the bin.
	Kept           time.Time `json:"kept,omitzero"`
	ContentVersion string    `json:"contentVersion"`
	MetaVersion    string    `json:"metadataVersion"`
}

// Change is one entry in the change journal.
type Change struct {
	Seq     uint64 `json:"seq"`
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

var (
	bItems   = []byte("items")   // id → Record
	bPaths   = []byte("paths")   // path → id
	bDrive   = []byte("drive")   // drive ID → id
	bKids    = []byte("kids")    // parent id → (name → id)
	bJournal = []byte("journal") // seq → Change
	bMeta    = []byte("meta")

	kEpoch  = []byte("epoch")
	kSeq    = []byte("seq")
	kOldest = []byte("oldest") // lowest seq still in the journal
)

// MaxJournal is how many changes are kept. An anchor older than that is
// expired and the system enumerates again.
var MaxJournal = 100_000

// ErrNoSuchItem means the ID isn't (or is no longer) in the drive.
var ErrNoSuchItem = errors.New("no such item")

// ErrAnchorExpired means the sync anchor came from another epoch or is
// older than the journal.
var ErrAnchorExpired = errors.New("sync anchor expired")

// Store is the on-disk item store for one vault.
type Store struct {
	db    *bolt.DB
	epoch string
}

// OpenStore opens or creates the store at path.
func OpenStore(path string) (*Store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open item store: %w", err)
	}
	s := &Store{db: db}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bItems, bPaths, bDrive, bKids, bJournal, bMeta} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bMeta)
		if e := meta.Get(kEpoch); e != nil {
			s.epoch = string(e)
		} else {
			s.epoch = newID()[:8]
			if err := meta.Put(kEpoch, []byte(s.epoch)); err != nil {
				return err
			}
			if err := meta.Put(kOldest, u64(1)); err != nil {
				return err
			}
		}
		if tx.Bucket(bItems).Get([]byte(RootID)) == nil {
			if err := putRecord(tx, &Record{ID: RootID, Parent: RootID, Dir: true, ContentVersion: "d", MetaVersion: "root"}, ""); err != nil {
				return err
			}
		}
		if tx.Bucket(bItems).Get([]byte(TrashID)) == nil {
			return putRecord(tx, &Record{ID: TrashID, Parent: TrashID, Dir: true, ContentVersion: "d", MetaVersion: "trash"}, "")
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the store.
func (s *Store) Close() error { return s.db.Close() }

// Epoch identifies this store's journal. It changes only when the store
// is created anew.
func (s *Store) Epoch() string { return s.epoch }

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func u64(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func getU64(b []byte) uint64 {
	if len(b) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}

// Get returns one record.
func (s *Store) Get(id string) (*Record, error) {
	var r *Record
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		r, err = getRecord(tx, id)
		return err
	})
	return r, err
}

// ByPath returns the record at a decrypted path ("" is the root).
func (s *Store) ByPath(p string) (*Record, error) {
	var r *Record
	err := s.db.View(func(tx *bolt.Tx) error {
		id := tx.Bucket(bPaths).Get([]byte(p))
		if id == nil {
			if p == "" {
				id = []byte(RootID)
			} else {
				return ErrNoSuchItem
			}
		}
		var err error
		r, err = getRecord(tx, string(id))
		return err
	})
	return r, err
}

func getRecord(tx *bolt.Tx, id string) (*Record, error) {
	b := tx.Bucket(bItems).Get([]byte(id))
	if b == nil {
		return nil, ErrNoSuchItem
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// putRecord writes r and its indexes. oldPath is the path the record had
// before ("" for a new record or the root).
func putRecord(tx *bolt.Tx, r *Record, oldPath string) error {
	if r.ID != RootID && r.ID != TrashID {
		r.setVersions(string(tx.Bucket(bMeta).Get(kEpoch)))
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := tx.Bucket(bItems).Put([]byte(r.ID), b); err != nil {
		return err
	}
	if r.ID == RootID || r.ID == TrashID {
		return nil
	}
	paths := tx.Bucket(bPaths)
	if oldPath != "" && oldPath != r.Path {
		if id := paths.Get([]byte(oldPath)); string(id) == r.ID {
			if err := paths.Delete([]byte(oldPath)); err != nil {
				return err
			}
		}
	}
	if r.Parent != TrashID {
		if err := paths.Put([]byte(r.Path), []byte(r.ID)); err != nil {
			return err
		}
	}
	if r.DriveID != "" {
		if err := tx.Bucket(bDrive).Put([]byte(r.DriveID), []byte(r.ID)); err != nil {
			return err
		}
	}
	kids, err := tx.Bucket(bKids).CreateBucketIfNotExists([]byte(r.Parent))
	if err != nil {
		return err
	}
	return kids.Put(kidKey(r), []byte(r.ID))
}

// kidKey is a record's key among its folder's children: its name, which
// is unique in a folder. The bin can hold the same name twice, so there
// the ID is added.
func kidKey(r *Record) []byte {
	if r.Parent == TrashID {
		return []byte(r.Name + "\x00" + r.ID)
	}
	return []byte(r.Name)
}

// unlink removes r from its parent's children and from the path index,
// leaving the record itself.
func unlink(tx *bolt.Tx, r *Record) error {
	if kids := tx.Bucket(bKids).Bucket([]byte(r.Parent)); kids != nil {
		if id := kids.Get(kidKey(r)); string(id) == r.ID {
			if err := kids.Delete(kidKey(r)); err != nil {
				return err
			}
		}
	}
	if r.Parent == TrashID {
		return nil
	}
	if id := tx.Bucket(bPaths).Get([]byte(r.Path)); string(id) == r.ID {
		return tx.Bucket(bPaths).Delete([]byte(r.Path))
	}
	return nil
}

// remove deletes r and everything under it, journalling each deletion.
func remove(tx *bolt.Tx, r *Record) error {
	if r.ID == RootID || r.ID == TrashID {
		return errors.New("can't remove the root or the bin")
	}
	if r.Dir {
		for _, id := range childIDs(tx, r.ID) {
			c, err := getRecord(tx, id)
			if err != nil {
				continue
			}
			if err := remove(tx, c); err != nil {
				return err
			}
		}
		_ = tx.Bucket(bKids).DeleteBucket([]byte(r.ID))
	}
	if err := unlink(tx, r); err != nil {
		return err
	}
	if r.DriveID != "" {
		if id := tx.Bucket(bDrive).Get([]byte(r.DriveID)); string(id) == r.ID {
			if err := tx.Bucket(bDrive).Delete([]byte(r.DriveID)); err != nil {
				return err
			}
		}
	}
	if err := tx.Bucket(bItems).Delete([]byte(r.ID)); err != nil {
		return err
	}
	return journal(tx, r.ID, true)
}

func childIDs(tx *bolt.Tx, parent string) []string {
	kids := tx.Bucket(bKids).Bucket([]byte(parent))
	if kids == nil {
		return nil
	}
	var ids []string
	_ = kids.ForEach(func(_, v []byte) error {
		ids = append(ids, string(v))
		return nil
	})
	return ids
}

// repath updates the stored path of everything under dir after dir moved.
func repath(tx *bolt.Tx, dir *Record) error {
	for _, id := range childIDs(tx, dir.ID) {
		c, err := getRecord(tx, id)
		if err != nil {
			continue
		}
		old := c.Path
		c.Path = join(dir.Path, c.Name)
		if err := putRecord(tx, c, old); err != nil {
			return err
		}
		if c.Dir {
			if err := repath(tx, c); err != nil {
				return err
			}
		}
	}
	return nil
}

// journal appends a change and trims the journal to MaxJournal entries.
func journal(tx *bolt.Tx, id string, deleted bool) error {
	meta := tx.Bucket(bMeta)
	seq := getU64(meta.Get(kSeq)) + 1
	if err := meta.Put(kSeq, u64(seq)); err != nil {
		return err
	}
	b, _ := json.Marshal(Change{Seq: seq, ID: id, Deleted: deleted})
	j := tx.Bucket(bJournal)
	if err := j.Put(u64(seq), b); err != nil {
		return err
	}
	oldest := getU64(meta.Get(kOldest))
	if oldest == 0 {
		oldest = 1
	}
	for seq-oldest+1 > uint64(MaxJournal) {
		if err := j.Delete(u64(oldest)); err != nil {
			return err
		}
		oldest++
	}
	return meta.Put(kOldest, u64(oldest))
}

// Anchor is the current sync anchor: the epoch and the last sequence
// number, as "epoch.seq".
func (s *Store) Anchor() string {
	var seq uint64
	_ = s.db.View(func(tx *bolt.Tx) error {
		seq = getU64(tx.Bucket(bMeta).Get(kSeq))
		return nil
	})
	return s.epoch + "." + strconv.FormatUint(seq, 10)
}

// ChangesSince returns up to limit changes after anchor, each item at most
// once (its latest state), the anchor to ask from next and whether more
// changes are waiting.
func (s *Store) ChangesSince(anchor string, limit int) (updated []*Record, deleted []string, next string, more bool, err error) {
	ep, seqStr, ok := strings.Cut(anchor, ".")
	if !ok || ep != s.epoch {
		return nil, nil, "", false, ErrAnchorExpired
	}
	from, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil {
		return nil, nil, "", false, ErrAnchorExpired
	}
	err = s.db.View(func(tx *bolt.Tx) error {
		meta := tx.Bucket(bMeta)
		last := getU64(meta.Get(kSeq))
		oldest := getU64(meta.Get(kOldest))
		if from > last || (from+1 < oldest && from < last) {
			return ErrAnchorExpired
		}
		c := tx.Bucket(bJournal).Cursor()
		seen := map[string]bool{}
		n := 0
		end := from
		for k, v := c.Seek(u64(from + 1)); k != nil; k, v = c.Next() {
			if n >= limit {
				more = true
				break
			}
			var ch Change
			if err := json.Unmarshal(v, &ch); err != nil {
				return err
			}
			end = ch.Seq
			n++
			if seen[ch.ID] {
				continue
			}
			seen[ch.ID] = true
			// Report the item as it is now, whatever the journal entry says.
			if r, err := getRecord(tx, ch.ID); err == nil {
				updated = append(updated, r)
			} else {
				deleted = append(deleted, ch.ID)
			}
		}
		next = s.epoch + "." + strconv.FormatUint(end, 10)
		return nil
	})
	if err != nil {
		return nil, nil, "", false, err
	}
	// A later entry for an item reported earlier in this page is already
	// covered, but an item updated earlier and deleted later must show as
	// deleted only, which getRecord above takes care of.
	return updated, deleted, next, more, nil
}

// Children returns up to limit children of a folder, sorted by name,
// starting after the name in page ("" for the first page), and the page
// token for the rest ("" when done).
func (s *Store) Children(parent, page string, limit int) ([]*Record, string, error) {
	var out []*Record
	next := ""
	err := s.db.View(func(tx *bolt.Tx) error {
		p, err := getRecord(tx, parent)
		if err != nil {
			return err
		}
		if !p.Dir {
			return fmt.Errorf("%s is not a folder", p.Name)
		}
		kids := tx.Bucket(bKids).Bucket([]byte(parent))
		if kids == nil {
			return nil
		}
		c := kids.Cursor()
		var k, v []byte
		if page == "" {
			k, v = c.First()
		} else {
			k, v = c.Seek([]byte(page))
			if k != nil && bytes.Equal(k, []byte(page)) {
				k, v = c.Next()
			}
		}
		for ; k != nil; k, v = c.Next() {
			if len(out) == limit {
				next = string(kidKey(out[len(out)-1]))
				break
			}
			r, err := getRecord(tx, string(v))
			if err != nil {
				continue
			}
			out = append(out, r)
		}
		return nil
	})
	return out, next, err
}

// setVersions derives the versions the system compares. The content
// version changes only when Gen does; the metadata version also covers
// the name, the folder, Keep Downloaded and the bin.
func (r *Record) setVersions(epoch string) {
	if r.Dir {
		r.ContentVersion = "d"
	} else {
		r.ContentVersion = epoch + "-" + strconv.FormatUint(r.Gen, 10)
	}
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%d\x00%d", r.Name, r.Parent, r.ContentVersion, r.Pinned, r.Trashed.Unix(), r.ModTime.Unix())))
	r.MetaVersion = hex.EncodeToString(h[:8])
}

// Item is a record as the extension sees it.
type Item struct {
	ID              string     `json:"id"`
	Parent          string     `json:"parent"`
	Name            string     `json:"name"`
	Dir             bool       `json:"dir"`
	Size            int64      `json:"size"`
	ModTime         time.Time  `json:"modTime"`
	ContentVersion  string     `json:"contentVersion"`
	MetadataVersion string     `json:"metadataVersion"`
	Pinned          bool       `json:"pinned"`
	Trashed         *time.Time `json:"trashed,omitempty"`
	NoTrash         bool       `json:"noTrash,omitempty"`
	// Fixed: it can't be renamed, moved or deleted.
	Fixed bool `json:"fixed,omitempty"`
	// ReadOnly: it can be read and deleted, but not changed.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Waiting: it, or another file of its top-level folder, isn't in the
	// cloud yet. macOS keeps its own copy meanwhile.
	Waiting bool `json:"waiting,omitempty"`
}

// Item returns the record as the extension sees it.
func (r *Record) Item() Item {
	it := Item{ID: r.ID, Parent: r.Parent, Name: r.Name, Dir: r.Dir, Size: r.Size, ModTime: r.ModTime,
		ContentVersion: r.ContentVersion, MetadataVersion: r.MetaVersion, Pinned: r.Pinned}
	if !r.Trashed.IsZero() {
		t := r.Trashed
		it.Trashed = &t
	}
	return it
}

// All returns up to limit items of the whole drive (bin included, root
// and bin themselves left out) in ID order, starting after page, and the
// page token for the rest. It backs the working set.
func (s *Store) All(page string, limit int) ([]*Record, string, error) {
	var out []*Record
	next := ""
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bItems).Cursor()
		var k, v []byte
		if page == "" {
			k, v = c.First()
		} else {
			k, v = c.Seek([]byte(page))
			if k != nil && string(k) == page {
				k, v = c.Next()
			}
		}
		for ; k != nil; k, v = c.Next() {
			id := string(k)
			if id == RootID || id == TrashID {
				continue
			}
			if len(out) == limit {
				next = out[len(out)-1].ID
				break
			}
			var r Record
			if err := json.Unmarshal(v, &r); err != nil {
				return err
			}
			out = append(out, &r)
		}
		return nil
	})
	return out, next, err
}

// Each calls fn with every item in the drive (not the bin, the root or
// the bin itself) until fn returns false. It is one read of the local
// store: no network.
func (s *Store) Each(fn func(r *Record) bool) error {
	return s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bItems).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var r Record
			if err := json.Unmarshal(v, &r); err != nil {
				return err
			}
			if r.ID == RootID || r.ID == TrashID || r.Parent == TrashID {
				continue
			}
			if !fn(&r) {
				return nil
			}
		}
		return nil
	})
}

// ByDriveID returns the record for a Drive object ID.
func (s *Store) ByDriveID(driveID string) (*Record, error) {
	var r *Record
	err := s.db.View(func(tx *bolt.Tx) error {
		id := tx.Bucket(bDrive).Get([]byte(driveID))
		if id == nil {
			return ErrNoSuchItem
		}
		var err error
		r, err = getRecord(tx, string(id))
		return err
	})
	return r, err
}

// Pinned returns the IDs of every item marked Keep Downloaded.
func (s *Store) Pinned() ([]*Record, error) {
	var out []*Record
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bItems).ForEach(func(_, v []byte) error {
			var r Record
			if err := json.Unmarshal(v, &r); err != nil {
				return err
			}
			if r.Pinned {
				out = append(out, &r)
			}
			return nil
		})
	})
	return out, err
}

func join(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}
