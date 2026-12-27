package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const maxStreamBytes = 2 << 20

type textDeltaKey struct{}
type textDoneKey struct{}

// WithTextDelta registers an optional streaming callback invoked as output_text
// deltas arrive over SSE. Used by sentence-streaming TTS to start speech early.
func WithTextDelta(ctx context.Context, fn func(string)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, textDeltaKey{}, fn)
}

func textDeltaFromContext(ctx context.Context) func(string) {
	fn, _ := ctx.Value(textDeltaKey{}).(func(string))
	return fn
}

// WithTextDone registers an optional callback invoked on response.output_text.done
// so streaming TTS can flush the final sentence without waiting for response.completed.
func WithTextDone(ctx context.Context, fn func()) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, textDoneKey{}, fn)
}

func textDoneFromContext(ctx context.Context) func() {
	fn, _ := ctx.Value(textDoneKey{}).(func())
	return fn
}

// TextDeltaForTest exposes the registered text-delta callback for cross-package tests.
func TextDeltaForTest(ctx context.Context) func(string) { return textDeltaFromContext(ctx) }

// TextDoneForTest exposes the registered text-done callback for cross-package tests.
func TextDoneForTest(ctx context.Context) func() { return textDoneFromContext(ctx) }

// readResponseStream releases output only after the terminal response. Some
// providers omit its output array, so retain completed items, never deltas.
func readResponseStream(body io.Reader) ([]byte, error) {
	return readResponseStreamWithCallbacks(body, nil, nil)
}

func readResponseStreamWithDelta(body io.Reader, onDelta func(string)) ([]byte, error) {
	return readResponseStreamWithCallbacks(body, onDelta, nil)
}

func readResponseStreamWithCallbacks(body io.Reader, onDelta func(string), onDone func()) ([]byte, error) {
	limited := &io.LimitedReader{R: body, N: maxStreamBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), maxStreamBytes+1)
	var data bytes.Buffer
	items := make(map[int]jsontext.Value)
	first := true
	consume := func() ([]byte, error) {
		if data.Len() == 0 {
			return nil, nil
		}
		payload := data.Bytes()
		if bytes.Equal(payload, []byte("[DONE]")) {
			data.Reset()
			return nil, errors.New("LLM response stream not completed")
		}
		var event struct {
			Type        string         `json:"type"`
			Response    jsontext.Value `json:"response"`
			OutputIndex *int           `json:"output_index"`
			Item        jsontext.Value `json:"item"`
			Delta       string         `json:"delta"`
		}
		err := json.Unmarshal(payload, &event)
		if err != nil || event.Type == "" {
			data.Reset()
			return nil, errors.New("invalid LLM response stream")
		}
		switch event.Type {
		case "response.output_text.delta":
			data.Reset()
			if onDelta != nil && event.Delta != "" {
				onDelta(event.Delta)
			}
			return nil, nil
		case "response.output_text.done":
			data.Reset()
			if onDone != nil {
				onDone()
			}
			return nil, nil
		case "response.output_item.done":
			itemCopy := bytes.Clone(event.Item)
			data.Reset()
			var item struct {
				Type string `json:"type"`
			}
			if event.OutputIndex == nil || *event.OutputIndex < 0 || json.Unmarshal(itemCopy, &item) != nil || item.Type == "" {
				return nil, errors.New("invalid LLM response stream")
			}
			if _, duplicate := items[*event.OutputIndex]; duplicate {
				return nil, errors.New("invalid LLM response stream")
			}
			items[*event.OutputIndex] = itemCopy
			return nil, nil
		case "response.completed":
			respCopy := bytes.Clone(event.Response)
			data.Reset()
			if len(respCopy) == 0 || string(respCopy) == "null" {
				return nil, errors.New("invalid LLM response stream")
			}
			if len(items) > 0 {
				var response map[string]jsontext.Value
				var output []jsontext.Value
				if json.Unmarshal(respCopy, &response) != nil {
					return nil, errors.New("invalid LLM response stream")
				}
				if raw, ok := response["output"]; ok && json.Unmarshal(raw, &output) != nil {
					return nil, errors.New("invalid LLM response stream")
				}
				if len(output) == 0 {
					// Allocate by item count, never by an untrusted output index.
					output = make([]jsontext.Value, len(items))
					for index, item := range items {
						if index >= len(output) {
							return nil, errors.New("invalid LLM response stream")
						}
						output[index] = item
					}
					var err error
					response["output"], err = json.Marshal(output)
					if err != nil {
						return nil, errors.New("invalid LLM response stream")
					}
					return json.Marshal(response)
				}
			}
			return respCopy, nil
		case "response.failed", "error":
			coded := chatGPTErrorCode(payload)
			data.Reset()
			if coded != nil {
				return nil, coded
			}
			return nil, errors.New("LLM response failed")
		case "response.incomplete":
			data.Reset()
			return nil, errors.New("LLM response incomplete")
		default:
			data.Reset()
			return nil, nil
		}
	}
	for scanner.Scan() {
		if limited.N <= 0 {
			return nil, errors.New("LLM response exceeded size limit")
		}
		line := scanner.Text()
		if first {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
			first = false
		}
		if line == "" {
			if response, err := consume(); response != nil || err != nil {
				return response, err
			}
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		if field != "data" {
			continue
		}
		if data.Len() > 0 {
			data.WriteByte('\n')
		}
		data.WriteString(strings.TrimPrefix(value, " "))
	}
	if limited.N <= 0 {
		return nil, errors.New("LLM response exceeded size limit")
	}
	if scanner.Err() != nil {
		return nil, errors.New("cannot read LLM response stream")
	}
	if response, err := consume(); response != nil || err != nil {
		return response, err
	}
	return nil, errors.New("LLM response stream not completed")
}

