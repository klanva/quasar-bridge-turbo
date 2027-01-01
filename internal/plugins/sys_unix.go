//go:build unix

package plugins

import (
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func statfsAvailable(path string) (int64, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true
}

// Don't let unrelated children inherit either end between socketpair and
// CloseOnExec. The child gets only its own descriptor through ExtraFiles.
func platformSocket(cmd *exec.Cmd) (net.Conn, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	parent := os.NewFile(uintptr(fds[0]), "host")
	defer parent.Close()
	peer := os.NewFile(uintptr(fds[1]), "platform")
	conn, err := net.FileConn(parent)
	if err != nil {
		peer.Close()
		return nil, nil, err
	}
	cmd.Env = append(cmd.Env, v1.EnvFD+"="+strconv.Itoa(3+len(cmd.ExtraFiles)))
	cmd.ExtraFiles = append(cmd.ExtraFiles, peer)
	return conn, peer, nil
}

func configurePluginProc(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killPluginProc(p *os.Process) {
	if p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	}
}
