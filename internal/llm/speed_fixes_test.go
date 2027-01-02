package llm

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebSearchProactivelyClampsEffortToLowWithout400(t *testing.T) {
	for _, tc := range []struct {
		name       string
		api        string
		configured string
		wantEffort string
	}{
		{name: "responses none clamped to low", api: "responses", configured: "none", wantEffort: "low"},
		{name: "responses minimal clamped to low", api: "responses", configured: "minimal", wantEffort: "low"},
		{name: "responses empty clamped to low", api: "responses", configured: "", wantEffort: "low"},
		{name: "responses medium preserved", api: "responses", configured: "medium", wantEffort: "medium"},
		{name: "responses high preserved", api: "responses", configured: "high", wantEffort: "high"},
		{name: "chatgpt none clamped to low", api: "chatgpt", configured: "none", wantEffort: "low"},
		{name: "chatgpt empty clamped to low", api: "chatgpt", configured: "", wantEffort: "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var gotEffort string
			c := Client{
				API:             tc.api,
				BaseURL:         "https://example.invalid",
				Model:           "gpt-5-mini",
				ReasoningEffort: tc.configured,
				HostedTools:     []string{"web_search"},
				Efforts:         LoadEffortCache(""),
				AccessToken:     func(context.Context) (string, error) { return "tok", nil },
				HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					var body map[string]any
					if err := json.UnmarshalRead(r.Body, &body); err != nil {
						t.Fatal(err)
					}
					if m, ok := body["reasoning"].(map[string]any); ok {
						gotEffort, _ = m["effort"].(string)
					}
					if gotEffort == "none" || gotEffort == "minimal" {
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Body:       io.NopCloser(strings.NewReader(`{"error":{"param":"reasoning.effort","code":"invalid_value","message":"Web search is not supported with reasoning effort none"}}`)),
						}, nil
					}
					respBody := responseOK
					if tc.api == "chatgpt" {
						respBody = completedEvent(responseAnswer)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(respBody)),
					}, nil
				})},
			}
			if tc.api == "chatgpt" {
				c.BaseURL = ""
			}
			if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "курс доллара"}}, false); err != nil {
				t.Fatalf("Complete failed: %v", err)
			}
			if calls != 1 {
				t.Fatalf("HTTP calls = %d, want 1 (zero 400 retry)", calls)
			}
			if gotEffort != tc.wantEffort {
				t.Fatalf("sent effort = %q, want %q", gotEffort, tc.wantEffort)
			}
		})
	}
}

