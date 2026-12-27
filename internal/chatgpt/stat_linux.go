//go:build linux

package chatgpt

import (
	"syscall"
	"time"
)

// statPrivate checks that path is a regular owner-only (0600) file without
// allocating an os.FileInfo on Linux.
func statPrivate(path string) (modTime time.Time, size int64, ok bool) {
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		return time.Time{}, 0, false
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0077 != 0 {
		return time.Time{}, 0, false
	}
	return time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec)), st.Size, true
}
