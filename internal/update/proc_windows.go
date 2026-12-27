//go:build windows

package update

import "os/exec"

func detachProcess(cmd *exec.Cmd) {}
