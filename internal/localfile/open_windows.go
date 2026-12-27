//go:build windows

package localfile

import (
	"errors"
	"os"
)

func openLocalFile(path string, links Symlinks) (*os.File, error) {
	if links == NoFollow {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("symlinks are not allowed")
		}
	}
	return os.Open(path)
}
