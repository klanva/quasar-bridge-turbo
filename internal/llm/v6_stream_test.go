package llm

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

func TestStreamWebSearchStartAndTelemetry(t *testing.T) {
	var wsStarts atomic.Int32
	var deltas strings.Builder
	var doneCalls int
	var gotTelemetry ResponseTelemetry
	var gotTelemetryCalls int

	c := chatGPTFixtureClient(t, func(r *http.Request) string {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("Accept-Encoding = %q, want identity", r.Header.Get("Accept-Encoding"))
		}
		return strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"r1","status":"in_progress"}}`,
			``,
			`data: {"type":"response.web_search_call.in_progress","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.searching","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.completed","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.in_progress","item_id":"ws_2","output_index":1}`,
			``,
			`data: {"type":"response.web_search_call.completed","item_id":"ws_2","output_index":1}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"Курс "}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"90 рублей."}`,
			``,
			`data: {"type":"response.output_text.done","text":"Курс 90 рублей."}`,
			``,
			`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1420,"input_tokens_details":{"cached_tokens":1024}},"output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Курс 90 рублей."}]}]}}`,
			``,
		}, "\n")
	})

	ctx := WithTextDelta(t.Context(), func(d string) { deltas.WriteString(d) })
	ctx = WithTextDone(ctx, func() { doneCalls++ })
	ctx = WithWebSearchStart(ctx, func() { wsStarts.Add(1) })
	ctx = WithResponseTelemetry(ctx, func(tm ResponseTelemetry) {
		gotTelemetry = tm
		gotTelemetryCalls++
	})

	if WebSearchStartForTest(ctx) == nil || ResponseTelemetryForTest(ctx) == nil {
		t.Fatal("test helper accessors returned nil")
	}

	ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "курс доллара"}}, false)
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if ans != "Курс 90 рублей." || deltas.String() != "Курс 90 рублей." || doneCalls != 1 {
		t.Fatalf("ans=%q deltas=%q doneCalls=%d", ans, deltas.String(), doneCalls)
	}
	if wsStarts.Load() != 1 {
		t.Fatalf("web search start fired %d times, want 1", wsStarts.Load())
	}
	if gotTelemetryCalls != 1 || gotTelemetry.InputTokens != 1420 || gotTelemetry.CachedTokens != 1024 || gotTelemetry.WebSearchCalls != 2 || gotTelemetry.WebSearchMS < 0 {
		t.Fatalf("unexpected telemetry: calls=%d %+v", gotTelemetryCalls, gotTelemetry)
	}
}

func TestResponsesStreamingAndAcceptEncodingIdentity(t *testing.T) {
	var deltas strings.Builder
	var wsStartCount int
	var tm ResponseTelemetry

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", r.Header.Get("Accept"))
		}
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("Accept-Encoding = %q, want identity", r.Header.Get("Accept-Encoding"))
		}
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body["stream"] != true {
			t.Errorf("stream = %v, want true", body["stream"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"type":"response.web_search_call.searching","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.completed","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"Готово."}`,
			``,
			`data: {"type":"response.output_text.done","text":"Готово."}`,
			``,
			`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":500,"input_tokens_details":{"cached_tokens":256}},"output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Готово."}]}]}}`,
			``,
		}, "\n"))
	}))
	defer s.Close()

	c := Client{API: "responses", BaseURL: s.URL, Model: "fixture-model", APIKey: "fixture-key"}
	ctx := WithTextDelta(t.Context(), func(d string) { deltas.WriteString(d) })
	ctx = WithWebSearchStart(ctx, func() { wsStartCount++ })
	ctx = WithResponseTelemetry(ctx, func(got ResponseTelemetry) { tm = got })

	ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "тест"}}, false)
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if ans != "Готово." || deltas.String() != "Готово." || wsStartCount != 1 || tm.WebSearchCalls != 1 || tm.CachedTokens != 256 {
		t.Fatalf("ans=%q deltas=%q ws=%d tm=%+v", ans, deltas.String(), wsStartCount, tm)
	}
}

func TestResponsesReasoningEncryptedContentOnlyWithTools(t *testing.T) {
	checkInclude := func(t *testing.T, effort string, tools []Tool, wantInclude bool) {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Fatal(err)
			}
			_, hasInclude := body["include"]
			if hasInclude != wantInclude {
				t.Errorf("effort=%q tools=%d: hasInclude=%v want %v (body=%v)", effort, len(tools), hasInclude, wantInclude, body)
			}
			_, _ = w.Write([]byte(responseAnswer))
		}))
		defer s.Close()
		c := Client{API: "responses", BaseURL: s.URL, Model: "fixture", ReasoningEffort: effort}
		if _, err := c.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}}, tools); err != nil {
			t.Fatal(err)
		}
	}
	tool := []Tool{{Type: "function", Function: Function{Name: "ping", Parameters: map[string]any{"type": "object"}}}}
	checkInclude(t, "low", nil, false)
	checkInclude(t, "", nil, false)
	checkInclude(t, "none", tool, false)
	checkInclude(t, "low", tool, true)
	checkInclude(t, "", tool, true)
}

func TestClientTransientHTTP2ErrorsRetryImmediately(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"goaway", http2.GoAwayError{ErrCode: http2.ErrCodeNo}},
		{"stream_error", http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal}},
		{"conn_closed", errors.New("http2: client conn is closed")},
		{"conn_not_usable", errors.New("http2: client conn not usable")},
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
