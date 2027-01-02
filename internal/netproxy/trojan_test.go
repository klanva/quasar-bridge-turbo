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

type closeOrderConn struct {
	nopNetConn
	inner       net.Conn
	deadlineSet atomic.Bool
	closed      atomic.Bool
	onClose     func()
}

func (c *closeOrderConn) NetConn() net.Conn { return c.inner }

func (c *closeOrderConn) SetDeadline(time.Time) error {
	c.deadlineSet.Store(true)
	return nil
}

func (c *closeOrderConn) Close() error {
	c.closed.Store(true)
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

func TestWarmOnWakeForceClosesReusedConnBeforeCancel(t *testing.T) {
	if warmReusedTimeout != 1800*time.Millisecond {
		t.Fatalf("warmReusedTimeout = %v, want 1800ms", warmReusedTimeout)
	}
	origReused := warmReusedTimeout
	warmReusedTimeout = 100 * time.Millisecond
	defer func() { warmReusedTimeout = origReused }()

	var attempts atomic.Int32
	var closedBeforeCancel atomic.Bool
	var innerClosedBeforeCancel atomic.Bool
	inner := &closeOrderConn{}
	outer := &closeOrderConn{inner: inner}

	rt := &evictTrackingRoundTripper{rt: func(r *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
				tr.GotConn(httptrace.GotConnInfo{Reused: true, Conn: outer})
			}
			<-r.Context().Done()
			closedBeforeCancel.Store(outer.deadlineSet.Load() && outer.closed.Load())
			innerClosedBeforeCancel.Store(inner.deadlineSet.Load() && inner.closed.Load())
			return nil, r.Context().Err()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Proto:      "HTTP/2.0",
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	}}
	hc := &http.Client{Transport: rt}
	recordHostActivity("force-close.example.invalid", time.Now().Add(-5*time.Minute).UnixNano())
	WarmOnWake(t.Context(), hc, "https://force-close.example.invalid/v1/models", 10*time.Second)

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
	if !closedBeforeCancel.Load() || !innerClosedBeforeCancel.Load() {
		t.Fatalf("expected reused outer+inner conns to be force-closed before cancel (outer=%v inner=%v)",
			closedBeforeCancel.Load(), innerClosedBeforeCancel.Load())
	}
}

func TestMultiIPv4FailoverCachingDialerAndTrojanDialer(t *testing.T) {
	// Verify formatIPv4Addrs caps at 4 unique IPv4s and ignores IPv6.
	got := formatIPv4Addrs([]net.IP{
		net.ParseIP("::1"),
		net.ParseIP("127.0.0.1"),
		net.ParseIP("127.0.0.2"),
		net.ParseIP("127.0.0.2"), // duplicate
		net.ParseIP("127.0.0.3"),
		net.ParseIP("127.0.0.4"),
		net.ParseIP("127.0.0.5"), // exceeds cap of 4
	}, "443")
	if len(got) != 4 || got[0] != "127.0.0.1:443" || got[3] != "127.0.0.4:443" {
		t.Fatalf("formatIPv4Addrs = %v, want 4 unique IPv4 addrs", got)
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	// 127.0.0.2:<port> has no listener (listener is bound specifically to 127.0.0.1),
	// so dial must fail over to ips[1] (127.0.0.1) and promote it for subsequent dials.
	origResolve := resolveIPv4
	var lookups atomic.Int32
	resolveIPv4 = func(ctx context.Context, host string) ([]net.IP, error) {
		lookups.Add(1)
		return []net.IP{net.ParseIP("127.0.0.2"), net.ParseIP("127.0.0.1")}, nil
	}
	defer func() { resolveIPv4 = origResolve }()

	t.Run("NewCachingDialer", func(t *testing.T) {
		lookups.Store(0)
		dial := NewCachingDialer(&net.Dialer{Timeout: 120 * time.Millisecond}, 5*time.Minute)
		target := net.JoinHostPort("multi-a.example.invalid", port)

		c, err := dial(t.Context(), "tcp", target)
		if err != nil {
			t.Fatalf("cold multi-A failover failed: %v", err)
		}
		_ = c.Close()
		if lookups.Load() != 1 {
			t.Fatalf("lookups = %d, want 1", lookups.Load())
		}

		// Subsequent dial uses promoted working IP immediately (fast, no extra lookup).
		start := time.Now()
		c, err = dial(t.Context(), "tcp", target)
		if err != nil {
			t.Fatalf("promoted dial failed: %v", err)
		}
		_ = c.Close()
		if lookups.Load() != 1 {
			t.Fatalf("unexpected lookup on promoted cache hit: %d", lookups.Load())
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("promoted IP was not tried first: took %v", elapsed)
		}
	})

	t.Run("trojanDialer", func(t *testing.T) {
		lookups.Store(0)
		td := newTrojanDialer(Config{
			Addr:     net.JoinHostPort("trojan-multi-a.example.invalid", port),
			Password: "secret",
			SNI:      "example.com",
		}, &net.Dialer{Timeout: 120 * time.Millisecond})

		c, err := td.dialAddr(t.Context())
		if err != nil {
			t.Fatalf("trojanDialer cold multi-A failover failed: %v", err)
		}
		_ = c.Close()
		if lookups.Load() != 1 {
			t.Fatalf("lookups = %d, want 1", lookups.Load())
		}

		// Promoted working IP should now be index 0.
		td.resolveMu.RLock()
		first := td.resolvedAddrs[0]
		td.resolveMu.RUnlock()
		if first != net.JoinHostPort("127.0.0.1", port) {
			t.Fatalf("resolvedAddrs[0] = %q, want 127.0.0.1:%s", first, port)
		}

		start := time.Now()
		c, err = td.dialAddr(t.Context())
		if err != nil {
			t.Fatalf("trojanDialer promoted dial failed: %v", err)
		}
		_ = c.Close()
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("trojanDialer promoted IP was not tried first: took %v", elapsed)
		}
	})
}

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

