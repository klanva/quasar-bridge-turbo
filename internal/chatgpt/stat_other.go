//go:build !linux

package chatgpt

import (
	"os"
	"time"
)

func statPrivate(path string) (modTime time.Time, size int64, ok bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return time.Time{}, 0, false
	}
	return info.ModTime(), info.Size(), true
}
