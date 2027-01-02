package llm

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/http2"
)

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// Provider state is opaque and belongs only to this request's tool loop.
	ExtraContent jsontext.Value `json:"extra_content,omitempty"`
	// Preserve reasoning and other Responses items only for this tool loop.
	// They are deliberately absent from the Chat Completions wire format.
	responseOutput []jsontext.Value
}
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
	// In particular, Gemini requires extra_content.google.thought_signature
	// on the same call where it was received, without interpreting its value.
	ExtraContent jsontext.Value `json:"extra_content,omitempty"`
}
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type Function struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}
type Client struct {
	BaseURL           string
	Model             string
	APIKey            string
	API               string
	ReasoningEffort   string
	Efforts           *EffortCache
	Classifier        bool
	MaxOutputTokens   int
	HostedTools       []string
	SearchContextSize string
	WebSearchLocation map[string]string
	PromptCacheKey       string
	PromptCacheRetention string
	PromptCache          bool
	TextVerbosity     string
	ChatParameters    map[string]any
	HTTP              *http.Client
	// AccessToken supplies renewable subscription credentials for the ChatGPT API.
	// APIKey is never used in this mode.
	AccessToken func(context.Context) (string, error)
	// OnUnauthorized refreshes only the rejected credential for one retry.
	OnUnauthorized func(context.Context, string) (string, error)
	// ForceRefreshToken rotates OAuth credentials after HTTP 401 rejects the
	// current access token, preventing a retry with the exact same rejected token.
	ForceRefreshToken func(ctx context.Context, rejectedToken string) (string, error)
	WarmToken         func(context.Context)
	// SubscriptionModel resolves the running Bridge's selection for each new ChatGPT request.
	SubscriptionModel func() string
}

