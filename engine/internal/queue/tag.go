package queue

import (
	"context"
	"fmt"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// Unknown is the Base of a file whose cloud version couldn't be read.
const Unknown = "?"

// TagOf names the version of a file in the cloud: the checksum the provider
// gives for it, else its own name for the version, else size and time.
func TagOf(ctx context.Context, o fs.Object) string {
	raw := fs.UnWrapObject(o)
	if raw == nil {
		return Unknown
	}
	if t := raw.Fs().Hashes().GetOne(); t != hash.None {
		if sum, err := raw.Hash(ctx, t); err == nil && sum != "" {
			return t.String() + ":" + strings.ToLower(sum)
		}
	}
	if v, ok := raw.(interface{ ETag() string }); ok && v.ETag() != "" {
		return "etag:" + v.ETag()
	}
	return fmt.Sprintf("size:%d:%d", raw.Size(), raw.ModTime(ctx).Unix())
}

func kind(tag string) string {
	k, _, ok := strings.Cut(tag, ":")
	if !ok {
		return ""
	}
	return k
}

// Hashed says whether a tag is a checksum of the content, and not just a
// name for a version.
func Hashed(tag string) bool {
	k := kind(tag)
	return k != "" && k != "etag" && k != "size"
}

// Comparable says whether two tags can tell one version from another.
func Comparable(a, b string) bool { return kind(a) != "" && kind(a) == kind(b) }

// SameVersion says whether two tags name the same version. Times can come
// back rounded, so where there is nothing better only the sizes count.
func SameVersion(a, b string) bool {
	if !Comparable(a, b) {
		return false
	}
	if a == b {
		return true
	}
	if kind(a) != "size" {
		return false
	}
	as, bs := strings.Split(a, ":"), strings.Split(b, ":")
	return len(as) == 3 && len(bs) == 3 && as[1] == bs[1]
}
