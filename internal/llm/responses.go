package llm

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"slices"
	"strings"
)

type withoutHostedToolsKey struct{}
type reasoningEffortKey struct{}

// WithoutHostedTools disables server-side tools for a single completion. It keeps
// the assistant's history privacy barrier and final-round limit effective.
func WithoutHostedTools(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutHostedToolsKey{}, true)
}

// WithReasoningEffort overrides the Responses API reasoning.effort for a single
// completion. Passing an empty string omits the reasoning field.
func WithReasoningEffort(ctx context.Context, effort string) context.Context {
	return context.WithValue(ctx, reasoningEffortKey{}, effort)
}

func reasoningEffortFromContext(ctx context.Context) (string, bool) {
	effort, ok := ctx.Value(reasoningEffortKey{}).(string)
	return effort, ok
}

var (
	includeEncryptedReasoning = []string{"reasoning.encrypted_content"}
	responsesBoolFalse        = false
	responsesTextJSONFormat   = &responsesText{Format: &responsesTextFormat{Type: "json_object"}}
	responsesCodeInterpreter  = responsesCodeInterpreterTool{
		Type:      "code_interpreter",
		Container: responsesContainerAuto{Type: "auto"},
	}
)

type responsesRequest struct {
	Model                string               `json:"model"`
	Input                []responsesInputItem `json:"input"`
	Stream               bool                 `json:"stream"`
	Store                bool                 `json:"store"`
	MaxOutputTokens      *int                 `json:"max_output_tokens,omitzero"`
	Include              []string             `json:"include,omitzero"`
	Reasoning            *responsesReasoning  `json:"reasoning,omitzero"`
	PromptCacheKey       string               `json:"prompt_cache_key,omitzero"`
	PromptCacheRetention string               `json:"prompt_cache_retention,omitzero"`
	Text                 *responsesText       `json:"text,omitzero"`
	Tools                []any                `json:"tools,omitzero"`
	ToolChoice           string               `json:"tool_choice,omitzero"`
	ParallelToolCalls    *bool                `json:"parallel_tool_calls,omitzero"`
}

type responsesReasoning struct {
	Effort string `json:"effort"`
}

type responsesTextFormat struct {
	Type string `json:"type"`
}

type responsesText struct {
	Format    *responsesTextFormat `json:"format,omitzero"`
	Verbosity string               `json:"verbosity,omitzero"`
}

type responsesFunctionTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	Strict      bool           `json:"strict"`
}

type responsesNamespaceTool struct {
	Type        string                  `json:"type"`
	Name        string                  `json:"name"`
	Description string                  `json:"description"`
	Tools       []responsesFunctionTool `json:"tools"`
}

type responsesWebSearchTool struct {
	Type              string            `json:"type"`
	SearchContextSize string            `json:"search_context_size,omitzero"`
	UserLocation      map[string]string `json:"user_location,omitempty"`
}

type responsesContainerAuto struct {
	Type string `json:"type"`
}

type responsesCodeInterpreterTool struct {
	Type      string                 `json:"type"`
	Container responsesContainerAuto `json:"container"`
}

type responsesInputItem struct {
	raw       jsontext.Value
	typ       string
	role      string
	content   string
	callID    string
	name      string
	arguments string
	namespace string
}

