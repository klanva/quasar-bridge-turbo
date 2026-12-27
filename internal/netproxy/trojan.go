package netproxy

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
)

// TunnelHealth summarizes the Trojan-TLS / HTTP/2 outbound transport state
// without issuing extra probe traffic.
type TunnelHealth struct {
	Enabled   bool      `json:"enabled"`
	Addr      string    `json:"addr,omitempty"`
	Proto     string    `json:"proto,omitempty"`
	Status    int       `json:"status,omitempty"`
	RTTMS     int64     `json:"rtt_ms,omitempty"`
	OK        bool      `json:"ok"`
	LastCheck time.Time `json:"last_check,omitzero"`
	LastOK    time.Time `json:"last_ok,omitzero"`
	LastError string    `json:"last_error,omitempty"`
}

var (
	tunnelHealthMu sync.Mutex
	tunnelHealth   TunnelHealth
	lastActivityNS atomic.Int64
	wakeWarmActive atomic.Bool
)

type activityRoundTripper struct {
	base http.RoundTripper
}

func (a activityRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := a.base.RoundTrip(req)
	if err == nil {
		lastActivityNS.Store(time.Now().UnixNano())
	}
	return resp, err
}

// GlobalTunnelHealth returns the latest recorded outbound tunnel health snapshot.
func GlobalTunnelHealth() TunnelHealth {
	tunnelHealthMu.Lock()
	defer tunnelHealthMu.Unlock()
	return tunnelHealth
}

func updateTunnelConfig(cfg Config) {
	tunnelHealthMu.Lock()
	defer tunnelHealthMu.Unlock()
	tunnelHealth.Enabled = cfg.Addr != "" && cfg.Password != ""
	if tunnelHealth.Enabled {
		tunnelHealth.Addr = cfg.Addr
	}
}

func recordTunnelProbe(proto string, status int, rtt time.Duration, err error) {
	now := time.Now().UTC()
	tunnelHealthMu.Lock()
	defer tunnelHealthMu.Unlock()
	tunnelHealth.LastCheck = now
	tunnelHealth.RTTMS = rtt.Milliseconds()
	if err != nil {
		tunnelHealth.OK = false
		tunnelHealth.LastError = err.Error()
		return
	}
	tunnelHealth.Proto = proto
	tunnelHealth.Status = status
	tunnelHealth.OK = true
	tunnelHealth.LastOK = now
	tunnelHealth.LastError = ""
}

// Config configures a native Trojan-over-TLS outbound dialer for LLM/ChatGPT HTTP clients.
// Yandex UniProxy WebSocket connections never use this client and stay direct.
type Config struct {
	Addr     string
	Password string
	SNI      string
	Insecure bool
}

// ConfigFromEnv reads QUASAR_TROJAN_* settings. Empty Addr disables Trojan mode.
func ConfigFromEnv() Config {
	addr := strings.TrimSpace(os.Getenv("QUASAR_TROJAN_ADDR"))
	if addr == "" {
		return Config{}
	}
	sni := strings.TrimSpace(os.Getenv("QUASAR_TROJAN_SNI"))
	if sni == "" {
		if host, _, err := net.SplitHostPort(addr); err == nil {
			sni = host
		}
	}
	return Config{
		Addr:     addr,
		Password: strings.TrimSpace(os.Getenv("QUASAR_TROJAN_PASSWORD")),
		SNI:      sni,
		Insecure: os.Getenv("QUASAR_TROJAN_INSECURE") == "1",
	}
}

