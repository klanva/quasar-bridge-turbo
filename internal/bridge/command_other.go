//go:build !unix

package bridge

import "os/exec"

func configureCommandProcess(cmd *exec.Cmd) {
	_ = cmd
}

func commandTerminationSignal(sys any) (string, bool) {
	_ = sys
	return "", false
}