func TestResponseHeaderTimeoutAndEffectiveWarmReusedTimeout(t *testing.T) {
	hc := NewHTTPClient(Config{})
	art, ok := hc.Transport.(activityRoundTripper)
	if !ok || art.transport == nil {
		t.Fatalf("expected activityRoundTripper with *http.Transport, got %T", hc.Transport)
	}
	if art.transport.ResponseHeaderTimeout != 8*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 8s", art.transport.ResponseHeaderTimeout)
	}

	const host = "rtt-scale.example.invalid"
	if got := effectiveWarmReusedTimeout(host); got != 1800*time.Millisecond {
		t.Fatalf("baseline effectiveWarmReusedTimeout = %v, want 1800ms", got)
	}
	recordHostRTT(host, 450*time.Millisecond)
	if got := effectiveWarmReusedTimeout(host); got != 1800*time.Millisecond {
		t.Fatalf("450ms RTT effectiveWarmReusedTimeout = %v, want 1800ms", got)
	}
	recordHostRTT(host, 750*time.Millisecond)
	if got := effectiveWarmReusedTimeout(host); got != 2250*time.Millisecond {
		t.Fatalf("750ms RTT effectiveWarmReusedTimeout = %v, want 2250ms", got)
	}
	recordHostRTT(host, 2*time.Second)
	if got := effectiveWarmReusedTimeout(host); got != warmColdTimeout {
		t.Fatalf("2s RTT effectiveWarmReusedTimeout = %v, want capped %v", got, warmColdTimeout)
	}
}

func TestWarmOnWakeDoesNotForceCloseConnWithActiveStreams(t *testing.T) {
	origReused := warmReusedTimeout
	warmReusedTimeout = 90 * time.Millisecond
	defer func() { warmReusedTimeout = origReused }()

	const host = "active-stream.example.invalid"
	conn := &closeOrderConn{}
	var warmAttempts atomic.Int32
	streamStarted := make(chan struct{})
	releaseStream := make(chan struct{})

	base := &evictTrackingRoundTripper{rt: func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			close(streamStarted)
			<-releaseStream
			return &http.Response{
				StatusCode: http.StatusOK,
				Proto:      "HTTP/2.0",
				Body:       io.NopCloser(strings.NewReader("ok")),
			}, nil
		}
		if warmAttempts.Add(1) == 1 {
			if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
				tr.GotConn(httptrace.GotConnInfo{Reused: true, Conn: conn})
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
	hc := &http.Client{Transport: WrapActivityTransport(base)}

	// Start an active in-flight LLM POST on the same host.
	postDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+host+"/v1/responses", strings.NewReader("{}"))
		resp, err := hc.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		postDone <- err
	}()
	<-streamStarted

	recordHostActivity(host, time.Now().Add(-5*time.Minute).UnixNano())
	WarmOnWake(t.Context(), hc, "https://"+host+"/v1/models", 10*time.Second)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if warmAttempts.Load() >= 2 && !wakeWarmActive.Load() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	close(releaseStream)
	if err := <-postDone; err != nil {
		t.Fatalf("active POST failed: %v", err)
	}
	if conn.closed.Load() || conn.deadlineSet.Load() {
		t.Fatalf("WarmOnWake force-closed shared H2 conn while active stream was in flight (closed=%v deadline=%v)",
			conn.closed.Load(), conn.deadlineSet.Load())
	}
}