// Only documented error codes are surfaced; upstream messages may contain
// request data or account details and are deliberately discarded.
func chatGPTErrorCode(data []byte) error {
	type codedError struct {
		Code string `json:"code"`
	}
	var envelope struct {
		Code     string     `json:"code"`
		Error    codedError `json:"error"`
		Response struct {
			Error codedError `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return nil
	}
	code := envelope.Error.Code
	if code == "" {
		code = envelope.Response.Error.Code
	}
	if code == "" {
		code = envelope.Code
	}
	switch code {
	case "subscription_sharing_usage_limit_exceeded":
		return errors.New("ChatGPT usage limit reached; review https://chatgpt.com/settings/usage")
	case "subscription_sharing_user_not_eligible":
		return errors.New("ChatGPT plan usage is unavailable for this account or workspace")
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return errors.New("ChatGPT usage is temporarily unavailable; retry later")
	case "subscription_sharing_unsupported_capability":
		return errors.New("ChatGPT rejected an unsupported model, input or tool")
	case "subscription_sharing_route_not_supported":
		return errors.New("ChatGPT plan usage does not support this API route")
	case "subscription_sharing_invalid_user":
		return errors.New("ChatGPT authentication rejected; sign in again")
	case "chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context":
		return errors.New("ChatGPT plan permission does not authorize this operation")
	default:
		return nil
	}
}

func chatGPTHTTPError(response *http.Response) error {
	data, err := io.ReadAll(io.LimitReader(response.Body, 16<<10))
	if err == nil {
		if coded := chatGPTErrorCode(data); coded != nil {
			return coded
		}
	}
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return errors.New("ChatGPT authentication rejected; sign in again")
	case http.StatusForbidden:
		return errors.New("ChatGPT plan access denied")
	case http.StatusTooManyRequests:
		return errors.New("ChatGPT usage limit reached; review https://chatgpt.com/settings/usage")
	default:
		return fmt.Errorf("ChatGPT returned HTTP %d", response.StatusCode)
	}
}
