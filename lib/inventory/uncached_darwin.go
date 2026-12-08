package inventory

import (
	"os"

	"golang.org/x/sys/unix"
)

// uncached has reads of the file go straight to where it is kept, so a read of its start fetches that and no more. A Mac otherwise fetches a
// large part of a file on a share at its first read, which is most of the time a scan takes. When it cannot be set the file is read as usual.
func uncached(f *os.File) {
	_, _ = unix.FcntlInt(f.Fd(), unix.F_NOCACHE, 1)
}