func TestStartPrewarmerBootRetriesAndDoesNotBlockWarmOnWake(t *testing.T) {
	origInit, origRetry, origMax, origProbe := prewarmInitialDelay, prewarmRetryInterval, prewarmMaxWindow, prewarmProbeTimeout
	prewarmInitialDelay = 10 * time.Millisecond
	prewarmRetryInterval = 25 * time.Millisecond
	prewarmMaxWindow = 2 * time.Second
	prewarmProbeTimeout = 400 * time.Millisecond
	defer func() {
		prewarmInitialDelay, prewarmRetryInterval, prewarmMaxWindow, prewarmProbeTimeout = origInit, origRetry, origMax, origProbe
	}()

	t.Run("retries quickly on early boot failure", func(t *testing.T) {
		var attempts atomic.Int32
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) < 3 {
				return nil, errors.New("network is unreachable")
			}
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Proto:      "HTTP/2.0",
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		StartPrewarmer(ctx, hc, "https://boot-retry.example.invalid/v1/models")

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if attempts.Load() >= 3 && GlobalTunnelHealth().OK {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if attempts.Load() != 3 || !GlobalTunnelHealth().OK {
			t.Fatalf("attempts=%d health=%+v", attempts.Load(), GlobalTunnelHealth())
		}
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Fatalf("boot retry took too long: %v", elapsed)
		}
	})

	t.Run("hanging boot probe does not block WarmOnWake", func(t *testing.T) {
		const host = "boot-vs-wake.example.invalid"
		bootStarted := make(chan struct{})
		releaseBoot := make(chan struct{})
		var wakeHits atomic.Int32
		bootClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case <-bootStarted:
			default:
				close(bootStarted)
			}
			select {
			case <-releaseBoot:
			case <-r.Context().Done():
			}
			return nil, errors.New("boot probe timed out")
		})}
		wakeClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wakeHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Proto:      "HTTP/2.0",
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		StartPrewarmer(ctx, bootClient, "https://"+host+"/v1/models")
		<-bootStarted

		recordHostActivity(host, time.Now().Add(-5*time.Minute).UnixNano())
		WarmOnWake(ctx, wakeClient, "https://"+host+"/v1/models", 10*time.Second)

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if wakeHits.Load() > 0 && !wakeWarmActive.Load() {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		close(releaseBoot)
		if wakeHits.Load() != 1 {
			t.Fatalf("WarmOnWake was blocked by boot prewarmer: wakeHits=%d, want 1", wakeHits.Load())
		}
	})
}

func TestWrapActivityTransport(t *testing.T) {
	if WrapActivityTransport(nil) != nil {
		t.Fatal("expected nil for nil RoundTripper")
	}
	base := &evictTrackingRoundTripper{rt: func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	}}
	wrapped := WrapActivityTransport(base)
	// Wrapping twice must be idempotent.
	if WrapActivityTransport(wrapped) != wrapped {
		t.Fatal("WrapActivityTransport was not idempotent")
	}
	hc := &http.Client{Transport: wrapped}
	const host = "wrap-activity.example.invalid"
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/ping", nil)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if last := lastHostActivity(host); last == 0 {
		t.Fatal("WrapActivityTransport did not record host activity")
	}
	hc.CloseIdleConnections()
	if base.closed.Load() != 1 {
		t.Fatalf("CloseIdleConnections not forwarded: %d", base.closed.Load())
	}
}