func TestEffortStepDownAndSeparateHostedCache(t *testing.T) {
	t.Run("none steps down to low and caches non-hosted rejection", func(t *testing.T) {
		var efforts []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			effort := ""
			if m, ok := r["reasoning"].(map[string]any); ok {
				effort, _ = m["effort"].(string)
			}
			efforts = append(efforts, effort)
			if effort == "none" {
				return http.StatusBadRequest, `{"error":{"param":"reasoning.effort","code":"invalid_value","message":"Invalid value: 'none'. Supported values are: 'low', 'medium', and 'high'."}}`
			}
			return http.StatusOK, responseOK
		})
		c.ReasoningEffort = "none"
		c.Efforts = LoadEffortCache("")

		// Turn 1: none (400) -> low (200). Must NOT jump straight to nil/medium.
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "привет"}}, false); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		// Turn 2: cached non-hosted rejection skips none -> sends low directly on attempt 1.
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "как дела"}}, false); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		want := []string{"none", "low", "low"}
		if len(efforts) != len(want) || efforts[0] != want[0] || efforts[1] != want[1] || efforts[2] != want[2] {
			t.Fatalf("efforts = %v, want %v", efforts, want)
		}
	})

	t.Run("minimal steps down to low then nil", func(t *testing.T) {
		var efforts []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			effort := ""
			if m, ok := r["reasoning"].(map[string]any); ok {
				effort, _ = m["effort"].(string)
			}
			efforts = append(efforts, effort)
			if effort != "" {
				return http.StatusBadRequest, `{"error":{"param":"reasoning.effort","code":"unsupported_value","message":"reasoning.effort is not supported"}}`
			}
			return http.StatusOK, responseOK
		})
		c.ReasoningEffort = "minimal"
		c.Efforts = LoadEffortCache("")

		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "тест"}}, false); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		want := []string{"minimal", "low", ""}
		if len(efforts) != len(want) || efforts[0] != want[0] || efforts[1] != want[1] || efforts[2] != want[2] {
			t.Fatalf("efforts = %v, want %v", efforts, want)
		}
	})

	t.Run("hosted rejection is cached separately and never poisons non-hosted none", func(t *testing.T) {
		type attempt struct {
			hosted bool
			effort string
		}
		var log []attempt
		c := testResponses(t, func(r map[string]any) (int, string) {
			effort := ""
			if m, ok := r["reasoning"].(map[string]any); ok {
				effort, _ = m["effort"].(string)
			}
			hosted := r["tools"] != nil
			log = append(log, attempt{hosted: hosted, effort: effort})
			// Reject reasoning.effort ONLY when hosted tools are present.
			if hosted && effort == "low" {
				return http.StatusBadRequest, `{"error":{"param":"reasoning.effort","code":"unsupported_value","message":"reasoning.effort is not supported with web_search"}}`
			}
			return http.StatusOK, responseOK
		})
		c.ReasoningEffort = "none"
		c.HostedTools = []string{"web_search"}
		c.Efforts = LoadEffortCache("")

		// Turn 1 (hosted): clamps none -> low (400), records (model, hosted=true, low)=-1, retries nil (200).
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "новости"}}, false); err != nil {
			t.Fatalf("hosted turn 1 failed: %v", err)
		}
		// Turn 2 (hosted): remembers (model, hosted=true, low)=-1 -> sends nil directly (ZERO repeat 400!).
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "еще новости"}}, false); err != nil {
			t.Fatalf("hosted turn 2 failed: %v", err)
		}
		// Turn 3 (non-hosted): cache key (model, hosted=false) is clean -> sends "none" directly!
		if _, err := c.Complete(WithoutHostedTools(t.Context()), []Message{{Role: "user", Content: "привет"}}, false); err != nil {
			t.Fatalf("non-hosted turn 3 failed: %v", err)
		}

		want := []attempt{
			{hosted: true, effort: "low"},
			{hosted: true, effort: ""},
			{hosted: true, effort: ""},
			{hosted: false, effort: "none"},
		}
		if len(log) != len(want) {
			t.Fatalf("attempts = %+v, want %+v", log, want)
		}
		for i := range want {
			if log[i] != want[i] {
				t.Fatalf("attempt[%d] = %+v, want %+v (all=%+v)", i, log[i], want[i], log)
			}
		}
	})
}

func TestChatGPTUnverifiedFallbackNeverEmpty(t *testing.T) {
	for _, withCache := range []bool{false, true} {
		for _, hosted := range []bool{false, true} {
			c := Client{API: "chatgpt", Model: "unlisted-future-model"}
			if withCache {
				c.Efforts = LoadEffortCache("")
			}
			if hosted {
				c.HostedTools = []string{"web_search"}
			}
			got, src := c.chooseEffortFor(c.Model, "", true, hosted)
			want := "none"
			if hosted {
				want = "low"
			}
			if got != want || got == "" {
				t.Fatalf("withCache=%v hosted=%v: chooseEffortFor = %q/%s, want %q (never empty)", withCache, hosted, got, src, want)
			}
		}
	}
}

