package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestReadResponseStreamFastPathEdgeCases(t *testing.T) {
	var got strings.Builder
	var doneCalls int
	stream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"r1","status":"in_progress"}}`,
		``,
		`data: {"type":"response.in_progress","response":{"id":"r1","status":"in_progress"}}`,
		``,
		`data: {"type":"response.output_text.delta","delta":"\u041f\u0440\u0438\u0432\u0435\u0442, \"мир\"!\n"}`,
		``,
		`data: {"type":"response.output_text.delta","delta":"Всё быстро."}`,
		``,
		`data: {"type":"response.output_text.done","text":"Привет, \"мир\"!\nВсё быстро."}`,
		``,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Привет, \"мир\"!\nВсё быстро."}]}]}}`,
		``,
	}, "\n")
	raw, err := readResponseStreamWithCallbacks(strings.NewReader(stream), func(d string) {
		got.WriteString(d)
	}, func() {
		doneCalls++
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.String() != "Привет, \"мир\"!\nВсё быстро." {
		t.Fatalf("deltas = %q", got.String())
	}
	if doneCalls != 1 {
		t.Fatalf("doneCalls = %d, want 1", doneCalls)
	}
	if !strings.Contains(string(raw), `"status":"completed"`) {
		t.Fatalf("unexpected completed payload: %s", raw)
	}

	// Malformed JSON inside a delta event must still be rejected.
	bad := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\" trailing}\n\n"
	if _, err := readResponseStreamWithCallbacks(strings.NewReader(bad), nil, nil); err == nil {
		t.Fatal("expected error on malformed delta JSON")
	}

	// Escaped key/type and nested "error":null in response.created must work identically.
	edgeStream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"r1","status":"in_progress","error":null}}`,
		``,
		`data: {"\u0074ype":"response.output_text.delta","delta":"ok"}`,
		``,
		`data: {"delta":"!","type":"response.output_text.delta"}`,
		``,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok!"}]}]}}`,
		``,
	}, "\n")
	var edgeGot strings.Builder
	if _, err := readResponseStreamWithCallbacks(strings.NewReader(edgeStream), func(d string) { edgeGot.WriteString(d) }, nil); err != nil {
		t.Fatalf("edgeStream failed: %v", err)
	}
	if edgeGot.String() != "ok!" {
		t.Fatalf("edgeStream deltas = %q, want %q", edgeGot.String(), "ok!")
	}
}

func BenchmarkReadResponseStream(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n")
	sb.WriteString("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n")
	for i := range 60 {
		fmt.Fprintf(&sb, "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"слово%d \"}\n\n", i)
	}
	sb.WriteString("data: {\"type\":\"response.output_text.done\",\"text\":\"готово\"}\n\n")
	sb.WriteString("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"готово\"}]}]}}\n\n")
	payload := sb.String()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := readResponseStreamWithCallbacks(strings.NewReader(payload), func(string) {}, func() {}); err != nil {
			b.Fatal(err)
		}
	}
}

type benchRoundTripper func(*http.Request) (*http.Response, error)

