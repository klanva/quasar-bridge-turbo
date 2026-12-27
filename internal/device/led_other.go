//go:build !linux

package device

import (
	"errors"
	"time"
)

func RingAvailable() bool { return false }

func FlashRing(_, _, _ uint8, _ time.Duration) error {
	return errors.New("Mini 2 RGB ring requires Linux")
}

func SetRingScale(_ uint8) error {
	return errors.New("Mini 2 RGB ring requires Linux")
}
