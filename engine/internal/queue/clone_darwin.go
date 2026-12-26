package queue

import (
	"os"

	"golang.org/x/sys/unix"
)

// clone makes to a copy of from that shares its disk space (APFS). A clone is
// as locked or read-only as its original, and the queue has to delete it.
func clone(from, to string) error {
	if err := unix.Clonefile(from, to, unix.CLONE_NOFOLLOW); err != nil {
		return err
	}
	if err := unix.Chflags(to, 0); err != nil {
		return err
	}
	return os.Chmod(to, 0o600)
}