func (it responsesInputItem) MarshalJSONTo(enc *jsontext.Encoder) error {
	if len(it.raw) > 0 {
		return enc.WriteValue(it.raw)
	}
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	switch it.typ {
	case "function_call_output":
		if err := writeJSONStringKV(enc, "type", "function_call_output"); err != nil {
			return err
		}
		if err := writeJSONStringKV(enc, "call_id", it.callID); err != nil {
			return err
		}
		if err := writeJSONStringKV(enc, "output", it.content); err != nil {
			return err
		}
	case "function_call":
		if err := writeJSONStringKV(enc, "type", "function_call"); err != nil {
			return err
		}
		if err := writeJSONStringKV(enc, "call_id", it.callID); err != nil {
			return err
		}
		if err := writeJSONStringKV(enc, "name", it.name); err != nil {
			return err
		}
		if err := writeJSONStringKV(enc, "arguments", it.arguments); err != nil {
			return err
		}
		if it.namespace != "" {
			if err := writeJSONStringKV(enc, "namespace", it.namespace); err != nil {
				return err
			}
		}
	default:
		if err := writeJSONStringKV(enc, "role", it.role); err != nil {
			return err
		}
		if err := writeJSONStringKV(enc, "content", it.content); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

func writeJSONStringKV(enc *jsontext.Encoder, key, val string) error {
	if err := enc.WriteToken(jsontext.String(key)); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.String(val))
}

func (c *Client) responses(ctx context.Context, messages []Message, structured bool, tools []Tool) (Message, error) {
	subscription := c.API == "chatgpt"
	if subscription {
		for _, tool := range c.HostedTools {
			if tool != "web_search" {
				return Message{}, errors.New("ChatGPT supports only the web_search hosted tool")
			}
		}
	}
	input := make([]responsesInputItem, 0, len(messages))
	for _, message := range messages {
		if len(message.responseOutput) > 0 {
			for _, item := range message.responseOutput {
				input = append(input, responsesInputItem{raw: item})
			}
			continue
		}
		if message.Role == "tool" {
			input = append(input, responsesInputItem{
				typ:     "function_call_output",
				callID:  message.ToolCallID,
				content: message.Content,
			})
			continue
		}
		if message.Content != "" || len(message.ToolCalls) == 0 {
			role := message.Role
			if subscription && role == "system" {
				role = "developer"
			}
			input = append(input, responsesInputItem{role: role, content: message.Content})
		}
		for _, call := range message.ToolCalls {
			ns := ""
			if subscription {
				ns = "quasar"
			}
			input = append(input, responsesInputItem{
				typ:       "function_call",
				callID:    call.ID,
				name:      call.Function.Name,
				arguments: call.Function.Arguments,
				namespace: ns,
			})
		}
	}
	budget := c.MaxOutputTokens
	if budget == 0 {
		budget = 4096
	}
	if budget < 0 {
		return Message{}, errors.New("invalid LLM output token budget")
	}
	streamResponses := subscription || textDeltaFromContext(ctx) != nil
	model := c.Model
	if subscription && c.SubscriptionModel != nil {
		model = c.SubscriptionModel()
	}
	withoutHosted := ctx.Value(withoutHostedToolsKey{}) == true
	includeHosted := !structured && len(c.HostedTools) > 0 && !withoutHosted
	cacheKeyDisabled := c.isEffortRejected(model, false, "param:prompt_cache_key")
	promptCacheKey := ""
	if c.PromptCacheKey != "" && !structured && !cacheKeyDisabled {
		switch {
		case includeHosted:
			promptCacheKey = c.PromptCacheKey + "-ws"
		case withoutHosted:
			promptCacheKey = c.PromptCacheKey + "-fast"
		default:
			promptCacheKey = c.PromptCacheKey
		}
	}
	request := responsesRequest{
		Model:          model,
		Input:          input,
		Stream:         streamResponses,
		Store:          false,
		PromptCacheKey: promptCacheKey,
	}
	if !subscription {
		request.MaxOutputTokens = &budget
	}
	isProbe := ctx.Value(probeKey{}) == true
	auto := (!structured && c.ReasoningEffort == "" && ctx.Value(simpleRequestKey{}) == true) || (c.Classifier && c.ReasoningEffort == "auto")
	effort, source := c.chooseEffortFor(model, c.ReasoningEffort, auto, includeHosted)
	if override, ok := reasoningEffortFromContext(ctx); ok {
		effort, source = override, "context"
	} else if structured && !c.Classifier && !isProbe {
		effort, source = c.chooseEffortFor(model, "none", false, false)
		if source == "configured" {
			source = "structured"
		}
	}
	if includeHosted && !isProbe && (effort == "" || effort == "none" || effort == "minimal") {
		if !c.isEffortRejected(model, true, "low") {
			effort, source = "low", "hosted_clamp"
		} else {
			effort, source = "", "rejected"
		}
	}
	if effort != "none" && len(tools) > 0 {
		request.Include = includeEncryptedReasoning
	}
	if effort != "" {
		request.Reasoning = &responsesReasoning{Effort: effort}
	}
	if structured && !subscription {
		request.Text = responsesTextJSONFormat
	} else if !structured && c.TextVerbosity != "" && !c.isEffortRejected(model, false, "param:text.verbosity") {
		request.Text = &responsesText{Verbosity: c.TextVerbosity}
	}
	if len(tools) > 1 {
		tools = slices.Clone(tools)
		slices.SortStableFunc(tools, func(a, b Tool) int { return strings.Compare(a.Function.Name, b.Function.Name) })
	}
	cache := c.PromptCache && c.PromptCacheKey == "" && !structured && !cacheKeyDisabled
	var definitions []any
	if len(tools) > 0 {
		if subscription {
			fnDefs := make([]responsesFunctionTool, 0, len(tools))
			for _, tool := range tools {
				if tool.Type != "function" {
					return Message{}, errors.New("unsupported LLM function tool")
				}
				fnDefs = append(fnDefs, responsesFunctionTool{
					Type:        "function",
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
					Parameters:  tool.Function.Parameters,
					Strict:      false,
				})
			}
			definitions = make([]any, 0, 1+len(c.HostedTools))
			definitions = append(definitions, responsesNamespaceTool{
				Type:        "namespace",
				Name:        "quasar",
				Description: "Quasar Bridge assistant tools",
				Tools:       fnDefs,
			})
		} else {
			definitions = make([]any, 0, len(tools)+len(c.HostedTools))
			for _, tool := range tools {
				if tool.Type != "function" {
					return Message{}, errors.New("unsupported LLM function tool")
				}
				definitions = append(definitions, responsesFunctionTool{
					Type:        "function",
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
					Parameters:  tool.Function.Parameters,
					Strict:      false,
				})
			}
		}
	}
	searchCtxSize := c.SearchContextSize
	if searchCtxSize != "" && c.isEffortRejected(model, true, "param:search_context_size") {
		searchCtxSize = ""
	}
	searchLocation := c.WebSearchLocation
	if len(searchLocation) > 0 && c.isEffortRejected(model, true, "param:web_search.user_location") {
		searchLocation = nil
	}
	if includeHosted {
		if definitions == nil {
			definitions = make([]any, 0, len(c.HostedTools))
		}
		for _, tool := range c.HostedTools {
			switch tool {
			case "web_search":
				definitions = append(definitions, responsesWebSearchTool{
					Type:              "web_search",
					SearchContextSize: searchCtxSize,
					UserLocation:      searchLocation,
				})
			case "code_interpreter":
				definitions = append(definitions, responsesCodeInterpreter)
			default:
				return Message{}, errors.New("unsupported LLM hosted tool")
			}
		}
	}
	if len(definitions) > 0 {
		request.Tools = definitions
		request.ToolChoice = "auto"
	}
	if len(tools) > 0 {
		request.ParallelToolCalls = &responsesBoolFalse
	}
	if cache {
		key, err := promptKey(ctx, model, messages, definitions)
		if err != nil {
			return Message{}, err
		}
		request.PromptCacheKey = key
	}
	retention := c.PromptCacheRetention
	if retention == "" && !subscription && c.PromptCache {
		retention = "24h"
	}
	if !structured && !cacheKeyDisabled && retention != "" && (request.PromptCacheKey != "" || c.PromptCache) && !c.isEffortRejected(model, false, "param:prompt_cache_retention") {
		request.PromptCacheRetention = retention
	}
	cacheRetryable := request.PromptCacheKey != ""
	retentionRetryable := request.PromptCacheRetention != ""
	verbosityRetryable := request.Text != nil && request.Text.Verbosity != ""
	searchCtxRetryable := includeHosted && searchCtxSize != ""
	searchLocRetryable := includeHosted && len(searchLocation) > 0
	for {
		logEffort(ctx, model, effort, source, c.Classifier, auto, request.PromptCacheKey != "")
		msg, err := c.postResponses(ctx, &request, streamResponses)
		switch {
		case retentionRetryable && errors.Is(err, errCacheRetentionUnsupported):
			retentionRetryable = false
			request.PromptCacheRetention = ""
			c.recordEffortFor(model, false, "param:prompt_cache_retention", -1)
			slog.Info("llm_optional_parameter_rejected", "param", "prompt_cache_retention")
		case (cacheRetryable || retentionRetryable) && errors.Is(err, errCacheUnsupported):
			cacheRetryable = false
			retentionRetryable = false
			request.PromptCacheKey = ""
			request.PromptCacheRetention = ""
			c.recordEffortFor(model, false, "param:prompt_cache_key", -1)
			slog.Info("llm_optional_parameter_rejected", "param", "prompt_cache_key")
		case verbosityRetryable && errors.Is(err, errTextVerbosityUnsupported):
			verbosityRetryable = false
			if request.Text != nil {
				request.Text.Verbosity = ""
				if request.Text.Format == nil {
					request.Text = nil
				}
			}
			c.recordEffortFor(model, false, "param:text.verbosity", -1)
			slog.Info("llm_optional_parameter_rejected", "param", "text.verbosity")
		case searchCtxRetryable && errors.Is(err, errSearchContextSizeUnsupported):
			searchCtxRetryable = false
			for i, def := range request.Tools {
				if ws, ok := def.(responsesWebSearchTool); ok {
					ws.SearchContextSize = ""
					request.Tools[i] = ws
				}
			}
			c.recordEffortFor(model, true, "param:search_context_size", -1)
			slog.Info("llm_optional_parameter_rejected", "param", "search_context_size")
		case searchLocRetryable && errors.Is(err, errWebSearchLocationUnsupported):
			searchLocRetryable = false
			for i, def := range request.Tools {
				if ws, ok := def.(responsesWebSearchTool); ok {
					ws.UserLocation = nil
					request.Tools[i] = ws
				}
			}
			c.recordEffortFor(model, true, "param:web_search.user_location", -1)
			slog.Info("llm_optional_parameter_rejected", "param", "web_search.user_location")
		case !isProbe && effort != "" && errors.Is(err, errEffortUnsupported) && (auto || c.Classifier || includeHosted || effort == "none" || effort == "minimal" || source == "hosted_clamp" || source == "rejected" || source == "fallback" || source == "unverified" || source == "catalog"):
			c.recordEffortFor(model, includeHosted, effort, -1)
			next := nextFallbackEffort(effort)
			for next != "" && c.isEffortRejected(model, includeHosted, next) {
				next = nextFallbackEffort(next)
			}
			slog.Info("llm_optional_parameter_rejected", "param", "reasoning.effort", "rejected_effort", effort, "next_effort", next, "hosted_tools", includeHosted)
			effort, source = next, "rejected"
			auto = false
			if effort != "" {
				request.Reasoning = &responsesReasoning{Effort: effort}
			} else {
				request.Reasoning = nil
			}
			if effort != "none" && len(tools) > 0 {
				request.Include = includeEncryptedReasoning
			}
		case err != nil:
			return Message{}, err
		default:
			return msg, nil
		}
	}
}

type completedResponse struct {
	Status            string           `json:"status"`
	Output            []jsontext.Value `json:"output"`
	Error             jsontext.Value   `json:"error"`
	IncompleteDetails struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage struct {
		InputTokens        int `json:"input_tokens"`
		InputTokensDetails struct {
			CachedTokens     *int `json:"cached_tokens"`
			CacheWriteTokens *int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
}

func parseResponse(data []byte) (Message, error) {
	var response completedResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return Message{}, errors.New("invalid LLM response")
	}
	return parseCompletedResponse(&response)
}

func parseCompletedResponse(response *completedResponse) (Message, error) {
	if response.Status == "failed" || (len(response.Error) > 0 && string(response.Error) != "null") {
		return Message{}, errors.New("LLM response failed")
	}
	if response.Status == "incomplete" {
		if response.IncompleteDetails.Reason == "max_output_tokens" {
			return Message{}, errors.New("LLM answer exceeded token budget")
		}
		return Message{}, errors.New("LLM response incomplete")
	}
	if response.Status != "completed" {
		return Message{}, errors.New("LLM response not completed")
	}
	message := Message{Role: "assistant", responseOutput: response.Output}
	var text strings.Builder
	for _, raw := range response.Output {
		var item struct {
			Type      string `json:"type"`
			Role      string `json:"role"`
			Phase     string `json:"phase"`
			Status    string `json:"status"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil || item.Type == "" {
			return Message{}, errors.New("invalid LLM response")
		}
		switch item.Type {
		case "message":
			if item.Phase == "commentary" {
				continue
			}
			if item.Status != "" && item.Status != "completed" {
				return Message{}, errors.New("LLM message incomplete")
			}
			if item.Role != "assistant" {
				continue
			}
			for _, part := range item.Content {
				switch part.Type {
				case "output_text":
					text.WriteString(part.Text)
				case "refusal":
					return Message{}, errors.New("LLM refused the request")
				}
			}
		case "function_call":
			if item.Status != "" && item.Status != "completed" {
				return Message{}, errors.New("LLM function call incomplete")
			}
			if item.CallID == "" || item.Name == "" || !jsontext.Value(item.Arguments).IsValid() {
				return Message{}, errors.New("invalid LLM function call")
			}
			message.ToolCalls = append(message.ToolCalls, ToolCall{ID: item.CallID, Type: "function", Function: FunctionCall{Name: item.Name, Arguments: item.Arguments}})
		}
	}
	message.Content = text.String()
	if strings.TrimSpace(message.Content) == "" && len(message.ToolCalls) == 0 {
		return Message{}, errors.New("LLM returned no answer")
	}
	return message, nil
}

func logEffort(ctx context.Context, model, effort, source string, classifier, auto, cache bool) {
	tag, _ := ctx.Value(traceTagKey{}).(string)
	if tag == "" && !classifier {
		return
	}
	if effort == "" {
		effort = "default"
	}
	slog.Info("llm_generation", "request", tag, "model", model, "classifier", classifier, "effort", effort, "effort_source", source, "auto_simple", auto && !classifier, "cache_key", cache)
}