// NewHTTPClient builds a tuned HTTP/2 keep-alive client. When cfg.Addr is set,
// all connections are tunneled natively over Trojan-TLS with zero external proxy hops.
func NewHTTPClient(cfg Config) *http.Client {
	updateTunnelConfig(cfg)
	// Honor an explicitly installed http.DefaultClient.Transport (e.g. process-level
	// test harnesses) when Trojan tunneling is not configured.
	if cfg.Addr == "" && http.DefaultClient.Transport != nil {
		return &http.Client{Transport: activityRoundTripper{base: http.DefaultClient.Transport}}
	}
	dialer := &net.Dialer{
		Timeout:       6 * time.Second,
		KeepAlive:     15 * time.Second,
		FallbackDelay: -1, // Disable Happy Eyeballs IPv6 delay on IPv4-only speakers.
	}
	innerCache := tls.NewLRUClientSessionCache(32)
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           NewCachingDialer(dialer, 5*time.Minute),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   6,
		IdleConnTimeout:       10 * time.Minute,
		TLSHandshakeTimeout:   8 * time.Second,
		ExpectContinueTimeout: 0,
		WriteBufferSize:       16 << 10,
		ReadBufferSize:        16 << 10,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ClientSessionCache: innerCache,
		},
	}
	if cfg.Addr != "" && cfg.Password != "" {
		td := newTrojanDialer(cfg, dialer)
		transport.Proxy = nil
		transport.DialContext = td.DialContext
	}
	if h2t, err := http2.ConfigureTransports(transport); err == nil {
		// Native HTTP/2 PING frames keep the Trojan-TLS tunnel warm and detect
		// silent NAT drops without sending periodic unauthenticated HTTP probes.
		h2t.ReadIdleTimeout = 20 * time.Second
		h2t.PingTimeout = 2 * time.Second
		h2t.WriteByteTimeout = 10 * time.Second
		h2t.MaxReadFrameSize = 32 << 10
		h2t.StrictMaxConcurrentStreams = true
	}
	return &http.Client{Transport: activityRoundTripper{base: transport}}
}

// DefaultHTTPClient returns a tuned client configured from QUASAR_TROJAN_* if present.
func DefaultHTTPClient() *http.Client {
	return NewHTTPClient(ConfigFromEnv())
}

// StartPrewarmer performs a single startup warmup to establish the HTTP/2
// connection and populate GlobalTunnelHealth; subsequent liveness is maintained
// by HTTP/2 PING frames (ReadIdleTimeout=20s) with zero periodic HTTP spam.
func StartPrewarmer(ctx context.Context, client *http.Client, targetURL string) {
	if client == nil || targetURL == "" {
		return
	}
	probe := func() bool {
		if !wakeWarmActive.CompareAndSwap(false, true) {
			return false
		}
		defer wakeWarmActive.Store(false)
		reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, targetURL, nil)
		if err != nil {
			recordTunnelProbe("", 0, 0, err)
			return false
		}
		req.Header.Set("Accept-Encoding", "identity")
		start := time.Now()
		resp, err := client.Do(req)
		rtt := time.Since(start)
		if err != nil {
			recordTunnelProbe("", 0, rtt, err)
			slog.Debug("llm_prewarm_failed", "error", err)
			return false
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		lastActivityNS.Store(time.Now().UnixNano())
		recordTunnelProbe(resp.Proto, resp.StatusCode, rtt, nil)
		slog.Debug("llm_prewarm_ok", "status", resp.StatusCode, "proto", resp.Proto, "rtt_ms", rtt.Milliseconds())
		return true
	}
	go func() {
		// Short initial delay so startup/Wi-Fi settles, then warm up once (with
		// bounded boot retry only if the first attempt fails).
		delays := []time.Duration{300 * time.Millisecond, 2 * time.Second, 6 * time.Second, 15 * time.Second}
		for _, delay := range delays {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if probe() {
				return
			}
		}
	}()
}

