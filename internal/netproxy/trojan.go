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
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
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
	tunnelHealthMu    sync.Mutex
	tunnelHealth      TunnelHealth
	hostActivity      sync.Map // map[string]*atomic.Int64 keyed by req.URL.Host
	hostRTT           sync.Map // map[string]*atomic.Int64 keyed by req.URL.Host (ns)
	hostInFlight      sync.Map // map[string]*atomic.Int32 keyed by req.URL.Host
	wakeWarmActive    atomic.Bool
	bootPrewarmActive atomic.Bool

	defaultKeepAliveConfig = net.KeepAliveConfig{
		Enable:   true,
		Idle:     15 * time.Second,
		Interval: 3 * time.Second,
		Count:    3,
	}

	warmColdTimeout       = 3500 * time.Millisecond
	warmReusedTimeout     = 1800 * time.Millisecond
	trojanOuterTLSTimeout = 5 * time.Second

	prewarmInitialDelay  = 300 * time.Millisecond
	prewarmRetryInterval = 500 * time.Millisecond
	prewarmMaxWindow     = 15 * time.Second
	prewarmProbeTimeout  = 3 * time.Second

	trojanDNSSoftTTL = 10 * time.Minute
	trojanDNSHardTTL = 24 * time.Hour

	resolveIPv4 = func(ctx context.Context, host string) ([]net.IP, error) {
		return net.DefaultResolver.LookupIP(ctx, "ip4", host)
	}
)

type warmProbeKey struct{}

func hostRTTSlot(host string) *atomic.Int64 {
	if v, ok := hostRTT.Load(host); ok {
		return v.(*atomic.Int64)
	}
	slot := new(atomic.Int64)
	actual, _ := hostRTT.LoadOrStore(host, slot)
	return actual.(*atomic.Int64)
}

func recordHostRTT(host string, rtt time.Duration) {
	if host == "" || rtt <= 0 {
		return
	}
	hostRTTSlot(host).Store(int64(rtt))
}

func lastHostRTT(host string) time.Duration {
	if host == "" {
		return 0
	}
	if v, ok := hostRTT.Load(host); ok {
		return time.Duration(v.(*atomic.Int64).Load())
	}
	return 0
}

func hostInFlightSlot(host string) *atomic.Int32 {
	if v, ok := hostInFlight.Load(host); ok {
		return v.(*atomic.Int32)
	}
	slot := new(atomic.Int32)
	actual, _ := hostInFlight.LoadOrStore(host, slot)
	return actual.(*atomic.Int32)
}

func activeHostStreams(host string) int32 {
	if host == "" {
		return 0
	}
	if v, ok := hostInFlight.Load(host); ok {
		return v.(*atomic.Int32).Load()
	}
	return 0
}

func effectiveWarmReusedTimeout(host string) time.Duration {
	d := warmReusedTimeout
	if rtt := lastHostRTT(host); rtt > 0 {
		if scaled := 3 * rtt; scaled > d {
			d = scaled
		}
	}
	if warmColdTimeout > 0 && d > warmColdTimeout {
		d = warmColdTimeout
	}
	return d
}

func hostActivitySlot(host string) *atomic.Int64 {
	if v, ok := hostActivity.Load(host); ok {
		return v.(*atomic.Int64)
	}
	slot := new(atomic.Int64)
	actual, _ := hostActivity.LoadOrStore(host, slot)
	return actual.(*atomic.Int64)
}

func recordHostActivity(host string, ts int64) {
	if host == "" {
		return
	}
	hostActivitySlot(host).Store(ts)
}

func lastHostActivity(host string) int64 {
	if host == "" {
		return 0
	}
	if v, ok := hostActivity.Load(host); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

type activityRoundTripper struct {
	base      http.RoundTripper
	transport *http.Transport
	h2        *http2.Transport
}

// WrapActivityTransport wraps rt so successful requests record per-host activity
// (preventing redundant WarmOnWake probes) and track active in-flight streams
// (preventing WarmOnWake from force-closing a shared HTTP/2 connection in use).
func WrapActivityTransport(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		return nil
	}
	if _, already := rt.(activityRoundTripper); already {
		return rt
	}
	t, _ := rt.(*http.Transport)
	return activityRoundTripper{base: rt, transport: t}
}

