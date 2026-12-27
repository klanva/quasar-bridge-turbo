package netproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildTrojanHeaderDomain(t *testing.T) {
	sum := sha256.Sum224([]byte("secret"))
	passHash := []byte(hex.EncodeToString(sum[:]))
	hdr, err := buildTrojanHeader(passHash, "api.openai.com:443")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantPrefix := append(append([]byte{}, passHash...), '\r', '\n', 0x01, 0x03, byte(len("api.openai.com")))
	want := append(wantPrefix, []byte("api.openai.com")...)
	want = append(want, 0x01, 0xbb, '\r', '\n')
	if !bytes.Equal(hdr, want) {
		t.Fatalf("header mismatch:\ngot:  %x\nwant: %x", hdr, want)
	}
}

func TestBuildTrojanHeaderIPv4(t *testing.T) {
	sum := sha256.Sum224([]byte("secret"))
	passHash := []byte(hex.EncodeToString(sum[:]))
	hdr, err := buildTrojanHeader(passHash, "1.2.3.4:80")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hdr) != 56+2+1+1+4+2+2 {
		t.Fatalf("unexpected header len: %d", len(hdr))
	}
	if hdr[58] != 0x01 || hdr[59] != 0x01 || hdr[60] != 1 || hdr[63] != 4 {
		t.Fatalf("unexpected ipv4 encoding: %x", hdr[58:])
	}
}

func TestStartPrewarmerSingleWarmupAndHealth(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	hc := NewHTTPClient(Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	StartPrewarmer(ctx, hc, srv.URL)

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if hits.Load() > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 startup warmup probe, got %d", hits.Load())
	}
	h := GlobalTunnelHealth()
	if !h.OK || h.Status != http.StatusUnauthorized || h.LastOK.IsZero() {
		t.Fatalf("unexpected tunnel health: %+v", h)
	}
}

func TestWarmOnWakeSkipsWhenFreshAndWarmsWhenIdle(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hc := NewHTTPClient(Config{})
	// Fresh activity: WarmOnWake must be a no-op.
	lastActivityNS.Store(time.Now().UnixNano())
	WarmOnWake(t.Context(), hc, srv.URL, 4*time.Minute)
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("expected 0 wake warmups when fresh, got %d", hits.Load())
	}

	// Stale activity (>4m ago): WarmOnWake must issue exactly 1 warmup.
	lastActivityNS.Store(time.Now().Add(-5 * time.Minute).UnixNano())
	WarmOnWake(t.Context(), hc, srv.URL, 4*time.Minute)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hits.Load() > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 wake warmup when idle, got %d", hits.Load())
	}
}