// WarmOnWake asynchronously re-establishes an idle HTTP/2 tunnel when VoiceInput
// arrives after idleAfter of inactivity, hiding cold TCP/TLS handshakes behind
// the user's own speech with zero periodic background traffic.
func WarmOnWake(ctx context.Context, client *http.Client, targetURL string, idleAfter time.Duration) {
	if client == nil || targetURL == "" {
		return
	}
	if last := lastActivityNS.Load(); last > 0 && time.Since(time.Unix(0, last)) < idleAfter {
		return
	}
	if !wakeWarmActive.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer wakeWarmActive.Store(false)
		for attempt := range 2 {
			timeout := 1200 * time.Millisecond
			if attempt > 0 {
				timeout = 4 * time.Second
			}
			reqCtx, cancel := context.WithTimeout(ctx, timeout)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, targetURL, nil)
			if err != nil {
				cancel()
				return
			}
			req.Header.Set("Accept-Encoding", "identity")
			start := time.Now()
			resp, err := client.Do(req)
			rtt := time.Since(start)
			if err != nil {
				cancel()
				recordTunnelProbe("", 0, rtt, err)
				if attempt == 0 && ctx.Err() == nil {
					continue
				}
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			lastActivityNS.Store(time.Now().UnixNano())
			recordTunnelProbe(resp.Proto, resp.StatusCode, rtt, nil)
			return
		}
	}()
}

type cachedHostEntry struct {
	addr string
	exp  time.Time
}

// NewCachingDialer returns a DialContext function that caches IPv4 DNS answers
// for ttl and dials tcp4 directly, avoiding repeated A/AAAA lookups on
// IPv4-only speakers while falling back to a fresh dial on connection error.
func NewCachingDialer(dialer *net.Dialer, ttl time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:       6 * time.Second,
			KeepAlive:     15 * time.Second,
			FallbackDelay: -1,
		}
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	var mu sync.RWMutex
	cache := make(map[string]cachedHostEntry, 4)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" {
			return dialer.DialContext(ctx, network, addr)
		}
		now := time.Now()
		mu.RLock()
		entry, ok := cache[addr]
		mu.RUnlock()
		if ok && now.Before(entry.exp) {
			if raw, err := dialer.DialContext(ctx, "tcp4", entry.addr); err == nil {
				return raw, nil
			}
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil || net.ParseIP(host) != nil {
			return dialer.DialContext(ctx, network, addr)
		}
		ips, lookupErr := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if lookupErr == nil && len(ips) > 0 {
			resolved := net.JoinHostPort(ips[0].String(), port)
			mu.Lock()
			cache[addr] = cachedHostEntry{addr: resolved, exp: time.Now().Add(ttl)}
			mu.Unlock()
			if raw, dialErr := dialer.DialContext(ctx, "tcp4", resolved); dialErr == nil {
				return raw, nil
			}
		}
		return dialer.DialContext(ctx, network, addr)
	}
}

type trojanDialer struct {
	addr      string
	host      string
	port      string
	isIP      bool
	passHash  []byte
	dialer    *net.Dialer
	tlsConfig *tls.Config

	resolveMu    sync.RWMutex
	resolvedAddr string
	resolvedExp  time.Time
}

func newTrojanDialer(cfg Config, dialer *net.Dialer) *trojanDialer {
	sum := sha256.Sum224([]byte(cfg.Password))
	hashHex := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(hashHex, sum[:])
	host, port, err := net.SplitHostPort(cfg.Addr)
	isIP := err != nil || net.ParseIP(host) != nil
	return &trojanDialer{
		addr:     cfg.Addr,
		host:     host,
		port:     port,
		isIP:     isIP,
		passHash: hashHex,
		dialer:   dialer,
		tlsConfig: &tls.Config{
			ServerName:         cfg.SNI,
			InsecureSkipVerify: cfg.Insecure,
			MinVersion:         tls.VersionTLS12,
			NextProtos:         []string{"http/1.1"},
			ClientSessionCache: tls.NewLRUClientSessionCache(16),
		},
	}
}