func (a activityRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var host string
	isWarmProbe := false
	if req != nil && req.URL != nil {
		host = req.URL.Host
		isWarmProbe = req.Context().Value(warmProbeKey{}) == true
	}
	if host != "" && !isWarmProbe {
		slot := hostInFlightSlot(host)
		slot.Add(1)
		defer slot.Add(-1)
	}
	resp, err := a.base.RoundTrip(req)
	if err == nil && host != "" {
		recordHostActivity(host, time.Now().UnixNano())
	}
	return resp, err
}

func (a activityRoundTripper) CloseIdleConnections() {
	if a.transport != nil {
		a.transport.CloseIdleConnections()
	}
	if a.h2 != nil {
		a.h2.CloseIdleConnections()
	}
	if a.transport == nil && a.h2 == nil {
		if c, ok := a.base.(interface{ CloseIdleConnections() }); ok {
			c.CloseIdleConnections()
		}
	}
}

func closeIdleConns(client *http.Client) {
	if client == nil {
		return
	}
	client.CloseIdleConnections()
}

func forceCloseConn(conn net.Conn) {
	now := time.Now()
	for conn != nil {
		_ = conn.SetDeadline(now)
		_ = conn.Close()
		unwrapper, ok := conn.(interface{ NetConn() net.Conn })
		if !ok {
			return
		}
		next := unwrapper.NetConn()
		if next == conn {
			return
		}
		conn = next
	}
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
		t, _ := http.DefaultClient.Transport.(*http.Transport)
		return &http.Client{Transport: activityRoundTripper{base: http.DefaultClient.Transport, transport: t}}
	}
	dialer := &net.Dialer{
		Timeout:         6 * time.Second,
		KeepAliveConfig: defaultKeepAliveConfig,
		FallbackDelay:   -1, // Disable Happy Eyeballs IPv6 delay on IPv4-only speakers.
	}
	innerCache := tls.NewLRUClientSessionCache(32)
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           NewCachingDialer(dialer, 10*time.Minute),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   6,
		IdleConnTimeout:       10 * time.Minute,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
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
	var h2t *http2.Transport
	if configured, err := http2.ConfigureTransports(transport); err == nil {
		h2t = configured
		// Native HTTP/2 PING frames keep the Trojan-TLS tunnel warm and detect
		// silent NAT drops without sending periodic unauthenticated HTTP probes.
		h2t.ReadIdleTimeout = 15 * time.Second
		h2t.PingTimeout = 1500 * time.Millisecond
		h2t.WriteByteTimeout = 10 * time.Second
		h2t.MaxReadFrameSize = 32 << 10
		h2t.StrictMaxConcurrentStreams = true
	}
	return &http.Client{Transport: activityRoundTripper{base: transport, transport: transport, h2: h2t}}
}

// DefaultHTTPClient returns a tuned client configured from QUASAR_TROJAN_* if present.
func DefaultHTTPClient() *http.Client {
	return NewHTTPClient(ConfigFromEnv())
}