func TestPromptCacheRetentionAndFallbacks(t *testing.T) {
	t.Run("responses sends 24h retention and falls back cleanly on 400 while preserving cache key", func(t *testing.T) {
		var retentions []string
		var keys []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			ret, _ := r["prompt_cache_retention"].(string)
			key, _ := r["prompt_cache_key"].(string)
			retentions = append(retentions, ret)
			keys = append(keys, key)
			if ret != "" {
				return http.StatusBadRequest, `{"error":{"param":"prompt_cache_retention","code":"unsupported_parameter","message":"prompt_cache_retention is not supported on this model"}}`
			}
			return http.StatusOK, responseOK
		})
		c.PromptCache = true
		c.PromptCacheKey = "quasar-bridge-voice-v1"
		c.Efforts = LoadEffortCache("")

		// Turn 1: sends prompt_cache_retention="24h" -> 400 -> drops ONLY retention (keeps key!) -> 200.
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		// Turn 2: remembers retention rejection -> skips retention on attempt 1, keeps key!
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "again"}}, false); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		if len(retentions) != 3 || retentions[0] != "24h" || retentions[1] != "" || retentions[2] != "" {
			t.Fatalf("retentions = %v, want [24h \"\" \"\"]", retentions)
		}
		for i, k := range keys {
			if k != "quasar-bridge-voice-v1" {
				t.Fatalf("keys[%d] = %q, want quasar-bridge-voice-v1 (prompt_cache_key must survive retention fallback)", i, k)
			}
		}
	})

	t.Run("errCacheRetentionUnsupported matches errors.Is errCacheUnsupported", func(t *testing.T) {
		if !errors.Is(errCacheRetentionUnsupported, errCacheUnsupported) {
			t.Fatal("errCacheRetentionUnsupported must wrap errCacheUnsupported")
		}
	})

	t.Run("chatgpt omits retention by default and falls back if explicitly configured", func(t *testing.T) {
		var seen []string
		c := chatGPTFixtureClient(t, func(r *http.Request) string {
			var body map[string]any
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Fatal(err)
			}
			ret, _ := body["prompt_cache_retention"].(string)
			seen = append(seen, ret)
			return completedEvent(responseAnswer)
		})
		c.PromptCache = true
		c.PromptCacheKey = "quasar-bridge-voice-v1"
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 1 || seen[0] != "" {
			t.Fatalf("chatgpt default sent prompt_cache_retention = %v, want omitted", seen)
		}

		// When explicitly enabled on chatgpt and rejected with 400, clean fallback succeeds.
		calls := 0
		c.PromptCacheRetention = "24h"
		c.HTTP = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			var body map[string]any
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Fatal(err)
			}
			if body["prompt_cache_retention"] != nil {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"param":"prompt_cache_retention","code":"unknown_parameter","message":"Unknown parameter: 'prompt_cache_retention'."}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
			}, nil
		})}
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
			t.Fatalf("explicit chatgpt retention fallback failed: %v", err)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
	})

	t.Run("text.verbosity and search_context_size fall back safely on 400 and cache rejection", func(t *testing.T) {
		var calls int
		c := testResponses(t, func(r map[string]any) (int, string) {
			calls++
			if text, ok := r["text"].(map[string]any); ok && text["verbosity"] != nil {
				return http.StatusBadRequest, `{"error":{"param":"text.verbosity","code":"unsupported_parameter","message":"Unsupported parameter: text.verbosity"}}`
			}
			if tools, ok := r["tools"].([]any); ok {
				for _, raw := range tools {
					if m, ok := raw.(map[string]any); ok && m["search_context_size"] != nil {
						return http.StatusBadRequest, `{"error":{"param":"tools[0].search_context_size","code":"unknown_parameter","message":"Unknown parameter: 'tools[0].search_context_size'."}}`
					}
				}
			}
			return http.StatusOK, responseOK
		})
		c.HostedTools = []string{"web_search"}
		c.TextVerbosity = "low"
		c.SearchContextSize = "low"
		c.Efforts = LoadEffortCache("")

		// Turn 1: drops text.verbosity (1) -> drops search_context_size (2) -> succeeds (3).
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "курс"}}, false); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		if calls != 3 {
			t.Fatalf("turn 1 calls = %d, want 3", calls)
		}
		// Turn 2: both rejections cached -> succeeds on attempt 1!
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "погода"}}, false); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		if calls != 4 {
			t.Fatalf("total calls = %d, want 4 (cached rejections on turn 2)", calls)
		}
	})
}

