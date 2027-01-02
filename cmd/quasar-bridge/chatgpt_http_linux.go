package main

import (
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/netproxy"
	"golang.org/x/net/http2"
)

// Some tunnel paths lose full-sized TCP segments during the TLS handshake.
// Limit only new ChatGPT sockets, before connect, without changing TLS or routes,
// while preserving the tuned HTTP/2 + caching dialer settings from netproxy.
func chatGPTHTTPClient() *http.Client {
	transport := chatGPTHTTPTransport()
	if transport == nil {
		return nil
	}
	return &http.Client{Transport: netproxy.WrapActivityTransport(transport)}
}

func chatGPTHTTPTransport() *http.Transport {
	raw := os.Getenv("QUASAR_CHATGPT_TCP_MSS")
	if raw == "" {
		return nil
	}
	mss, err := strconv.Atoi(raw)
	if err != nil || mss < 536 || mss > 1460 {
		slog.Warn("Ignoring QUASAR_CHATGPT_TCP_MSS outside 536..1460")
		return nil
	}
	dialer := &net.Dialer{
		Timeout: 6 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     15 * time.Second,
			Interval: 3 * time.Second,
			Count:    3,
		},
		FallbackDelay: -1,
	}
	dialer.Control = func(network, _ string, conn syscall.RawConn) error {
		if !strings.HasPrefix(network, "tcp") {
			return nil
		}
		if err := conn.Control(func(fd uintptr) {
			if setErr := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG, mss); setErr != nil {
				slog.Warn("chatgpt_tcp_mss_failed", "mss", mss, "error", setErr)
			}
		}); err != nil {
			slog.Warn("chatgpt_tcp_mss_control_failed", "mss", mss, "error", err)
		}
		return nil
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           netproxy.NewCachingDialer(dialer, 10*time.Minute),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   6,
		IdleConnTimeout:       10 * time.Minute,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: 0,
		WriteBufferSize:       16 << 10,
		ReadBufferSize:        16 << 10,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ClientSessionCache: tls.NewLRUClientSessionCache(32),
		},
	}
	if h2t, err := http2.ConfigureTransports(transport); err == nil {
		h2t.ReadIdleTimeout = 15 * time.Second
		h2t.PingTimeout = 1500 * time.Millisecond
		h2t.WriteByteTimeout = 10 * time.Second
		h2t.MaxReadFrameSize = 32 << 10
		h2t.StrictMaxConcurrentStreams = true
	}
	return transport
}
