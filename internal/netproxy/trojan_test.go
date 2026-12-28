package netproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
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
		if hits.Load() > 0 && GlobalTunnelHealth().OK {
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
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Fresh activity on this host: WarmOnWake must be a no-op.
	recordHostActivity(srvURL.Host, time.Now().UnixNano())
	WarmOnWake(t.Context(), hc, srv.URL, 4*time.Minute)
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("expected 0 wake warmups when fresh, got %d", hits.Load())
	}

	// Stale activity (>4m ago) on this host: WarmOnWake must issue exactly 1 warmup.
	recordHostActivity(srvURL.Host, time.Now().Add(-5*time.Minute).UnixNano())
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

func TestWarmOnWakePerHostActivityIsolation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Mark auth.openai.com fresh right now, while target host is stale.
	recordHostActivity("auth.openai.com", time.Now().UnixNano())
	recordHostActivity(srvURL.Host, time.Now().Add(-5*time.Minute).UnixNano())

	hc := NewHTTPClient(Config{})
	WarmOnWake(t.Context(), hc, srv.URL, 4*time.Minute)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hits.Load() > 0 && !wakeWarmActive.Load() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Fatalf("auth.openai.com activity suppressed warmup for %s: hits=%d", srvURL.Host, hits.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type evictTrackingRoundTripper struct {
	rt     func(*http.Request) (*http.Response, error)
	closed atomic.Int32
}

func (e *evictTrackingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return e.rt(r)
}

func (e *evictTrackingRoundTripper) CloseIdleConnections() {
	e.closed.Add(1)
}

func TestWarmOnWakeRetriesOnceOnTransportError(t *testing.T) {
	var attempts atomic.Int32
	rt := &evictTrackingRoundTripper{rt: func(r *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			return nil, errors.New("stale connection")
		}
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Proto:      "HTTP/2.0",
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	}}
	hc := &http.Client{Transport: rt}
	recordHostActivity("api.openai.com", time.Now().Add(-5*time.Minute).UnixNano())
	WarmOnWake(t.Context(), hc, "https://api.openai.com/v1/models", 10*time.Second)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if attempts.Load() >= 2 && !wakeWarmActive.Load() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 warmup attempts (initial + 1 retry), got %d", attempts.Load())
	}
	if rt.closed.Load() != 1 {
		t.Fatalf("expected CloseIdleConnections to be called once before retry, got %d", rt.closed.Load())
	}
	if h := GlobalTunnelHealth(); !h.OK || h.Status != http.StatusUnauthorized {
		t.Fatalf("unexpected tunnel health after retry: %+v", h)
	}
}

