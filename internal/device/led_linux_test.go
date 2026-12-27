//go:build linux

package device

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupFakeRingSysfs(tb testing.TB) *ringSysfs {
	tb.Helper()
	dir := tb.TempDir()
	prefix := filepath.Join(dir, "mini2:")
	s := newRingSysfs(prefix)
	for i := range 18 {
		if err := os.MkdirAll(filepath.Dir(s.brightnessPaths[i]), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(s.brightnessPaths[i], []byte("0\n"), 0o644); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(s.scalePaths[i], []byte("255;255\n"), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	tb.Cleanup(func() {
		ledMu.Lock()
		s.closeAllLocked()
		ledMu.Unlock()
	})
	return s
}

func TestFlashRingAndSetRingScale(t *testing.T) {
	s := setupFakeRingSysfs(t)
	if err := setRingScaleOn(s, 64); err != nil {
		t.Fatalf("setRingScaleOn: %v", err)
	}
	for i := range 18 {
		raw, err := os.ReadFile(s.scalePaths[i])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(raw), "255;64\n") {
			t.Fatalf("scale[%d] = %q, want prefix 255;64\\n", i, string(raw))
		}
	}
	if err := flashRingOn(s, 0, 128, 0, 5*time.Millisecond); err != nil {
		t.Fatalf("flashRingOn: %v", err)
	}
	for i := range 18 {
		raw, err := os.ReadFile(s.brightnessPaths[i])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(raw), "0\n") {
			t.Fatalf("brightness[%d] = %q, want prefix 0\\n", i, string(raw))
		}
	}
	// r|g|b == 0 must be a fast no-op.
	if err := flashRingOn(s, 0, 0, 0, 3*time.Second); err != nil {
		t.Fatalf("zero flashRingOn: %v", err)
	}
}

func BenchmarkSetRingScaleSysfs(b *testing.B) {
	s := setupFakeRingSysfs(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := setRingScaleOn(s, 128); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFlashRingSysfs(b *testing.B) {
	s := setupFakeRingSysfs(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := flashRingOn(s, 0, 200, 0, time.Nanosecond); err != nil {
			b.Fatal(err)
		}
	}
}
