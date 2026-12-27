//go:build linux

package device

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const mini2RingPrefix = "/sys/class/leds/mini2:"

var (
	ringColors = [3]string{"red", "green", "blue"}
	ledMu      sync.Mutex
)

// RingAvailable reports whether Mini 2 RGB ring sysfs nodes exist on this host.
func RingAvailable() bool {
	_, err := os.Stat(mini2RingPrefix + "red:ring1/brightness")
	return err == nil
}

func readSysfsInt(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return -1, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

func writeSysfs(path, value string) error {
	return os.WriteFile(path, []byte(value+"\n"), 0)
}

func ringPaths() [18]string {
	var paths [18]string
	idx := 0
	for _, c := range ringColors {
		for seg := 1; seg <= 6; seg++ {
			paths[idx] = fmt.Sprintf("%s%s:ring%d/brightness", mini2RingPrefix, c, seg)
			idx++
		}
	}
	return paths
}

// FlashRing cooperatively pulses the 6-LED RGB ring only when Alice/platformd is idle
// (all 18 channels currently 0). If maind modifies any LED during the pulse, ownership
// is yielded immediately without overwriting Alice's animation.
func FlashRing(r, g, b uint8, duration time.Duration) error {
	if !RingAvailable() {
		return errors.New("Mini 2 RGB ring sysfs unavailable")
	}
	if duration <= 0 {
		duration = 280 * time.Millisecond
	}
	if duration > 3*time.Second {
		duration = 3 * time.Second
	}
	ledMu.Lock()
	defer ledMu.Unlock()

	paths := ringPaths()
	for _, p := range paths {
		v, err := readSysfsInt(p)
		if err != nil || v != 0 {
			return nil // Ring busy with Alice or unreadable; yield safely.
		}
	}
	// Apply Mini 2 channel color values (R, G, B -> 6 segments each).
	vals := [18]uint8{}
	for seg := 0; seg < 6; seg++ {
		vals[seg] = r
		vals[6+seg] = g
		vals[12+seg] = b
	}
	for i, p := range paths {
		if vals[i] != 0 {
			_ = writeSysfs(p, strconv.Itoa(int(vals[i])))
		}
	}
	time.Sleep(duration)
	// Verify we still own every channel before restoring to 0.
	for i, p := range paths {
		v, err := readSysfsInt(p)
		if err != nil || v != int(vals[i]) {
			return nil // Native renderer took over; leave its frame untouched.
		}
	}
	for i, p := range paths {
		if vals[i] != 0 {
			_ = writeSysfs(p, "0")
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
	if scale == 0 {
		scale = 1
	}
	ledMu.Lock()
	defer ledMu.Unlock()
	val := fmt.Sprintf("255;%d", scale)
	for _, c := range ringColors {
		for seg := 1; seg <= 6; seg++ {
			p := fmt.Sprintf("%s%s:ring%d/brightness_scale", mini2RingPrefix, c, seg)
			if err := writeSysfs(p, val); err != nil {
				return err
			}
		}
	}
	return nil
}
