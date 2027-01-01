//go:build !unix

package plugins

import (
	"errors"
	"net"
	"os"
	"os/exec"
)

func statfsAvailable(string) (int64, bool) {
	return 0, false
}

func platformSocket(*exec.Cmd) (net.Conn, *os.File, error) {
	return nil, nil, errors.New("platform adapters require Unix")
}

func configurePluginProc(*exec.Cmd) {}

func killPluginProc(p *os.Process) {
	if p != nil {
		_ = p.Kill()
	}
}
