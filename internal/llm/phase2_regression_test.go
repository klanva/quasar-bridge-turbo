package llm

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeterministicJSONAndSortedToolsCacheKey(t *testing.T) {
	var rawBodies [][]byte
	var rejectCache atomic.Bool
	rejectCache.Store(false)

	c := Client{
		API:            "responses",
		BaseURL:        "https://example.invalid",
		Model:          "gpt-test",
		PromptCacheKey: "quasar-bridge-voice-v1",
		HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			rawBodies = append(rawBodies, raw)
			if rejectCache.Load() && bytes.Contains(raw, []byte(`"prompt_cache_key"`)) {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"param":"prompt_cache_key","code":"unsupported_parameter","message":"Unsupported parameter: prompt_cache_key"}}`)),
				}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(responseOK))}, nil
		})},
	}

	toolsA := []Tool{
		{Type: "function", Function: Function{Name: "z_tool", Parameters: map[string]any{"b": 2, "a": 1}}},
		{Type: "function", Function: Function{Name: "a_tool", Parameters: map[string]any{"y": 2, "x": 1}}},
	}
	toolsB := []Tool{toolsA[1], toolsA[0]}

	if _, err := c.Chat(t.Context(), []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}}, toolsA); err != nil {
		t.Fatal(err)
	}
	if toolsA[0].Function.Name != "z_tool" {
		t.Fatal("caller tools slice was mutated")
	}
	if _, err := c.Chat(t.Context(), []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}}, toolsB); err != nil {
		t.Fatal(err)
	}
	if len(rawBodies) != 2 || !bytes.Equal(rawBodies[0], rawBodies[1]) {
		t.Fatalf("shuffled tools produced different JSON:\n1: %s\n2: %s", rawBodies[0], rawBodies[1])
	}
	if !bytes.Contains(rawBodies[0], []byte(`"prompt_cache_key":"quasar-bridge-voice-v1"`)) {
		t.Fatalf("missing prompt_cache_key in %s", rawBodies[0])
	}

	// Explicit PromptCacheKey must also fall back cleanly if rejected with 400.
	rejectCache.Store(true)
	before := len(rawBodies)
	if _, err := c.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}}, toolsA); err != nil {
		t.Fatalf("expected fallback retry on prompt_cache_key rejection, got %v", err)
	}
	if len(rawBodies)-before != 2 || bytes.Contains(rawBodies[len(rawBodies)-1], []byte(`"prompt_cache_key"`)) {
		t.Fatalf("prompt_cache_key fallback failed: calls=%d last=%s", len(rawBodies)-before, rawBodies[len(rawBodies)-1])
	}
}

func TestUnlistedModelEffortCatalog(t *testing.T) {
	c := Client{
		API:         "chatgpt",
		Model:       "gpt-6-luna",
		Efforts:     LoadEffortCache(""),
		AccessToken: func(context.Context) (string, error) { return "fixture", nil },
		HTTP: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			body := `{"models":[` +
				`{"slug":"gpt-5.4","display_name":"GPT-5.4","visibility":"list","supported_reasoning_levels":[{"effort":"medium"},{"effort":"low"}]},` +
				`{"slug":"gpt-6-luna","display_name":"GPT-6 Luna","visibility":"hidden","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]},` +
				`{"slug":"custom-string-levels","visibility":"hide","supported_reasoning_levels":["minimal","medium"]}` +
				`]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	}

	visible, err := c.Models(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 1 || visible[0].ID != "gpt-5.4" {
		t.Fatalf("visible models leaked unlisted entries: %+v", visible)
	}
	if got, src := c.chooseEffort("gpt-6-luna", "", true); got != "low" || src != "catalog" {
		t.Fatalf("gpt-6-luna effort = %q/%s, want low/catalog", got, src)
	}
	if got, src := c.chooseEffort("custom-string-levels", "", true); got != "minimal" || src != "catalog" {
		t.Fatalf("custom-string-levels effort = %q/%s, want minimal/catalog", got, src)
	}
	classifier := c
	classifier.Classifier = true
	if got, src := classifier.chooseEffort("gpt-6-luna", "auto", true); got != "low" || src != "catalog" {
		t.Fatalf("gpt-6-luna classifier effort = %q/%s, want low/catalog", got, src)
	}
}

func TestInvalidValueEffortFallbackAndNoWebSearchPoisoning(t *testing.T) {
	t.Run("invalid_value falls back none->low->nil and caches without hosted tools", func(t *testing.T) {
		var efforts []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			effort := ""
			if m, ok := r["reasoning"].(map[string]any); ok {
				effort, _ = m["effort"].(string)
			}
			efforts = append(efforts, effort)
			if r["reasoning"] != nil {
				return http.StatusBadRequest, `{"error":{"param":"reasoning.effort","code":"invalid_value","message":"Invalid value: 'none'. Supported values are: 'medium', and 'high'."}}`
			}
			return http.StatusOK, responseOK
		})
		c.Efforts = LoadEffortCache("")
		for range 2 {
			if _, err := c.Complete(WithSimpleRequest(t.Context()), nil, false); err != nil {
				t.Fatal(err)
			}
		}
		// Turn 1: try none (400) -> low (400) -> nil (200) = 3 calls.
		// Turn 2: remembers both rejections -> sends nil directly = 1 call. Total = 4.
		if len(efforts) != 4 || efforts[0] != "none" || efforts[1] != "low" || efforts[2] != "" || efforts[3] != "" {
			t.Fatalf("efforts = %v, want [none low \"\" \"\"]", efforts)
		}
	})

	t.Run("web_search proactively clamps to low and isolates rejection cache from non-hosted turns", func(t *testing.T) {
		var efforts []string
		c := testResponses(t, func(r map[string]any) (int, string) {
			effort := ""
			if m, ok := r["reasoning"].(map[string]any); ok {
				effort, _ = m["effort"].(string)
			}
			efforts = append(efforts, effort)
			hasTools := r["tools"] != nil
			if hasTools && effort == "none" {
				return http.StatusBadRequest, `{"error":{"code":"unsupported_value","message":"Web search is not supported with reasoning effort none"}}`
			}
			return http.StatusOK, responseOK
		})
		c.HostedTools = []string{"web_search"}
		c.Efforts = LoadEffortCache("")

		// Turn 1: hosted web_search active -> proactively clamped to "low" on attempt 1 (ZERO 400 roundtrips!).
		if _, err := c.Complete(WithSimpleRequest(t.Context()), []Message{{Role: "user", Content: "курс доллара"}}, false); err != nil {
			t.Fatalf("web_search turn failed: %v", err)
		}
		// Turn 2: WithoutHostedTools -> effort="none" is sent directly.
		if _, err := c.Complete(WithoutHostedTools(WithSimpleRequest(t.Context())), []Message{{Role: "user", Content: "привет"}}, false); err != nil {
			t.Fatalf("non-web turn failed: %v", err)
		}
		if len(efforts) != 2 || efforts[0] != "low" || efforts[1] != "none" {
			t.Fatalf("efforts sequence = %v, want [low none]", efforts)
		}
	})
}

func TestCompareEffortsSavesPartialResultsOnSingleModeFailure(t *testing.T) {
	c := testResponses(t, func(req map[string]any) (int, string) {
		effort := ""
		if v, ok := req["reasoning"].(map[string]any); ok {
			effort, _ = v["effort"].(string)
		}
		switch effort {
		case "none":
			return http.StatusBadRequest, `{"error":{"param":"reasoning.effort","code":"invalid_value","message":"Invalid value: 'none'. Supported values are: 'low', 'medium', and 'high'."}}`
		case "minimal":
			return http.StatusInternalServerError, `{"error":{"message":"transient failure"}}`
		default:
			if stream, _ := req["stream"].(bool); stream {
				return http.StatusOK, completedEvent(responseOK)
			}
			return http.StatusOK, responseOK
		}
	})
	c.Efforts = LoadEffortCache("")
	report, err := c.CompareEfforts(t.Context(), "sys", []EffortTrial{{Prompt: "a"}, {Prompt: "b"}})
	if err != nil {
		t.Fatalf("expected partial results to succeed, got error: %v (report=%+v)", err, report)
	}
	if len(report.Rejected) != 1 || report.Rejected[0] != "none" {
		t.Fatalf("unexpected rejected modes: %+v", report.Rejected)
	}
	if len(report.Samples["low"]) != 2 || len(report.Samples["default"]) != 2 {
		t.Fatalf("missing surviving mode samples: %+v", report.Samples)
	}
	if _, poisoned := c.Efforts.profiles[c.effortKey(c.Model)].Millis["minimal"]; poisoned {
		t.Fatalf("transient 500 mode must not enter cache profile: %+v", c.Efforts.profiles[c.effortKey(c.Model)])
	}
}

func TestSSECommentaryFilterWithIdleWatchdogAndTelemetry(t *testing.T) {
	t.Run("commentary suppressed while final answer streams with cache telemetry", func(t *testing.T) {
		var deltas strings.Builder
		var doneCount atomic.Int32
		var wsCount atomic.Int32
		var gotTel ResponseTelemetry

		completedPayload := `{"status":"completed","output":[` +
			`{"type":"web_search_call","id":"ws_1","status":"completed"},` +
			`{"type":"message","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":"Ищу информацию..."}]},` +
			`{"type":"message","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","text":"Готово!"}]}` +
			`],"usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":960,"cache_write_tokens":240}}}`

		sse := strings.Join([]string{
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"web_search_call","status":"in_progress"}}`,
			``,
			`data: {"type":"response.web_search_call.completed","output_index":0}`,
			``,
			`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","role":"assistant","phase":"commentary"}}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"Ищу информацию..."}`,
			``,
			`data: {"type":"response.output_text.done","text":"Ищу информацию..."}`,
			``,
			`data: {"type":"response.output_item.added","output_index":2,"item":{"type":"message","role":"assistant","phase":"final_answer"}}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"Готово!"}`,
			``,
			`data: {"type":"response.output_text.done","text":"Готово!"}`,
			``,
			`data: {"type":"response.completed","response":` + completedPayload + `}`,
			``,
		}, "\n")

		c := chatGPTFixtureClient(t, func(*http.Request) string { return sse })
		ctx := WithTextDelta(t.Context(), func(s string) { deltas.WriteString(s) })
		ctx = WithTextDone(ctx, func() { doneCount.Add(1) })
		ctx = WithWebSearchStart(ctx, func() { wsCount.Add(1) })
		ctx = WithResponseTelemetry(ctx, func(m ResponseTelemetry) { gotTel = m })

		ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "проверь"}}, false)
		if err != nil {
			t.Fatal(err)
		}
		if ans != "Готово!" || deltas.String() != "Готово!" || doneCount.Load() != 1 || wsCount.Load() != 1 {
			t.Fatalf("ans=%q deltas=%q done=%d ws=%d", ans, deltas.String(), doneCount.Load(), wsCount.Load())
		}
		if gotTel.InputTokens != 1200 || gotTel.CachedTokens != 960 || !gotTel.CacheReported || gotTel.CacheWriteTokens != 240 || !gotTel.CacheWriteReported || gotTel.WebSearchCalls != 1 {
			t.Fatalf("unexpected telemetry: %+v", gotTel)
		}
	})

	t.Run("stall during commentary still triggers pre-delta retry", func(t *testing.T) {
		origPre, origWS, origInter := ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout
		ssePreDeltaIdleTimeout = 70 * time.Millisecond
		sseWebSearchIdleTimeout = 200 * time.Millisecond
		sseInterDeltaIdleTimeout = 70 * time.Millisecond
		defer func() {
			ssePreDeltaIdleTimeout, sseWebSearchIdleTimeout, sseInterDeltaIdleTimeout = origPre, origWS, origInter
		}()

		var attempts atomic.Int32
		var spoken strings.Builder
		c := Client{
			API:         "chatgpt",
			Model:       "fixture",
			AccessToken: func(context.Context) (string, error) { return "tok", nil },
			HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = io.WriteString(pw, "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"commentary\"}}\n\n")
						_, _ = io.WriteString(pw, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"thinking...\"}\n\n")
						<-r.Context().Done()
					}()
					return &http.Response{StatusCode: http.StatusOK, Body: pr}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(completedEvent(responseAnswer)))}, nil
			})},
		}

		ctx := WithTextDelta(t.Context(), func(s string) { spoken.WriteString(s) })
		ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "ping"}}, false)
		if err != nil || ans != "Ответ" || attempts.Load() != 2 || spoken.Len() != 0 {
			t.Fatalf("ans=%q err=%v attempts=%d spoken=%q", ans, err, attempts.Load(), spoken.String())
		}
	})
}

// Sanity check that response marshaling produces valid deterministic JSON.
func TestResponsesRequestStructDeterministic(t *testing.T) {
	req := responsesRequest{
		Model: "gpt-test",
		Input: []responsesInputItem{{role: "developer", content: "sys"}, {role: "user", content: "hi"}},
		Tools: []any{responsesWebSearchTool{Type: "web_search", UserLocation: map[string]string{"city": "Moscow", "country": "RU", "type": "approximate"}}},
	}
	first, err := json.Marshal(&req, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		got, err := json.Marshal(&req, json.Deterministic(true))
		if err != nil || !bytes.Equal(first, got) {
			t.Fatalf("non-deterministic responsesRequest JSON: %v", err)
		}
	}
}
