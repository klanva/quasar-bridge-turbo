package llm

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeterministicJSONMarshaling(t *testing.T) {
	t.Run("responses with maps", func(t *testing.T) {
		var first []byte
		c := Client{
			API:               "chatgpt",
			Model:             "fixture-model",
			PromptCacheKey:    "quasar-bridge-voice-v1",
			HostedTools:       []string{"web_search"},
			SearchContextSize: "low",
			WebSearchLocation: map[string]string{
				"type":     "approximate",
				"country":  "RU",
				"city":     "Moscow",
				"timezone": "Europe/Moscow",
			},
			AccessToken: func(context.Context) (string, error) { return "tok", nil },
			HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if first == nil {
					first = raw
				} else if !bytes.Equal(first, raw) {
					t.Errorf("non-deterministic responses JSON:\nfirst: %s\ngot:   %s", first, raw)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
				}, nil
			})},
		}
		tools := []Tool{{
			Type: "function",
			Function: Function{
				Name:        "lookup",
				Description: "Lookup info",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"alpha": map[string]any{"type": "string"},
						"beta":  map[string]any{"type": "integer"},
						"gamma": map[string]any{"type": "boolean"},
						"delta": map[string]any{"type": "string"},
					},
					"required": []string{"alpha", "beta"},
				},
			},
		}}
		for range 30 {
			if _, err := c.Chat(t.Context(), []Message{{Role: "user", Content: "ping"}}, tools); err != nil {
				t.Fatal(err)
			}
		}
		if len(first) == 0 {
			t.Fatal("no request captured")
		}
	})

	t.Run("chat completions map", func(t *testing.T) {
		var first []byte
		c := Client{
			API:     "chat_completions",
			BaseURL: "https://llm.example.invalid/v1",
			Model:   "fixture-model",
			ChatParameters: map[string]any{
				"temperature":      0.2,
				"max_tokens":       512,
				"reasoning_effort": "low",
			},
			HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if first == nil {
					first = raw
				} else if !bytes.Equal(first, raw) {
					t.Errorf("non-deterministic chat_completions JSON:\nfirst: %s\ngot:   %s", first, raw)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)),
				}, nil
			})},
		}
		for range 30 {
			if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "ping"}}, false); err != nil {
				t.Fatal(err)
			}
		}
		if len(first) == 0 {
			t.Fatal("no request captured")
		}
	})
}

func TestPromptCacheKeyModeScoping(t *testing.T) {
	captureKey := func(t *testing.T, hostedTools []string, ctx context.Context, structured bool) (string, bool) {
		t.Helper()
		var gotKey string
		var hasKey bool
		c := Client{
			API:            "chatgpt",
			Model:          "fixture",
			PromptCacheKey: "quasar-bridge-voice-v1",
			HostedTools:    hostedTools,
			AccessToken:    func(context.Context) (string, error) { return "tok", nil },
			HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				var body map[string]any
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					return nil, err
				}
				v, ok := body["prompt_cache_key"]
				hasKey = ok
				if s, ok := v.(string); ok {
					gotKey = s
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
				}, nil
			})},
		}
		if _, err := c.Complete(ctx, []Message{{Role: "user", Content: "ping"}}, structured); err != nil {
			t.Fatal(err)
		}
		return gotKey, hasKey
	}

	if key, ok := captureKey(t, []string{"web_search"}, t.Context(), false); !ok || key != "quasar-bridge-voice-v1-ws" {
		t.Fatalf("hosted tools mode: ok=%v key=%q, want quasar-bridge-voice-v1-ws", ok, key)
	}
	if key, ok := captureKey(t, []string{"web_search"}, WithoutHostedTools(t.Context()), false); !ok || key != "quasar-bridge-voice-v1-fast" {
		t.Fatalf("WithoutHostedTools mode: ok=%v key=%q, want quasar-bridge-voice-v1-fast", ok, key)
	}
	if key, ok := captureKey(t, []string{"web_search"}, t.Context(), true); ok || key != "" {
		t.Fatalf("structured mode should omit prompt_cache_key: ok=%v key=%q", ok, key)
	}
	if key, ok := captureKey(t, nil, t.Context(), false); !ok || key != "quasar-bridge-voice-v1" {
		t.Fatalf("no hosted tools default mode: ok=%v key=%q, want quasar-bridge-voice-v1", ok, key)
	}
}