// StartPrewarmer performs a single startup warmup to establish the HTTP/2
// connection and populate GlobalTunnelHealth; subsequent liveness is maintained
// by HTTP/2 PING frames with zero periodic HTTP spam. Early-boot DNS/network
// failures retry every 500ms up to 15s without blocking WarmOnWake.
func StartPrewarmer(ctx context.Context, client *http.Client, targetURL string) {
	if client == nil || targetURL == "" {
		return
	}
	u, err := url.Parse(targetURL)
	if err != nil || u.Host == "" {
		return
	}
	host := u.Host
	initDelay := prewarmInitialDelay
	retryInterval := prewarmRetryInterval
	maxWindow := prewarmMaxWindow
	probeTimeout := prewarmProbeTimeout
	probe := func() bool {
		if !bootPrewarmActive.CompareAndSwap(false, true) {
			return false
		}
		defer bootPrewarmActive.Store(false)
		probeCtx := context.WithValue(ctx, warmProbeKey{}, true)
		reqCtx, cancel := context.WithTimeout(probeCtx, probeTimeout)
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
		recordHostActivity(host, time.Now().UnixNano())
		recordHostRTT(host, rtt)
		recordTunnelProbe(resp.Proto, resp.StatusCode, rtt, nil)
		slog.Debug("llm_prewarm_ok", "status", resp.StatusCode, "proto", resp.Proto, "rtt_ms", rtt.Milliseconds())
		return true
	}
	go func() {
		startedAt := time.Now()
		delay := initDelay
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			// If WarmOnWake or a real turn already warmed this host, stop immediately.
			if last := lastHostActivity(host); last > startedAt.UnixNano() {
				return
			}
			if probe() {
				return
			}
			if time.Since(startedAt) >= maxWindow {
				return
			}
			delay = retryInterval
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
	u, err := url.Parse(targetURL)
	if err != nil || u.Host == "" {
		return
	}
	host := u.Host
	if last := lastHostActivity(host); last > 0 && time.Since(time.Unix(0, last)) < idleAfter {
		return
	}
	if !wakeWarmActive.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer wakeWarmActive.Store(false)
		probeParent := context.WithValue(ctx, warmProbeKey{}, true)
		reusedTimeout := effectiveWarmReusedTimeout(host)
		for attempt := range 2 {
			reqCtx, cancel := context.WithTimeout(probeParent, warmColdTimeout)
			var reusedTimerMu sync.Mutex
			var reusedTimer *time.Timer
			var reusedConn net.Conn
			var done atomic.Bool
			if attempt == 0 {
				trace := &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) {
						if !info.Reused {
							return
						}
						reusedTimerMu.Lock()
						if !done.Load() {
							reusedConn = info.Conn
							if reusedTimer == nil {
								reusedTimer = time.AfterFunc(reusedTimeout, func() {
									reusedTimerMu.Lock()
									if done.Load() {
										reusedTimerMu.Unlock()
										return
									}
									conn := reusedConn
									reusedConn = nil
									reusedTimerMu.Unlock()
									// Never kill a shared H2 socket while a real request/speculative
									// stream is actively using it.
									if activeHostStreams(host) == 0 {
										forceCloseConn(conn)
									}
									cancel()
								})
							}
						}
						reusedTimerMu.Unlock()
					},
				}
				reqCtx = httptrace.WithClientTrace(reqCtx, trace)
			}
			req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, targetURL, nil)
			if err != nil {
				cancel()
				return
			}
			req.Header.Set("Accept-Encoding", "identity")
			start := time.Now()
			resp, err := client.Do(req)
			reusedTimerMu.Lock()
			done.Store(true)
			if reusedTimer != nil {
				reusedTimer.Stop()
			}
			conn := reusedConn
			reusedConn = nil
			reusedTimerMu.Unlock()
			rtt := time.Since(start)
			if err != nil {
				if ctx.Err() == nil && activeHostStreams(host) == 0 {
					forceCloseConn(conn)
				}
				cancel()
				recordTunnelProbe("", 0, rtt, err)
				if attempt == 0 && ctx.Err() == nil {
					closeIdleConns(client)
					continue
				}
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			recordHostActivity(host, time.Now().UnixNano())
			recordHostRTT(host, rtt)
			recordTunnelProbe(resp.Proto, resp.StatusCode, rtt, nil)
			return
		}
	}()
}

const maxCachedIPv4Addrs = 4

func formatIPv4Addrs(ips []net.IP, port string) []string {
	addrs := make([]string, 0, min(len(ips), maxCachedIPv4Addrs))
	for _, ip := range ips {
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}
		a := net.JoinHostPort(ip4.String(), port)
		if slices.Contains(addrs, a) {
			continue
		}
		addrs = append(addrs, a)
		if len(addrs) >= maxCachedIPv4Addrs {
			break
		}
	}
	return addrs
}