func TestWarmOnWakeColdDialNotKilledAndReusedDeadConnEvicted(t *testing.T) {
	t.Run("cold dial survives beyond 450ms", func(t *testing.T) {
		var attempts atomic.Int32
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
				tr.GotConn(httptrace.GotConnInfo{Reused: false})
			}
			timer := time.NewTimer(600 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-timer.C:
				return &http.Response{
					StatusCode: http.StatusOK,
					Proto:      "HTTP/2.0",
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
		})}
		recordHostActivity("cold.example.invalid", time.Now().Add(-5*time.Minute).UnixNano())
		WarmOnWake(t.Context(), hc, "https://cold.example.invalid/v1/models", 10*time.Second)

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if attempts.Load() > 0 && !wakeWarmActive.Load() {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if attempts.Load() != 1 {
			t.Fatalf("cold dial was aborted and retried: attempts=%d, want 1", attempts.Load())
		}
		if !GlobalTunnelHealth().OK {
			t.Fatalf("expected cold dial to succeed: %+v", GlobalTunnelHealth())
		}
	})

	t.Run("reused hung conn times out fast and evicts before retry", func(t *testing.T) {
		origReused := warmReusedTimeout
		warmReusedTimeout = 120 * time.Millisecond
		defer func() { warmReusedTimeout = origReused }()

		var attempts atomic.Int32
		rt := &evictTrackingRoundTripper{rt: func(r *http.Request) (*http.Response, error) {
			n := attempts.Add(1)
			if n == 1 {
				if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
					tr.GotConn(httptrace.GotConnInfo{Reused: true})
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Proto:      "HTTP/2.0",
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}}
		hc := &http.Client{Transport: rt}
		recordHostActivity("reused.example.invalid", time.Now().Add(-5*time.Minute).UnixNano())
		start := time.Now()
		WarmOnWake(t.Context(), hc, "https://reused.example.invalid/v1/models", 10*time.Second)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if attempts.Load() >= 2 && !wakeWarmActive.Load() {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if attempts.Load() != 2 || rt.closed.Load() != 1 {
			t.Fatalf("attempts=%d closed=%d, want 2 and 1", attempts.Load(), rt.closed.Load())
		}
		if time.Since(start) > time.Second {
			t.Fatalf("reused dead-conn probe took too long: %v", time.Since(start))
		}
	})
}

func TestCachingDialerStaleWhileRevalidateAndNoSameIPRedial(t *testing.T) {
	ln1, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln1.Addr().(*net.TCPAddr).Port)
	go func() {
		for {
			c, err := ln1.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	var lookups atomic.Int32
	var currentIP atomic.Value
	currentIP.Store(net.ParseIP("127.0.0.1"))
	origResolve := resolveIPv4
	resolveIPv4 = func(ctx context.Context, host string) ([]net.IP, error) {
		lookups.Add(1)
		return []net.IP{currentIP.Load().(net.IP)}, nil
	}
	defer func() { resolveIPv4 = origResolve }()

	// Very short soft TTL so we exercise stale-while-revalidate immediately.
	dial := NewCachingDialer(&net.Dialer{Timeout: 500 * time.Millisecond}, 40*time.Millisecond)
	target := net.JoinHostPort("cache-test.invalid", port)

	// 1. Cold lookup caches IP.
	c, err := dial(t.Context(), "tcp", target)
	if err != nil {
		t.Fatalf("cold dial failed: %v", err)
	}
	_ = c.Close()
	if lookups.Load() != 1 {
		t.Fatalf("lookups=%d, want 1", lookups.Load())
	}

	// 2. Wait past soft TTL (still well inside 1h hard TTL): dial returns cached IP
	// immediately and triggers a single background refresh.
	time.Sleep(60 * time.Millisecond)
	c, err = dial(t.Context(), "tcp", target)
	if err != nil {
		t.Fatalf("stale dial failed: %v", err)
	}
	_ = c.Close()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && lookups.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if lookups.Load() != 2 {
		t.Fatalf("expected async stale-while-revalidate lookup, got %d", lookups.Load())
	}

	// 3. Close listener so the cached IP fails: re-lookup returns the exact same IP,
	// so dial must NOT redial the same failing IP again.
	_ = ln1.Close()
	beforeLookups := lookups.Load()
	_, err = dial(t.Context(), "tcp", target)
	if err == nil {
		t.Fatal("expected dial error on closed listener")
	}
	if lookups.Load() != beforeLookups+1 {
		t.Fatalf("expected 1 DNS re-lookup on dial failure, got %d", lookups.Load()-beforeLookups)
	}
}

func TestTrojanDialerOuterTLSHandshakeTimeout(t *testing.T) {
	origTimeout := trojanOuterTLSTimeout
	trojanOuterTLSTimeout = 150 * time.Millisecond
	defer func() { trojanOuterTLSTimeout = origTimeout }()

	// TCP server that accepts and never responds to TLS ClientHello.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	defer func() {
		select {
		case c := <-accepted:
			_ = c.Close()
		default:
		}
	}()

	td := newTrojanDialer(Config{Addr: ln.Addr().String(), Password: "secret", SNI: "example.com", Insecure: true}, &net.Dialer{Timeout: time.Second})
	start := time.Now()
	_, err = td.DialContext(t.Context(), "tcp", "api.openai.com:443")
	if err == nil {
		t.Fatal("expected handshake timeout error")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("outer TLS handshake was not bounded: took %v", elapsed)
	}
}

func TestNewCachingDialerConnectsAndCaches(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	dial := NewCachingDialer(&net.Dialer{Timeout: 2 * time.Second}, time.Minute)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{ln.Addr().String(), net.JoinHostPort("localhost", port), net.JoinHostPort("localhost", port)} {
		c, err := dial(t.Context(), "tcp", target)
		if err != nil {
			t.Fatalf("dial %s: %v", target, err)
		}
		_ = c.Close()
	}
}

type nopNetConn struct{}

func (nopNetConn) Read(b []byte) (int, error)         { return 0, io.EOF }
func (nopNetConn) Write(b []byte) (int, error)        { return len(b), nil }
func (nopNetConn) Close() error                       { return nil }
func (nopNetConn) LocalAddr() net.Addr                { return nil }
func (nopNetConn) RemoteAddr() net.Addr               { return nil }
func (nopNetConn) SetDeadline(time.Time) error        { return nil }
func (nopNetConn) SetReadDeadline(time.Time) error    { return nil }
func (nopNetConn) SetWriteDeadline(time.Time) error   { return nil }

func BenchmarkTrojanConnWriteSteady(b *testing.B) {
	sum := sha256.Sum224([]byte("secret"))
	passHash := []byte(hex.EncodeToString(sum[:]))
	hdr, err := buildTrojanHeader(passHash, "api.openai.com:443")
	if err != nil {
		b.Fatal(err)
	}
	tc := &trojanConn{Conn: nopNetConn{}, header: hdr}
	if _, err := tc.Write([]byte("clienthello")); err != nil {
		b.Fatal(err)
	}
	frame := make([]byte, 512)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := tc.Write(frame); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTrojanConnFirstWrite(b *testing.B) {
	sum := sha256.Sum224([]byte("secret"))
	passHash := []byte(hex.EncodeToString(sum[:]))
	clientHello := make([]byte, 512)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		hdr, err := buildTrojanHeader(passHash, "api.openai.com:443")
		if err != nil {
			b.Fatal(err)
		}
		tc := &trojanConn{Conn: nopNetConn{}, header: hdr}
		if _, err := tc.Write(clientHello); err != nil {
			b.Fatal(err)
		}
	}
}