func (f benchRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func buildRealOpenAISSEPayload() string {
	var sb strings.Builder
	// Realistic response.created and response.in_progress frames containing "error":null and metadata.
	sb.WriteString(`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_01","object":"response","created_at":1740000000,"status":"in_progress","error":null,"incomplete_details":null,"instructions":"Вы — голосовой ассистент на умной колонке. Отвечайте кратко, живо и естественно по-русски.","max_output_tokens":null,"model":"gpt-6-luna","output":[],"parallel_tool_calls":true,"reasoning":{"effort":"low","summary":null},"store":false,"temperature":1.0,"text":{"format":{"type":"text"},"verbosity":"low"},"tool_choice":"auto","tools":[{"type":"web_search","search_context_size":"low"}],"top_p":1.0,"truncation":"disabled","usage":null,"user":null,"metadata":{}}}` + "\n\n")
	sb.WriteString(`data: {"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_01","object":"response","created_at":1740000000,"status":"in_progress","error":null,"incomplete_details":null,"model":"gpt-6-luna","output":[],"parallel_tool_calls":true,"store":false,"text":{"format":{"type":"text"},"verbosity":"low"},"tool_choice":"auto","tools":[{"type":"web_search","search_context_size":"low"}]}}` + "\n\n")
	sb.WriteString(`data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}` + "\n\n")
	sb.WriteString(`data: {"type":"response.content_part.added","sequence_number":3,"item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}` + "\n\n")
	var full strings.Builder
	for i := range 60 {
		tok := fmt.Sprintf("слово%d ", i)
		full.WriteString(tok)
		fmt.Fprintf(&sb, "data: {\"type\":\"response.output_text.delta\",\"sequence_number\":%d,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":%q}\n\n", i+4, tok)
	}
	finalText := full.String()
	fmt.Fprintf(&sb, "data: {\"type\":\"response.output_text.done\",\"sequence_number\":64,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":%q}\n\n", finalText)
	fmt.Fprintf(&sb, "data: {\"type\":\"response.output_item.done\",\"sequence_number\":65,\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q,\"annotations\":[]}]}}\n\n", finalText)
	fmt.Fprintf(&sb, "data: {\"type\":\"response.completed\",\"sequence_number\":66,\"response\":{\"id\":\"resp_01\",\"object\":\"response\",\"status\":\"completed\",\"error\":null,\"incomplete_details\":null,\"model\":\"gpt-6-luna\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q,\"annotations\":[]}]}],\"usage\":{\"input_tokens\":1420,\"input_tokens_details\":{\"cached_tokens\":1024},\"output_tokens\":84,\"total_tokens\":1504}}}\n\n", finalText)
	return sb.String()
}

func BenchmarkReadResponseStreamRealOpenAI(b *testing.B) {
	payload := buildRealOpenAISSEPayload()
	c := &Client{
		API:               "chatgpt",
		Model:             "gpt-6-luna",
		ReasoningEffort:   "low",
		TextVerbosity:     "low",
		PromptCacheKey:    "quasar-bridge-voice-v1",
		HostedTools:       []string{"web_search"},
		SearchContextSize: "low",
		WebSearchLocation: map[string]string{"type": "approximate", "country": "RU", "city": "Moscow", "timezone": "Europe/Moscow"},
		AccessToken:       func(context.Context) (string, error) { return "bench-token", nil },
		HTTP: &http.Client{Transport: benchRoundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(payload)),
			}, nil
		})},
	}
	msgs := []Message{
		{Role: "system", Content: "Отвечай кратко и по делу."},
		{Role: "user", Content: "Какая сегодня погода в Москве?"},
	}
	ctx := WithTextDelta(b.Context(), func(string) {})
	ctx = WithTextDone(ctx, func() {})
	ctx = WithResponseTelemetry(ctx, func(ResponseTelemetry) {})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ans, err := c.Complete(ctx, msgs, false)
		if err != nil || ans == "" {
			b.Fatal(err)
		}
	}
}

func BenchmarkResponsesRequestMarshal(b *testing.B) {
	errStop := errors.New("bench-stop")
	c := &Client{
		API:               "chatgpt",
		Model:             "gpt-6-luna",
		ReasoningEffort:   "low",
		TextVerbosity:     "low",
		PromptCacheKey:    "quasar-bridge-voice-v1",
		HostedTools:       []string{"web_search"},
		SearchContextSize: "low",
		WebSearchLocation: map[string]string{"type": "approximate", "country": "RU", "city": "Moscow", "timezone": "Europe/Moscow"},
		AccessToken:       func(context.Context) (string, error) { return "bench-token", nil },
		HTTP: &http.Client{Transport: benchRoundTripper(func(r *http.Request) (*http.Response, error) {
			return nil, errStop
		})},
	}
	msgs := []Message{
		{Role: "system", Content: "Вы голосовой ассистент. Отвечайте коротко, без markdown и ссылок."},
		{Role: "user", Content: "Привет, как дела?"},
		{Role: "assistant", Content: "Всё отлично! Чем помочь?"},
		{Role: "user", Content: "Сколько времени лететь до Сочи?"},
		{Role: "assistant", Content: "Из Москвы примерно три с половиной часа."},
		{Role: "user", Content: "А какая там сейчас погода?"},
	}
	tools := []Tool{
		{
			Type: "function",
			Function: Function{
				Name:        "current_time",
				Description: "Get current local time",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = c.responses(ctx, msgs, false, tools)
	}
}

func BenchmarkValidateAnswer(b *testing.B) {
	clean := "Сегодня в Москве облачно с прояснениями, около двенадцати градусов тепла, ветер слабый западный. К вечеру возможен небольшой кратковременный дождь."
	markup := "Вот результат проверки: <think>нужно проверить инструмент</think>Сегодня в Москве двенадцать градусов."
	b.Run("CleanRussian", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := ValidateAnswer(clean); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("WithMarkup", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := ValidateAnswer(markup); err == nil {
				b.Fatal("expected markup error")
			}
		}
	})
}