type trackingConn struct {
	net.Conn
	inner        net.Conn
	deadlineSet  atomic.Bool
	closed       atomic.Bool
	deadlineTime atomic.Int64
	closeTime    atomic.Int64
}

func (c *trackingConn) NetConn() net.Conn { return c.inner }

func (c *trackingConn) SetDeadline(t time.Time) error {
	c.deadlineSet.Store(true)
	c.deadlineTime.Store(time.Now().UnixNano())
	return nil
}

func (c *trackingConn) Close() error {
	c.closed.Store(true)
	c.closeTime.Store(time.Now().UnixNano())
	return nil
}

func TestDoPostRetriesResponseHeaderTimeoutAndForceClosesReusedConn(t *testing.T) {
	for _, msg := range []string{
		"http2: timeout awaiting response headers",
		"net/http: timeout awaiting response headers",
	} {
		t.Run(msg, func(t *testing.T) {
			inner := &trackingConn{}
			outer := &trackingConn{inner: inner}
			var attempts atomic.Int32
			var closedBeforeRetry atomic.Bool

			c := Client{
				API:         "chatgpt",
				Model:       "fixture",
				AccessToken: func(context.Context) (string, error) { return "tok", nil },
				HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					n := attempts.Add(1)
					if n == 1 {
						if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
							tr.GotConn(httptrace.GotConnInfo{Reused: true, Conn: outer})
						}
						return nil, errors.New(msg)
					}
					closedBeforeRetry.Store(outer.deadlineSet.Load() && outer.closed.Load() && inner.deadlineSet.Load() && inner.closed.Load())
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
			if attempts.Load() != 2 {
				t.Fatalf("attempts=%d, want 2", attempts.Load())
			}
			if !closedBeforeRetry.Load() {
				t.Fatalf("reused conn was not force-closed before retry (outer deadline=%v closed=%v, inner deadline=%v closed=%v)",
					outer.deadlineSet.Load(), outer.closed.Load(), inner.deadlineSet.Load(), inner.closed.Load())
			}
		})
	}
}

func TestSSEIdleWatchdogPreDeltaStallRetriesOnce(t *testing.T) {
	origPre, origWS, origInter := ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout
	ssePreDeltaIdleTimeout = 80 * time.Millisecond
	sseWebSearchIdleTimeout = 250 * time.Millisecond
	sseInterDeltaIdleTimeout = 80 * time.Millisecond
	defer func() {
		ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout = origPre, origWS, origInter
	}()

	var attempts atomic.Int32
	c := Client{
		API:         "chatgpt",
		Model:       "fixture",
		AccessToken: func(context.Context) (string, error) { return "tok", nil },
		HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				pr, pw := io.Pipe()
				go func() {
					defer pw.Close()
					_, _ = io.WriteString(pw, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n")
					// Hang until reader closes the pipe via SSE idle watchdog.
					<-r.Context().Done()
				}()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       pr,
				}, nil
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
		t.Fatalf("attempts=%d, want 2", attempts.Load())
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("pre-delta stall retry took too long: %v", elapsed)
	}
}

func TestSSEIdleWatchdogWebSearchUsesLongerTimeout(t *testing.T) {
	origPre, origWS, origInter := ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout
	ssePreDeltaIdleTimeout = 60 * time.Millisecond
	sseWebSearchIdleTimeout = 300 * time.Millisecond
	sseInterDeltaIdleTimeout = 60 * time.Millisecond
	defer func() {
		ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout = origPre, origWS, origInter
	}()

	var attempts atomic.Int32
	c := Client{
		API:         "chatgpt",
		Model:       "fixture",
		AccessToken: func(context.Context) (string, error) { return "tok", nil },
		HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			pr, pw := io.Pipe()
			go func() {
				defer pw.Close()
				_, _ = io.WriteString(pw, "data: {\"type\":\"response.web_search_call.in_progress\",\"item_id\":\"ws_1\",\"output_index\":0}\n\n")
				time.Sleep(130 * time.Millisecond) // > pre-delta 60ms, < web_search 300ms
				_, _ = io.WriteString(pw, "data: {\"type\":\"response.web_search_call.completed\",\"item_id\":\"ws_1\",\"output_index\":0}\n\n")
				_, _ = io.WriteString(pw, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Ответ\"}\n\n")
				_, _ = io.WriteString(pw, completedEvent(responseAnswer))
			}()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       pr,
			}, nil
		})},
	}

	ans, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "погода"}}, false)
	if err != nil || ans != "Ответ" {
		t.Fatalf("ans=%q err=%v", ans, err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts=%d, want 1 (web_search should not trip pre-delta timeout)", attempts.Load())
	}
}

