package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestClientTransientHTTP2ErrorsTurboCases(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"conn_lost", errors.New("http2: client connection lost")},
		{"conn_force_closed", errors.New("http2: client connection force closed")},
		{"server_goaway_msg", errors.New("http2: server sent GOAWAY and closed the connection")},
		{"reset_by_peer_msg", errors.New("read tcp: connection reset by peer")},
		{"econnaborted", syscall.ECONNABORTED},
		{"etimedout", syscall.ETIMEDOUT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			c := Client{
				API: "chatgpt", Model: "fixture",
				AccessToken: func(context.Context) (string, error) { return "tok", nil },
				HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					if attempts.Add(1) == 1 {
						return nil, tc.err
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
					}, nil
				})},
			}
			start := time.Now()
			ans, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "ping"}}, false)
			if err != nil || ans != "Ответ" {
				t.Fatalf("ans=%q err=%v", ans, err)
			}
			if attempts.Load() != 2 {
				t.Fatalf("attempts = %d, want 2", attempts.Load())
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("retry was not immediate: %v", time.Since(start))
			}
		})
	}
}

func TestClientChatGPT401CallsForceRefreshWithRejectedToken(t *testing.T) {
	var attempts atomic.Int32
	var gotRejected string
	c := Client{
		API: "chatgpt", Model: "fixture",
		AccessToken: func(context.Context) (string, error) { return "stale-token", nil },
		ForceRefreshToken: func(_ context.Context, rejected string) (string, error) {
			gotRejected = rejected
			return "fresh-token", nil
		},
		HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			n := attempts.Add(1)
			if n == 1 {
				if r.Header.Get("Authorization") != "Bearer stale-token" {
					t.Errorf("attempt 1 auth = %q", r.Header.Get("Authorization"))
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"expired"}}`)),
				}, nil
			}
			if r.Header.Get("Authorization") != "Bearer fresh-token" {
				t.Errorf("attempt 2 auth = %q, want Bearer fresh-token", r.Header.Get("Authorization"))
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
			}, nil
		})},
	}
	ans, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "ping"}}, false)
	if err != nil || ans != "Ответ" {
		t.Fatalf("ans=%q err=%v", ans, err)
	}
	if attempts.Load() != 2 || gotRejected != "stale-token" {
		t.Fatalf("attempts=%d rejected=%q", attempts.Load(), gotRejected)
	}
}

func TestClientHTTP1SSEKeepAliveDrainsTrailingBytes(t *testing.T) {
	var remoteAddrs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteAddrs = append(remoteAddrs, r.RemoteAddr)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedEvent(responseAnswer)+"data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := Client{
		API: "responses", BaseURL: srv.URL, Model: "fixture", APIKey: "k",
		HTTP: srv.Client(),
	}
	ctx := WithTextDelta(t.Context(), func(string) {})
	for range 2 {
		ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "hi"}}, false)
		if err != nil || ans != "Ответ" {
			t.Fatalf("ans=%q err=%v", ans, err)
		}
	}
	if len(remoteAddrs) != 2 || remoteAddrs[0] != remoteAddrs[1] {
		t.Fatalf("HTTP/1.1 keep-alive connection was not reused after early SSE completion: addrs=%v", remoteAddrs)
	}
}