func (d *trojanDialer) dialAddr(ctx context.Context) (net.Conn, error) {
	if d.isIP {
		return d.dialer.DialContext(ctx, "tcp", d.addr)
	}
	now := time.Now()
	d.resolveMu.RLock()
	cached := d.resolvedAddr
	valid := cached != "" && now.Before(d.resolvedExp)
	d.resolveMu.RUnlock()
	if valid {
		if raw, dialErr := d.dialer.DialContext(ctx, "tcp4", cached); dialErr == nil {
			return raw, nil
		}
	}
	ips, lookupErr := net.DefaultResolver.LookupIP(ctx, "ip4", d.host)
	if lookupErr == nil && len(ips) > 0 {
		resolved := net.JoinHostPort(ips[0].String(), d.port)
		d.resolveMu.Lock()
		d.resolvedAddr = resolved
		d.resolvedExp = time.Now().Add(5 * time.Minute)
		d.resolveMu.Unlock()
		if raw, dialErr := d.dialer.DialContext(ctx, "tcp4", resolved); dialErr == nil {
			return raw, nil
		}
	}
	return d.dialer.DialContext(ctx, "tcp", d.addr)
}

func (d *trojanDialer) DialContext(ctx context.Context, network, targetAddr string) (net.Conn, error) {
	if !strings.HasPrefix(network, "tcp") {
		return nil, errors.New("trojan dialer supports tcp only")
	}
	header, err := buildTrojanHeader(d.passHash, targetAddr)
	if err != nil {
		return nil, err
	}
	raw, err := d.dialAddr(ctx)
	if err != nil {
		return nil, err
	}
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	// d.tlsConfig is immutable after construction (ServerName/InsecureSkipVerify fixed),
	// so crypto/tls.Client can reuse it directly without per-dial Clone().
	tlsConn := tls.Client(raw, d.tlsConfig)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return &trojanConn{
		Conn:   tlsConn,
		header: header,
	}, nil
}

func buildTrojanHeader(passHash []byte, targetAddr string) ([]byte, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, err
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, errors.New("invalid target port")
	}
	// Format: hex(SHA224(password)) + CRLF + CMD(0x01) + ATYP + ADDR + PORT(be16) + CRLF
	buf := make([]byte, 0, len(passHash)+2+1+1+len(host)+2+2)
	buf = append(buf, passHash...)
	buf = append(buf, '\r', '\n', 0x01)
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			buf = append(buf, 0x01)
			buf = append(buf, ip4...)
		} else {
			buf = append(buf, 0x04)
			buf = append(buf, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return nil, errors.New("invalid target host")
		}
		buf = append(buf, 0x03, byte(len(host)))
		buf = append(buf, host...)
	}
	buf = binary.BigEndian.AppendUint16(buf, uint16(portNum))
	buf = append(buf, '\r', '\n')
	return buf, nil
}

var trojanFirstWritePool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 1024)
		return &b
	},
}

// trojanConn coalesces the Trojan header with the first payload write (e.g. inner TLS ClientHello)
// into a single outer TLS record to save a round-trip write on connection setup.
type trojanConn struct {
	net.Conn
	headerSent atomic.Bool
	mu         sync.Mutex
	header     []byte
}

func (c *trojanConn) Write(p []byte) (int, error) {
	if c.headerSent.Load() {
		return c.Conn.Write(p)
	}
	c.mu.Lock()
	if c.headerSent.Load() {
		c.mu.Unlock()
		return c.Conn.Write(p)
	}
	hdr := c.header
	c.header = nil
	if len(hdr) == 0 {
		c.headerSent.Store(true)
		c.mu.Unlock()
		return c.Conn.Write(p)
	}
	hdrLen := len(hdr)
	var n int
	var err error
	if cap(hdr)-hdrLen >= len(p) {
		combined := append(hdr, p...)
		n, err = c.Conn.Write(combined)
	} else {
		bp := trojanFirstWritePool.Get().(*[]byte)
		buf := append(append((*bp)[:0], hdr...), p...)
		n, err = c.Conn.Write(buf)
		if cap(buf) <= 8<<10 {
			*bp = buf[:0]
			trojanFirstWritePool.Put(bp)
		}
	}
	c.headerSent.Store(true)
	c.mu.Unlock()
	if n <= hdrLen {
		return 0, err
	}
	return n - hdrLen, err
}
