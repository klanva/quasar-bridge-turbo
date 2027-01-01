//go:build linux || darwin

package chatgpt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func openPrivate(path string, create bool) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NOFOLLOW
	if create {
		flags = os.O_RDWR | os.O_CREATE | syscall.O_NOFOLLOW
	}
	// The operator selects this credential path; both callers verify the open descriptor.
	return os.OpenFile(path, flags|syscall.O_NONBLOCK, 0600) // nosemgrep: go_filesystem_rule-fileread
}

func (s *Store) lock(ctx context.Context) (func(), error) {
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ChatGPT credential lock: %w", ctx.Err())
	}
	path, err := s.filename()
	if err != nil {
		return nil, err
	}
	if os.MkdirAll(filepath.Dir(path), 0700) != nil {
		return nil, errors.New("cannot create ChatGPT credential directory")
	}
	unlockInProc, err := s.lockInProc(ctx, path)
	if err != nil {
		return nil, err
	}
	f, err := openPrivate(path+".lock", true)
	if err != nil {
		unlockInProc()
		return nil, errors.New("cannot open ChatGPT credential lock")
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm() != 0600 && f.Chmod(0600) != nil) {
		f.Close()
		unlockInProc()
		return nil, errors.New("cannot protect ChatGPT credential lock")
	}
	var timer *time.Timer
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if timer != nil {
				timer.Stop()
			}
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
				unlockInProc()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			if timer != nil {
				timer.Stop()
			}
			f.Close()
			unlockInProc()
			return nil, errors.New("cannot lock ChatGPT credentials")
		}
		if timer == nil {
			timer = time.NewTimer(5 * time.Millisecond)
		} else {
			timer.Reset(5 * time.Millisecond)
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			f.Close()
			unlockInProc()
			return nil, fmt.Errorf("ChatGPT credential lock: %w", ctx.Err())
		case <-timer.C:
		}
	}
}
