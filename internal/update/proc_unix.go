//go:build !windows

package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// Publish a new private log without truncating an existing link or device.
func openOperationLog(state, name string) (*os.File, error) {
	f, err := os.CreateTemp(state, ".operation-*.log")
	if err != nil {
		return nil, err
	}
	if err := os.Rename(f.Name(), filepath.Join(state, name)); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}
