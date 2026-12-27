//go:build windows

package update

import (
	"os"
	"os/exec"
	"path/filepath"
)

func detachProcess(cmd *exec.Cmd) {}

// Publish a new private log without truncating an existing link or device.
// Windows cannot rename an open file handle, so close, replace, and reopen.
func openOperationLog(state, name string) (*os.File, error) {
	f, err := os.CreateTemp(state, ".operation-*.log")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	dst := filepath.Join(state, name)
	if info, err := os.Lstat(dst); err == nil && info.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(dst)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	return os.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0600)
}