type errAfterReader struct {
	data []byte
	read bool
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		n := copy(p, r.data)
		return n, nil
	}
	return 0, r.err
}

func (r *errAfterReader) Close() error { return nil }

func TestSSEPreDeltaDropAndTruncationRetryOnce(t *testing.T) {
	cases := []struct {
		name string
		body func() io.ReadCloser
	}{
		{"eof_after_created", func() io.ReadCloser {
			return io.NopCloser(strings.NewReader("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n"))
		}},
		{"done_without_completed", func() io.ReadCloser {
			return io.NopCloser(strings.NewReader("data: [DONE]\n\n"))
		}},
		{"read_error_before_delta", func() io.ReadCloser {
			return &errAfterReader{
				data: []byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n"),
				err:  io.ErrUnexpectedEOF,
			}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			c := Client{
				API:         "chatgpt",
				Model:       "fixture",
				AccessToken: func(context.Context) (string, error) { return "tok", nil },
				HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					if attempts.Add(1) == 1 {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"text/event-stream"}},
							Body:       tc.body(),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
					}, nil
				})},
			}
			ans, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "ping"}}, false)
			if err != nil || ans != "Ответ" || attempts.Load() != 2 {
				t.Fatalf("ans=%q err=%v attempts=%d", ans, err, attempts.Load())
			}
		})
	}
}

func TestSSEPostDeltaStallDoesNotRetry(t *testing.T) {
	origPre, origWS, origInter := ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout
	ssePreDeltaIdleTimeout = 200 * time.Millisecond
	sseWebSearchIdleTimeout = 300 * time.Millisecond
	sseInterDeltaIdleTimeout = 70 * time.Millisecond
	defer func() {
		ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout = origPre, origWS, origInter
	}()

	var attempts atomic.Int32
	var deltas strings.Builder
	c := Client{
		API:         "chatgpt",
		Model:       "fixture",
		AccessToken: func(context.Context) (string, error) { return "tok", nil },
		HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			pr, pw := io.Pipe()
			go func() {
				defer pw.Close()
				_, _ = io.WriteString(pw, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Часть \"}\n\n")
				<-r.Context().Done()
			}()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       pr,
			}, nil
		})},
	}

	ctx := WithTextDelta(t.Context(), func(d string) { deltas.WriteString(d) })
	_, err := c.Complete(ctx, []Message{{Role: "user", Content: "ping"}}, false)
	if err == nil {
		t.Fatal("expected stall error after partial delta")
	}
	if attempts.Load() != 1 {
		t.Fatalf("post-delta stall must not retry: attempts=%d, want 1", attempts.Load())
	}
	if deltas.String() != "Часть " {
		t.Fatalf("deltas=%q, want %q", deltas.String(), "Часть ")
	}
}

func TestOutputItemAddedWebSearchTriggersCallbackOnce(t *testing.T) {
	var starts atomic.Int32
	sse := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"ws_1","type":"web_search_call","status":"in_progress"}}`,
		``,
		`data: {"type":"response.web_search_call.in_progress","item_id":"ws_1","output_index":0}`,
		``,
		`data: {"type":"response.web_search_call.searching","item_id":"ws_1","output_index":0}`,
		``,
		`data: {"type":"response.web_search_call.completed","item_id":"ws_1","output_index":0}`,
		``,
		completedEvent(responseAnswer),
	}, "\n")

	c := Client{
		API:         "chatgpt",
		Model:       "fixture",
		AccessToken: func(context.Context) (string, error) { return "tok", nil },
		HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})},
	}
	ctx := WithWebSearchStart(t.Context(), func() { starts.Add(1) })
	ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "погода сегодня"}}, false)
	if err != nil || ans != "Ответ" {
		t.Fatalf("ans=%q err=%v", ans, err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("onWebSearchStart called %d times, want 1", got)
	}
}
