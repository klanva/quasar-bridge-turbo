//go:build linux

package device

import (
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const mini2RingPrefix = "/sys/class/leds/mini2:"

var (
	ringColors = [3]string{"red", "green", "blue"}
	zeroNewline = []byte("0\n")

	ringAvailableOnce = sync.OnceValue(func() bool {
		_, err := os.Stat(mini2RingPrefix + "red:ring1/brightness")
		return err == nil
	})

	flashActive atomic.Bool
	ledMu       sync.Mutex
	ledState    = newRingSysfs(mini2RingPrefix)
)

type ringSysfs struct {
	brightnessPaths [18]string
	scalePaths      [18]string
	brightnessFDs   [18]int
	scaleFDs        [18]int
}

func newRingSysfs(prefix string) *ringSysfs {
	s := &ringSysfs{}
	idx := 0
	for _, c := range ringColors {
		for seg := 1; seg <= 6; seg++ {
			segChar := string(rune('0' + seg))
			base := prefix + c + ":ring" + segChar
			s.brightnessPaths[idx] = base + "/brightness"
			s.scalePaths[idx] = base + "/brightness_scale"
			s.brightnessFDs[idx] = -1
			s.scaleFDs[idx] = -1
			idx++
		}
	}
	return s
}

func (s *ringSysfs) closeAllLocked() {
	for i := range s.brightnessFDs {
		if s.brightnessFDs[i] >= 0 {
			_ = syscall.Close(s.brightnessFDs[i])
			s.brightnessFDs[i] = -1
		}
		if s.scaleFDs[i] >= 0 {
			_ = syscall.Close(s.scaleFDs[i])
			s.scaleFDs[i] = -1
		}
	}
}

func parseSysfsInt(b []byte) (int, bool) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	if i >= len(b) {
		return 0, false
	}
	neg := false
	if b[i] == '-' {
		neg = true
		i++
	}
	if i >= len(b) || b[i] < '0' || b[i] > '9' {
		return 0, false
	}
	v := 0
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		v = v*10 + int(b[i]-'0')
		i++
	}
	if neg {
		v = -v
	}
	return v, true
}

func (s *ringSysfs) openFDLocked(fds *[18]int, paths *[18]string, flags int, i int) (int, error) {
	if fds[i] >= 0 {
		return fds[i], nil
	}
	fd, err := syscall.Open(paths[i], flags|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	fds[i] = fd
	return fd, nil
}

func (s *ringSysfs) readBrightnessLocked(i int) (int, error) {
	var buf [16]byte
	for attempt := range 2 {
		fd, err := s.openFDLocked(&s.brightnessFDs, &s.brightnessPaths, syscall.O_RDWR, i)
		if err != nil {
			return -1, err
		}
		n, err := syscall.Pread(fd, buf[:], 0)
		if err == nil {
			v, ok := parseSysfsInt(buf[:n])
			if !ok {
				return -1, strconv.ErrSyntax
			}
			return v, nil
		}
		_ = syscall.Close(fd)
		s.brightnessFDs[i] = -1
		if attempt == 1 {
			return -1, err
		}
	}
	return -1, syscall.EIO
}

func (s *ringSysfs) writeBrightnessLocked(i int, data []byte) error {
	for attempt := range 2 {
		fd, err := s.openFDLocked(&s.brightnessFDs, &s.brightnessPaths, syscall.O_RDWR, i)
		if err != nil {
			return err
		}
		_, err = syscall.Pwrite(fd, data, 0)
		if err == nil {
			return nil
		}
		_ = syscall.Close(fd)
		s.brightnessFDs[i] = -1
		if attempt == 1 {
			return err
		}
	}
	return syscall.EIO
}

func (s *ringSysfs) writeScaleLocked(i int, data []byte) error {
	for attempt := range 2 {
		fd, err := s.openFDLocked(&s.scaleFDs, &s.scalePaths, syscall.O_WRONLY, i)
		if err != nil {
			return err
		}
		_, err = syscall.Pwrite(fd, data, 0)
		if err == nil {
			return nil
		}
		_ = syscall.Close(fd)
		s.scaleFDs[i] = -1
		if attempt == 1 {
			return err
		}
	}
	return syscall.EIO
}

// RingAvailable reports whether Mini 2 RGB ring sysfs nodes exist on this host.
func RingAvailable() bool {
	return ringAvailableOnce()
}

// FlashRing cooperatively pulses the 6-LED RGB ring only when Alice/platformd is idle
// (all 18 channels currently 0). If maind modifies any LED during the pulse, ownership
// is yielded immediately without overwriting Alice's animation.
func FlashRing(r, g, b uint8, duration time.Duration) error {
	if !RingAvailable() {
		return errors.New("Mini 2 RGB ring sysfs unavailable")
	}
	return flashRingOn(ledState, r, g, b, duration)
}

func flashRingOn(s *ringSysfs, r, g, b uint8, duration time.Duration) error {
	if r|g|b == 0 {
		return nil
	}
	if !flashActive.CompareAndSwap(false, true) {
		return nil // Coalesce overlapping bursts instead of piling up goroutines.
	}
	defer flashActive.Store(false)

	if duration <= 0 {
		duration = 280 * time.Millisecond
	}
	if duration > 3*time.Second {
		duration = 3 * time.Second
	}

	var vals [18]uint8
	for seg := range 6 {
		vals[seg] = r
		vals[6+seg] = g
		vals[12+seg] = b
	}
	var rBuf, gBuf, bBuf [8]byte
	var colorData [3][]byte
	colorData[0] = append(strconv.AppendUint(rBuf[:0], uint64(r), 10), '\n')
	colorData[1] = append(strconv.AppendUint(gBuf[:0], uint64(g), 10), '\n')
	colorData[2] = append(strconv.AppendUint(bBuf[:0], uint64(b), 10), '\n')

	if !ledMu.TryLock() {
		return nil
	}
	for i := range 18 {
		v, err := s.readBrightnessLocked(i)
		if err != nil || v != 0 {
			ledMu.Unlock()
			return nil // Ring busy with Alice or unreadable; yield safely.
		}
	}
	for i := range 18 {
		if vals[i] != 0 {
			_ = s.writeBrightnessLocked(i, colorData[i/6])
		}
	}
	// Release ledMu during sleep so SetRingScale is never blocked by a 3s flash.
	ledMu.Unlock()

	time.Sleep(duration)

	ledMu.Lock()
	defer ledMu.Unlock()
	// Verify we still own every channel before restoring to 0.
	for i := range 18 {
		v, err := s.readBrightnessLocked(i)
		if err != nil || v != int(vals[i]) {
			return nil // Native renderer took over; leave its frame untouched.
		}
	}
	for i := range 18 {
		if vals[i] != 0 {
			_ = s.writeBrightnessLocked(i, zeroNewline)
		}
	}
	return nil
}

// SetRingScale adjusts global ring brightness scale (1..255) for night dimming
// without interfering with native animations.
func SetRingScale(scale uint8) error {
	if !RingAvailable() {
		return errors.New("Mini 2 RGB ring sysfs unavailable")
	}
	return setRingScaleOn(ledState, scale)
}

func setRingScaleOn(s *ringSysfs, scale uint8) error {
	if scale == 0 {
		scale = 1
	}
	var buf [12]byte
	val := append(strconv.AppendUint(append(buf[:0], "255;"...), uint64(scale), 10), '\n')

	ledMu.Lock()
	defer ledMu.Unlock()
	for i := range 18 {
		if err := s.writeScaleLocked(i, val); err != nil {
			return err
		}
	}
	return nil
}