func TestRound2OptionalParamFallbacksAndCatalogStepDown(t *testing.T) {
	t.Run("#4A prompt_cache_key rejection is cached in Efforts", func(t *testing.T) {
		var sawKey []bool
		c := testResponses(t, func(r map[string]any) (int, string) {
			hasKey := r["prompt_cache_key"] != nil
			sawKey = append(sawKey, hasKey)
			if hasKey {
				return http.StatusBadRequest, `{"error":{"param":"prompt_cache_key","code":"unsupported_parameter","message":"Unsupported parameter: prompt_cache_key"}}`
			}
			return http.StatusOK, responseOK
		})
		c.PromptCache = true
		c.PromptCacheKey = "quasar-bridge-voice-v1"
		c.Efforts = LoadEffortCache("")

		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "again"}}, false); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		// Turn 1: true (400) -> false (200); Turn 2: false (200) directly (ZERO repeat 400).
		if len(sawKey) != 3 || !sawKey[0] || sawKey[1] || sawKey[2] {
			t.Fatalf("sawKey = %v, want [true false false]", sawKey)
		}
	})

	t.Run("#4B param text without verbosity word triggers text.verbosity fallback", func(t *testing.T) {
		calls := 0
		c := testResponses(t, func(r map[string]any) (int, string) {
			calls++
			if r["text"] != nil {
				return http.StatusBadRequest, `{"error":{"param":"text","code":"unsupported_parameter","message":"Unsupported parameter"}}`
			}
			return http.StatusOK, responseOK
		})
		c.TextVerbosity = "low"
		c.Efforts = LoadEffortCache("")

		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "hi2"}}, false); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		if calls != 3 {
			t.Fatalf("calls = %d, want 3", calls)
		}
	})

	t.Run("#4C user_location rejection strips only UserLocation and caches", func(t *testing.T) {
		var sawLoc []bool
		var sawSearchCtx []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			hasLoc := false
			ctxSize := ""
			if tools, ok := r["tools"].([]any); ok {
				for _, raw := range tools {
					if m, ok := raw.(map[string]any); ok {
						if m["user_location"] != nil {
							hasLoc = true
						}
						ctxSize, _ = m["search_context_size"].(string)
					}
				}
			}
			sawLoc = append(sawLoc, hasLoc)
			sawSearchCtx = append(sawSearchCtx, ctxSize)
			if hasLoc {
				return http.StatusBadRequest, `{"error":{"param":"tools[0].user_location","code":"invalid_request_error","message":"Missing required parameter: tools[0].user_location.country"}}`
			}
			return http.StatusOK, responseOK
		})
		c.HostedTools = []string{"web_search"}
		c.SearchContextSize = "low"
		c.WebSearchLocation = map[string]string{"type": "approximate", "timezone": "Europe/Moscow"}
		c.Efforts = LoadEffortCache("")

		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "погода"}}, false); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "курс"}}, false); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		if len(sawLoc) != 3 || !sawLoc[0] || sawLoc[1] || sawLoc[2] {
			t.Fatalf("sawLoc = %v, want [true false false]", sawLoc)
		}
		for i, sz := range sawSearchCtx {
			if sz != "low" {
				t.Fatalf("sawSearchCtx[%d] = %q, want low", i, sz)
			}
		}
	})

	t.Run("#4D structured non-classifier respects cached none rejection", func(t *testing.T) {
		var efforts []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			effort := ""
			if m, ok := r["reasoning"].(map[string]any); ok {
				effort, _ = m["effort"].(string)
			}
			efforts = append(efforts, effort)
			if effort == "none" {
				return http.StatusBadRequest, `{"error":{"param":"reasoning.effort","code":"invalid_value","message":"Invalid value: 'none'. Supported values are: 'low', 'medium', and 'high'."}}`
			}
			return http.StatusOK, responseOK
		})
		c.Efforts = LoadEffortCache("")
		c.recordEffortFor(c.Model, false, "none", -1)

		// Must step down to "low" on attempt 1 without sending "none" and triggering a 400!
		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "plan"}}, true); err != nil {
			t.Fatalf("structured call failed: %v", err)
		}
		if len(efforts) != 1 || efforts[0] != "low" {
			t.Fatalf("structured efforts = %v, want [low]", efforts)
		}
	})

	t.Run("#4E non-auto configured none checks catalog to avoid first-boot 400", func(t *testing.T) {
		var efforts []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			effort := ""
			if m, ok := r["reasoning"].(map[string]any); ok {
				effort, _ = m["effort"].(string)
			}
			efforts = append(efforts, effort)
			return http.StatusOK, responseOK
		})
		c.ReasoningEffort = "none"
		c.Efforts = LoadEffortCache("")
		c.rememberCatalog(c.Model, []string{"low", "medium", "high"})

		if _, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "привет"}}, false); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		if len(efforts) != 1 || efforts[0] != "low" {
			t.Fatalf("efforts = %v, want [low] (zero 400 on boot)", efforts)
		}
	})

	t.Run("#205 FastAPI detail string and array trigger prompt_cache_retention fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"fastapi string detail", http.StatusBadRequest, `{"detail":"Unsupported parameter: prompt_cache_retention"}`},
			{"pydantic array detail", http.StatusUnprocessableEntity, `{"detail":[{"loc":["body","prompt_cache_retention"],"msg":"Extra inputs are not permitted","type":"extra_forbidden"}]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls := 0
				c := Client{
					API:                  "chatgpt",
					Model:                "gpt-6-luna",
					PromptCache:          true,
					PromptCacheKey:       "quasar-bridge-voice-v1",
					PromptCacheRetention: "24h",
					AccessToken:          func(context.Context) (string, error) { return "tok", nil },
					HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
						calls++
						var body map[string]any
						if err := json.UnmarshalRead(r.Body, &body); err != nil {
							t.Fatal(err)
						}
						if body["prompt_cache_retention"] != nil {
							return &http.Response{
								StatusCode: tc.status,
								Body:       io.NopCloser(strings.NewReader(tc.body)),
							}, nil
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
						}, nil
					})},
				}
				ans, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "hi"}}, false)
				if err != nil || ans != "Ответ" || calls != 2 {
					t.Fatalf("ans=%q err=%v calls=%d (want 2)", ans, err, calls)
				}
			})
		}
	})
}

func TestRound2StreamStallForceClosesConnKeepaliveAndPhase(t *testing.T) {
	t.Run("#5a postResponses force-closes stalled conn before retry", func(t *testing.T) {
		origPre, origWS, origInter := ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout
		ssePreDeltaIdleTimeout = 70 * time.Millisecond
		sseWebSearchIdleTimeout = 200 * time.Millisecond
		sseInterDeltaIdleTimeout = 70 * time.Millisecond
		defer func() {
			ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout = origPre, origWS, origInter
		}()

		inner := &trackingConn{}
		outer := &trackingConn{inner: inner}
		var attempts atomic.Int32
		var closedBeforeRetry atomic.Bool

		c := Client{
			API:         "chatgpt",
			Model:       "gpt-6-luna",
			AccessToken: func(context.Context) (string, error) { return "tok", nil },
			HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
						tr.GotConn(httptrace.GotConnInfo{Reused: true, Conn: outer})
					}
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = io.WriteString(pw, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n")
						<-r.Context().Done()
					}()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       pr,
					}, nil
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
		if err != nil || ans != "Ответ" || attempts.Load() != 2 {
			t.Fatalf("ans=%q err=%v attempts=%d", ans, err, attempts.Load())
		}
		if !closedBeforeRetry.Load() {
			t.Fatalf("stalled stream conn was not force-closed before retry (outer=%v/%v inner=%v/%v)",
				outer.deadlineSet.Load(), outer.closed.Load(), inner.deadlineSet.Load(), inner.closed.Load())
		}
	})

	t.Run("#5b keepalive comments and blank lines do not reset idle timer", func(t *testing.T) {
		origPre, origWS, origInter, origMax := ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout, ssePreDeltaMaxTimeout
		ssePreDeltaIdleTimeout = 90 * time.Millisecond
		sseWebSearchIdleTimeout = 200 * time.Millisecond
		sseInterDeltaIdleTimeout = 90 * time.Millisecond
		ssePreDeltaMaxTimeout = 2 * time.Second
		defer func() {
			ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout, ssePreDeltaMaxTimeout = origPre, origWS, origInter, origMax
		}()

		var attempts atomic.Int32
		c := Client{
			API:         "chatgpt",
			Model:       "gpt-6-luna",
			AccessToken: func(context.Context) (string, error) { return "tok", nil },
			HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						ticker := time.NewTicker(25 * time.Millisecond)
						defer ticker.Stop()
						for {
							select {
							case <-r.Context().Done():
								return
							case <-ticker.C:
								if _, err := io.WriteString(pw, ": keepalive\n\n"); err != nil {
									return
								}
							}
						}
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
		if err != nil || ans != "Ответ" || attempts.Load() != 2 {
			t.Fatalf("ans=%q err=%v attempts=%d", ans, err, attempts.Load())
		}
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Fatalf("keepalive loop prevented stall timeout: took %v", elapsed)
		}
	})

	t.Run("#5b bounded pre-delta deadline caps endless commentary deltas", func(t *testing.T) {
		origPre, origWS, origInter, origMax := ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout, ssePreDeltaMaxTimeout
		ssePreDeltaIdleTimeout = 80 * time.Millisecond
		sseWebSearchIdleTimeout = 120 * time.Millisecond
		sseInterDeltaIdleTimeout = 80 * time.Millisecond
		ssePreDeltaMaxTimeout = 160 * time.Millisecond
		defer func() {
			ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout, ssePreDeltaMaxTimeout = origPre, origWS, origInter, origMax
		}()

		var attempts atomic.Int32
		c := Client{
			API:         "chatgpt",
			Model:       "gpt-6-luna",
			AccessToken: func(context.Context) (string, error) { return "tok", nil },
			HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = io.WriteString(pw, "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"commentary\"}}\n\n")
						ticker := time.NewTicker(25 * time.Millisecond)
						defer ticker.Stop()
						for {
							select {
							case <-r.Context().Done():
								return
							case <-ticker.C:
								if _, err := io.WriteString(pw, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"...\"}\n\n"); err != nil {
									return
								}
							}
						}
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
		if err != nil || ans != "Ответ" || attempts.Load() != 2 {
			t.Fatalf("ans=%q err=%v attempts=%d", ans, err, attempts.Load())
		}
		if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
			t.Fatalf("endless commentary was not capped by preDeltaMax: took %v", elapsed)
		}
	})

	t.Run("#7A non-commentary phase streams deltas live matching responses.go", func(t *testing.T) {
		var deltas strings.Builder
		sse := strings.Join([]string{
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","phase":"commentary"}}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"скрыто"}`,
			``,
			`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","role":"assistant","phase":"answer"}}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"Живой ответ"}`,
			``,
			`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":"скрыто"}]},{"type":"message","role":"assistant","phase":"answer","status":"completed","content":[{"type":"output_text","text":"Живой ответ"}]}]}}`,
			``,
		}, "\n")

		c := chatGPTFixtureClient(t, func(*http.Request) string { return sse })
		ctx := WithTextDelta(t.Context(), func(s string) { deltas.WriteString(s) })
		ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "тест"}}, false)
		if err != nil || ans != "Живой ответ" || deltas.String() != "Живой ответ" {
			t.Fatalf("ans=%q deltas=%q err=%v", ans, deltas.String(), err)
		}
	})
}