func promoteAddr(addrs []string, working string) []string {
	idx := slices.Index(addrs, working)
	if idx <= 0 {
		return addrs
	}
	reordered := make([]string, len(addrs))
	reordered[0] = working
	copy(reordered[1:], addrs[:idx])
	copy(reordered[idx+1:], addrs[idx+1:])
	return reordered
}

func dialIPv4Addrs(ctx context.Context, dialer *net.Dialer, addrs []string, tried []string) (net.Conn, string, []string, error) {
	var lastErr error
	for _, a := range addrs {
		if slices.Contains(tried, a) {
			continue
		}
		tried = append(tried, a)
		conn, err := dialer.DialContext(ctx, "tcp4", a)
		if err == nil {
			return conn, a, tried, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, "", tried, err
		}
	}
	return nil, "", tried, lastErr
}

type cachedHostEntry struct {
	addrs      []string
	softExp    time.Time
	hardExp    time.Time
	refreshing atomic.Bool
}

// NewCachingDialer returns a DialContext function that caches IPv4 DNS answers
// with stale-while-revalidate (soft TTL = ttl, default 10m; hard TTL = 1h) and
// dials tcp4 directly, avoiding repeated A/AAAA lookups on IPv4-only speakers
// without redialing the same failing IP multiple times.
func NewCachingDialer(dialer *net.Dialer, ttl time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:         6 * time.Second,
			KeepAliveConfig: defaultKeepAliveConfig,
			FallbackDelay:   -1,
		}
	}
	softTTL := ttl
	if softTTL <= 0 {
		softTTL = 10 * time.Minute
	}
	hardTTL := time.Hour
	if softTTL > hardTTL {
		hardTTL = softTTL
	}
	var mu sync.RWMutex
	cache := make(map[string]*cachedHostEntry, 4)

	updateEntry := func(addr string, resolved []string) {
		now := time.Now()
		mu.Lock()
		e := cache[addr]
		if e == nil {
			e = &cachedHostEntry{}
			cache[addr] = e
		}
		e.addrs = resolved
		e.softExp = now.Add(softTTL)
		e.hardExp = now.Add(hardTTL)
		mu.Unlock()
	}
	promoteEntry := func(addr, working string) {
		mu.Lock()
		if e := cache[addr]; e != nil {
			e.addrs = promoteAddr(e.addrs, working)
		}
		mu.Unlock()
	}

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" {
			return dialer.DialContext(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil || net.ParseIP(host) != nil {
			return dialer.DialContext(ctx, network, addr)
		}
		now := time.Now()
		mu.RLock()
		e := cache[addr]
		var cached []string
		var withinHard, stale bool
		if e != nil && len(e.addrs) > 0 && now.Before(e.hardExp) {
			cached = e.addrs
			withinHard = true
			stale = !now.Before(e.softExp)
		}
		mu.RUnlock()

		if withinHard {
			if stale && e.refreshing.CompareAndSwap(false, true) {
				go func(entry *cachedHostEntry) {
					defer entry.refreshing.Store(false)
					bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if ips, lookupErr := resolveIPv4(bgCtx, host); lookupErr == nil {
						if resolved := formatIPv4Addrs(ips, port); len(resolved) > 0 {
							updateEntry(addr, resolved)
						}
					}
				}(e)
			}
			raw, used, tried, dialErr := dialIPv4Addrs(ctx, dialer, cached, nil)
			if dialErr == nil {
				if used != cached[0] {
					promoteEntry(addr, used)
				}
				return raw, nil
			}
			if ctx.Err() != nil {
				return nil, dialErr
			}
			ips, lookupErr := resolveIPv4(ctx, host)
			if lookupErr != nil {
				return nil, dialErr
			}
			resolved := formatIPv4Addrs(ips, port)
			if len(resolved) == 0 {
				return nil, dialErr
			}
			updateEntry(addr, resolved)
			raw, used, _, retryErr := dialIPv4Addrs(ctx, dialer, resolved, tried)
			if raw != nil {
				if used != resolved[0] {
					promoteEntry(addr, used)
				}
				return raw, nil
			}
			if retryErr != nil {
				return nil, retryErr
			}
			return nil, dialErr
		}

		ips, lookupErr := resolveIPv4(ctx, host)
		if lookupErr == nil {
			if resolved := formatIPv4Addrs(ips, port); len(resolved) > 0 {
				updateEntry(addr, resolved)
				raw, used, _, dialErr := dialIPv4Addrs(ctx, dialer, resolved, nil)
				if dialErr == nil {
					if used != resolved[0] {
						promoteEntry(addr, used)
					}
					return raw, nil
				}
				return nil, dialErr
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

	resolveMu     sync.RWMutex
	resolvedAddrs []string
	resolvedSoft  time.Time
	resolvedHard  time.Time
	dnsRefreshing atomic.Bool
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

func (d *trojanDialer) updateResolved(resolved []string) {
	now := time.Now()
	d.resolveMu.Lock()
	d.resolvedAddrs = resolved
	d.resolvedSoft = now.Add(trojanDNSSoftTTL)
	d.resolvedHard = now.Add(trojanDNSHardTTL)
	d.resolveMu.Unlock()
}

func (d *trojanDialer) promoteResolved(working string) {
	d.resolveMu.Lock()
	d.resolvedAddrs = promoteAddr(d.resolvedAddrs, working)
	d.resolveMu.Unlock()
}

func (d *trojanDialer) dialAddr(ctx context.Context) (net.Conn, error) {
	if d.isIP {
		return d.dialer.DialContext(ctx, "tcp", d.addr)
	}
	now := time.Now()
	d.resolveMu.RLock()
	cached := d.resolvedAddrs
	withinHard := len(cached) > 0 && now.Before(d.resolvedHard)
	stale := !now.Before(d.resolvedSoft)
	d.resolveMu.RUnlock()

	if withinHard {
		if stale && d.dnsRefreshing.CompareAndSwap(false, true) {
			go func() {
				defer d.dnsRefreshing.Store(false)
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if ips, lookupErr := resolveIPv4(bgCtx, d.host); lookupErr == nil {
					if resolved := formatIPv4Addrs(ips, d.port); len(resolved) > 0 {
						d.updateResolved(resolved)
					}
				}
			}()
		}
		raw, used, tried, dialErr := dialIPv4Addrs(ctx, d.dialer, cached, nil)
		if dialErr == nil {
			if used != cached[0] {
				d.promoteResolved(used)
			}
			return raw, nil
		}
		if ctx.Err() != nil {
			return nil, dialErr
		}
		ips, lookupErr := resolveIPv4(ctx, d.host)
		if lookupErr != nil {
			return nil, dialErr
		}
		resolved := formatIPv4Addrs(ips, d.port)
		if len(resolved) == 0 {
			return nil, dialErr
		}
		d.updateResolved(resolved)
		raw, used, _, retryErr := dialIPv4Addrs(ctx, d.dialer, resolved, tried)
		if raw != nil {
			if used != resolved[0] {
				d.promoteResolved(used)
			}
			return raw, nil
		}
		if retryErr != nil {
			return nil, retryErr
		}
		return nil, dialErr
	}

	ips, lookupErr := resolveIPv4(ctx, d.host)
	if lookupErr == nil {
		if resolved := formatIPv4Addrs(ips, d.port); len(resolved) > 0 {
			d.updateResolved(resolved)
			raw, used, _, dialErr := dialIPv4Addrs(ctx, d.dialer, resolved, nil)
			if dialErr == nil {
				if used != resolved[0] {
					d.promoteResolved(used)
				}
				return raw, nil
			}
			return nil, dialErr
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
	hsCtx, hsCancel := context.WithTimeout(ctx, trojanOuterTLSTimeout)
	err = tlsConn.HandshakeContext(hsCtx)
	hsCancel()
	if err != nil {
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

func (c *trojanConn) NetConn() net.Conn {
	return c.Conn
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
