package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/netproxy"
)

// Share only the transport (including the Station's TCP MSS / Trojan settings)
// with generation. HEAD needs no subscription, cookie jar or conversation data.
func chatGPTWarmup(client *http.Client) func(context.Context) {
	hc := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if client != nil && client.Transport != nil {
		hc.Transport = client.Transport
	} else {
		hc.Transport = netproxy.DefaultHTTPClient().Transport
	}
	var mu sync.Mutex
	var next time.Time
	return func(ctx context.Context) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil || time.Now().Before(next) {
			return
		}
		target := time.Now().Add(time.Minute)
		next = target
		go func() {
			start := time.Now()
			req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://api.openai.com/v1/models", nil)
			if err != nil {
				mu.Lock()
				if next.Equal(target) {
					next = time.Time{}
				}
				mu.Unlock()
				return
			}
			resp, err := hc.Do(req)
			if err != nil {
				mu.Lock()
				if next.Equal(target) {
					next = time.Time{}
				}
				mu.Unlock()
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			// Even a 401 can leave a usable connection in the transport pool.
			slog.Debug("chatgpt_warmup", "status", resp.StatusCode, "elapsed_ms", time.Since(start).Milliseconds())
		}()
	}
}