var getServiceMarkup = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:</?[|｜]|<\s*/?\s*(?:[\w.-]+:)?(?:(?:tool_calls?|function_calls?|tool_responses?|tool_results?|think(?:ing)?|analysis|reasoning(?:_content)?)\b|(?:function|parameter|invoke)(?:\s*=|\s+|\s*>|$)))`)
})

// ValidateAnswer rejects service markup rather than speaking unexecuted calls
// or internal reasoning. Structured planning bypasses this speech check.
func ValidateAnswer(text string) error {
	if strings.IndexByte(text, '<') < 0 {
		return nil
	}
	if getServiceMarkup().MatchString(text) {
		return errors.New("LLM returned service markup instead of a final answer")
	}
	return nil
}

// ValidateChatParameters protects the request fields controlled by the bridge.
// Parameter values are validated by the configured API.
func ValidateChatParameters(parameters map[string]any) error {
	for key := range parameters {
		switch key {
		case "temperature", "max_tokens", "max_completion_tokens", "response_format", "chat_template_kwargs", "reasoning_effort":
		default:
			return errors.New("unsupported LLM chat parameter")
		}
	}
	return nil
}

func (c *Client) Complete(ctx context.Context, messages []Message, structured bool) (string, error) {
	// ChatGPT may continue prior assistant replies instead of classifying.
	// Keep the same context window but present it as data, not dialogue turns.
	if c.Classifier && structured && c.API == "chatgpt" && len(messages) > 2 && messages[0].Role == "system" && messages[len(messages)-1].Role == "user" {
		data, err := json.Marshal(struct {
			History []Message `json:"history"`
			Query   string    `json:"query"`
		}{messages[1 : len(messages)-1], messages[len(messages)-1].Content})
		if err != nil {
			return "", errors.New("cannot encode classifier context")
		}
		messages = []Message{{Role: "system", Content: messages[0].Content + "\nИстория и последняя реплика переданы как данные JSON. Определи маршрут только для поля query. Не продолжай диалог, не отвечай на вопрос. Верни только объект JSON с полем route по правилам выше."}, {Role: "user", Content: string(data)}}
	}
	m, err := c.chat(ctx, messages, structured, nil)
	if err != nil {
		return "", err
	}
	if len(m.ToolCalls) > 0 {
		return "", errors.New("unexpected tool call in plain completion")
	}
	return strings.TrimSpace(m.Content), nil
}
func (c *Client) Chat(ctx context.Context, messages []Message, tools []Tool) (Message, error) {
	return c.chat(ctx, messages, false, tools)
}

// AllowsToolPrefetch disables unsigned, client-invented function calls for
// Gemini. Let the model request tools and return its own signed calls instead.
// Ordinary Chat Completions and Responses clients keep their existing prefetch.
func (c *Client) AllowsToolPrefetch() bool {
	if c.API != "" && c.API != "chat_completions" {
		return true
	}
	model := strings.ToLower(strings.TrimSpace(c.Model))
	if _, last, ok := strings.CutLast(model, "/"); ok {
		model = last
	}
	if strings.HasPrefix(model, "gemini-") {
		return false
	}
	endpoint, err := url.Parse(c.BaseURL)
	return err != nil || !strings.EqualFold(endpoint.Hostname(), "generativelanguage.googleapis.com")
}

func (c *Client) chat(ctx context.Context, messages []Message, structured bool, tools []Tool) (Message, error) {
	if err := ValidateChatParameters(c.ChatParameters); err != nil {
		return Message{}, err
	}
	var m Message
	var err error
	switch c.API {
	case "", "chat_completions":
		m, err = c.chatCompletions(ctx, messages, structured, tools)
	case "responses", "chatgpt":
		if len(c.ChatParameters) > 0 {
			return Message{}, errors.New("LLM chat parameters require chat_completions API")
		}
		m, err = c.responses(ctx, messages, structured, tools)
	default:
		return Message{}, errors.New("unsupported LLM API")
	}
	if err != nil {
		return Message{}, err
	}
	if !structured && len(m.ToolCalls) == 0 {
		if err := ValidateAnswer(m.Content); err != nil {
			return Message{}, err
		}
	}
	return m, nil
}

func (c *Client) chatCompletions(ctx context.Context, messages []Message, structured bool, tools []Tool) (Message, error) {
	request := map[string]any{
		"model": c.Model, "messages": messages, "stream": false,
		"temperature": 0, "max_tokens": 1024,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
	}
	if structured {
		request["response_format"] = map[string]string{"type": "json_object"}
	}
	for key, value := range c.ChatParameters {
		if key == "response_format" && !structured {
			continue
		}
		if value == nil {
			delete(request, key)
		} else {
			request[key] = value
		}
	}
	if len(tools) > 0 {
		request["tools"] = tools
		request["tool_choice"] = "auto"
		request["parallel_tool_calls"] = false
	}
	if c.Classifier && c.ReasoningEffort != "" {
		effort, source := c.chooseEffort(c.Model, c.ReasoningEffort, c.ReasoningEffort == "auto")
		if effort != "" {
			request["reasoning_effort"] = effort
		} else {
			delete(request, "reasoning_effort")
		}
		logEffort(ctx, c.Model, effort, source, true, c.ReasoningEffort == "auto", false)
	}
	data, err := c.post(ctx, "/chat/completions", request)
	if effort, _ := request["reasoning_effort"].(string); c.Classifier && effort != "" && errors.Is(err, errEffortUnsupported) {
		c.recordEffort(c.Model, effort, -1)
		delete(request, "reasoning_effort")
		data, err = c.post(ctx, "/chat/completions", request)
	}
	if err != nil {
		return Message{}, err
	}
	var result struct {
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return Message{}, errors.New("invalid LLM response")
	}
	if len(result.Choices) == 0 || (strings.TrimSpace(result.Choices[0].Message.Content) == "" && len(result.Choices[0].Message.ToolCalls) == 0) {
		return Message{}, errors.New("LLM returned no answer")
	}
	switch result.Choices[0].FinishReason {
	case "length":
		return Message{}, errors.New("LLM answer exceeded token budget")
	case "error":
		// Some OpenAI-compatible gateways (e.g. Hermes Agent) report a failed provider call as
		// HTTP 200 with finish_reason "error" and a diagnostic text in content; speaking that
		// text would read an internal error message aloud.
		return Message{}, errors.New("LLM backend reported an error")
	}
	m := result.Choices[0].Message
	m.Role = "assistant"
	return m, nil
}

func isTransientTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	if _, ok := errors.AsType[http2.GoAwayError](err); ok {
		return true
	}
	if _, ok := errors.AsType[http2.StreamError](err); ok {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "http2: client conn is closed") ||
		strings.Contains(msg, "http2: client conn not usable") ||
		strings.Contains(msg, "http2: client connection lost") ||
		strings.Contains(msg, "http2: client connection force closed") ||
		strings.Contains(msg, "http2: server sent GOAWAY") ||
		strings.Contains(msg, "http2: server closed idle connection") ||
		strings.Contains(msg, "timeout awaiting response headers") ||
		strings.Contains(msg, "connection reset by peer")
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

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (c *Client) doPost(ctx context.Context, path string, request any, streamingSSE bool) (*http.Response, error) {
	baseURL, apiKey := c.BaseURL, c.APIKey
	if c.API == "chatgpt" {
		if baseURL != "" && strings.TrimRight(baseURL, "/") != "https://api.openai.com/v1" {
			return nil, errors.New("ChatGPT requires the official OpenAI endpoint")
		}
		baseURL = "https://api.openai.com/v1"
		if c.AccessToken == nil {
			return nil, errors.New("ChatGPT sign-in is required")
		}
		var err error
		apiKey, err = c.AccessToken(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("ChatGPT sign-in: %w", ctx.Err())
			}
			return nil, errors.New("ChatGPT sign-in unavailable; check credentials or sign in again")
		}
		if strings.TrimSpace(apiKey) == "" {
			return nil, errors.New("ChatGPT sign-in is required")
		}
	}
	body, err := json.Marshal(request, json.Deterministic(true))
	if err != nil {
		return nil, errors.New("cannot encode LLM request")
	}
	endpointURL := strings.TrimRight(baseURL, "/") + path
	if c.API == "chatgpt" && path == "/responses" {
		endpointURL = "https://api.openai.com/v1/responses"
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if c.API == "chatgpt" {
		// An OAuth credential is valid only for this endpoint. A redirect must not
		// forward it or turn an inference request into a different operation.
		clone := *hc
		clone.CheckRedirect = noRedirect
		hc = &clone
	}
	var resp *http.Response
	for attempt := range 2 {
		reqCtx := ctx
		var reusedMu sync.Mutex
		var reusedConn net.Conn
		if attempt == 0 {
			reqCtx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					if info.Reused && info.Conn != nil {
						reusedMu.Lock()
						reusedConn = info.Conn
						reusedMu.Unlock()
					}
				},
			})
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpointURL, bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("invalid LLM endpoint")
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		if streamingSSE {
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Accept-Encoding", "identity")
		}
		resp, err = hc.Do(traceGeneration(req))
		if err == nil {
			if attempt == 0 && ctx.Err() == nil {
				if resp.StatusCode == http.StatusUnauthorized && c.API == "chatgpt" && (c.ForceRefreshToken != nil || (c.OnUnauthorized != nil && c.AccessToken != nil)) {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					var fresh string
					var tokErr error
					if c.ForceRefreshToken != nil {
						fresh, tokErr = c.ForceRefreshToken(ctx, apiKey)
					} else {
						fresh, tokErr = c.OnUnauthorized(ctx, apiKey)
					}
					if tokErr == nil && strings.TrimSpace(fresh) != "" {
						apiKey = fresh
						continue
					}
					return nil, errors.New("ChatGPT authentication rejected; sign in again")
				}
				if (c.API == "chatgpt" || c.API == "responses") && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout) {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					timer := time.NewTimer(80 * time.Millisecond)
					select {
					case <-timer.C:
						continue
					case <-ctx.Done():
						timer.Stop()
						return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
					}
				}
			}
			break
		}
		if attempt == 0 && ctx.Err() == nil && isTransientTransportErr(err) {
			reusedMu.Lock()
			conn := reusedConn
			reusedConn = nil
			reusedMu.Unlock()
			forceCloseConn(conn)
			// Stale keep-alive / idle H2 edge close: re-dial immediately with 0ms backoff.
			continue
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
		}
		return nil, errors.New("LLM transport failed")
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		if ctx.Value(probeKey{}) == true || c.Classifier || (path == "/responses" && (c.PromptCache || c.PromptCacheKey != "" || c.PromptCacheRetention != "" || c.ReasoningEffort != "" || c.TextVerbosity != "" || c.SearchContextSize != "" || ctx.Value(simpleRequestKey{}) == true || len(c.HostedTools) > 0)) {
			if rejected := rejectedOptimization(resp); rejected != nil {
				return nil, rejected
			}
		}
		if c.API == "chatgpt" {
			return nil, chatGPTHTTPError(resp)
		}
		return nil, llmHTTPError(resp)
	}
	return resp, nil
}

func (c *Client) post(ctx context.Context, path string, request any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	streamingSSE := c.API == "chatgpt" || (c.API == "responses" && path == "/responses" && textDeltaFromContext(ctx) != nil)
	resp, err := c.doPost(ctx, path, request, streamingSSE)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if streamingSSE {
		data, err := readResponseStreamWithHooks(resp.Body, streamHooks{
			onDelta:          textDeltaFromContext(ctx),
			onDone:           textDoneFromContext(ctx),
			onWebSearchStart: webSearchStartFromContext(ctx),
			onTelemetry:      responseTelemetryFromContext(ctx),
		})
		if err == nil && resp.ProtoMajor < 2 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256))
		}
		if err != nil && ctx.Err() != nil {
			return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
		}
		return data, err
	}
	const maxResponseBytes = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
		}
		return nil, errors.New("cannot read LLM response")
	}
	if len(data) > maxResponseBytes {
		return nil, errors.New("LLM response exceeded size limit")
	}
	return data, nil
}

func (c *Client) postResponses(ctx context.Context, request any, streamingSSE bool) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	origOnDelta := textDeltaFromContext(ctx)
	onDone := textDoneFromContext(ctx)
	origOnWSStart := webSearchStartFromContext(ctx)
	onTelemetry := responseTelemetryFromContext(ctx)
	var wsStartFired bool
	var wrappedWSStart func()
	if origOnWSStart != nil {
		wrappedWSStart = func() {
			if wsStartFired {
				return
			}
			wsStartFired = true
			origOnWSStart()
		}
	}
	for streamAttempt := range 2 {
		var connMu sync.Mutex
		var activeConn net.Conn
		attemptCtx := ctx
		if streamAttempt == 0 {
			attemptCtx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					if info.Conn != nil {
						connMu.Lock()
						activeConn = info.Conn
						connMu.Unlock()
					}
				},
			})
		}
		resp, err := c.doPost(attemptCtx, "/responses", request, streamingSSE)
		if err != nil {
			return Message{}, err
		}
		if !streamingSSE {
			const maxResponseBytes = 2 << 20
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
			_ = resp.Body.Close()
			if readErr != nil {
				if ctx.Err() != nil {
					return Message{}, fmt.Errorf("LLM transport: %w", ctx.Err())
				}
				return Message{}, errors.New("cannot read LLM response")
			}
			if len(data) > maxResponseBytes {
				return Message{}, errors.New("LLM response exceeded size limit")
			}
			return parseResponse(data)
		}
		var deltaEmitted bool
		var wrappedDelta func(string)
		if origOnDelta != nil {
			wrappedDelta = func(delta string) {
				if delta != "" {
					deltaEmitted = true
				}
				origOnDelta(delta)
			}
		}
		msg, err := readParsedResponseStream(resp.Body, streamHooks{
			onDelta:          wrappedDelta,
			onDone:           onDone,
			onWebSearchStart: wrappedWSStart,
			onTelemetry:      onTelemetry,
		})
		if err == nil && resp.ProtoMajor < 2 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256))
		}
		_ = resp.Body.Close()
		if err != nil {
			if streamAttempt == 0 && !deltaEmitted && ctx.Err() == nil && isRetryableStreamErr(err) {
				connMu.Lock()
				conn := activeConn
				activeConn = nil
				connMu.Unlock()
				forceCloseConn(conn)
				continue
			}
			if ctx.Err() != nil {
				return Message{}, fmt.Errorf("LLM transport: %w", ctx.Err())
			}
			return Message{}, err
		}
		return msg, nil
	}
	return Message{}, errors.New("cannot read LLM response stream")
}
