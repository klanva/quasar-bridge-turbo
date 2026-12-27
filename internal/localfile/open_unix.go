//go:build !windows

package localfile

import (
	"os"
	"syscall"
)

func openLocalFile(path string, links Symlinks) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NONBLOCK
	if links == NoFollow {
		flags |= syscall.O_NOFOLLOW
	}
	return os.OpenFile(path, flags, 0)
}
