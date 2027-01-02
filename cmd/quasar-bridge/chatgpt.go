package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/chatgpt"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/netproxy"
)

func newLLMClient(cfg config, apiKey string) *llm.Client {
	hc := netproxy.DefaultHTTPClient()
	c := &llm.Client{
		BaseURL: cfg.LLMBaseURL, Model: cfg.LLMModel, APIKey: apiKey,
		API: cfg.LLMAPI, ReasoningEffort: cfg.LLMReasoningEffort, PromptCache: cfg.LLMPromptCache,
		MaxOutputTokens: cfg.LLMMaxOutputTokens, HostedTools: cfg.LLMHostedTools,
		ChatParameters: cfg.LLMChatParameters,
		HTTP:           hc,
	}
	if cfg.LLMAPI == "chatgpt" || cfg.LLMAPI == "responses" {
		if cfg.LLMPromptCache {
			c.PromptCacheKey = "quasar-bridge-voice-v1"
			if cfg.LLMAPI == "responses" {
				c.PromptCacheRetention = "24h"
			}
		}
		c.TextVerbosity = "low"
		c.SearchContextSize = "low"
		c.WebSearchLocation = webSearchLocationFromEnv(cfg.AssistantTools.Timezone)
	}
	if c.ReasoningEffort == "auto" {
		c.ReasoningEffort = ""
	}
	if cfg.LLMAPI == "chatgpt" {
		trojan := netproxy.ConfigFromEnv()
		if override := chatGPTHTTPClient(); override != nil && (trojan.Addr == "" || trojan.Password == "") {
			hc = override
			c.HTTP = override
		}
		store := &chatgpt.Store{Path: cfg.LLMChatGPTAuthFile, HTTP: hc}
		c.AccessToken = store.Token
		c.OnUnauthorized = store.RefreshRejected
		c.ForceRefreshToken = store.ForceRefresh
		c.WarmToken = store.WarmToken
		c.APIKey = ""
	}
	return c
}

func webSearchLocationFromEnv(fallbackTZ string) map[string]string {
	country := strings.TrimSpace(os.Getenv("QUASAR_WEB_SEARCH_COUNTRY"))
	city := strings.TrimSpace(os.Getenv("QUASAR_WEB_SEARCH_CITY"))
	tz := strings.TrimSpace(os.Getenv("QUASAR_WEB_SEARCH_TZ"))
	if tz == "" {
		fb := strings.TrimSpace(fallbackTZ)
		if fb != "" && !strings.EqualFold(fb, "UTC") {
			tz = fb
		}
	}
	if country == "" && city == "" && tz == "" {
		return nil
	}
	loc := map[string]string{"type": "approximate"}
	if country != "" {
		loc["country"] = country
	}
	if city != "" {
		loc["city"] = city
	}
	if tz != "" {
		loc["timezone"] = tz
	}
	return loc
}

func runChatGPTAuth(ctx context.Context, action, path, address string, out io.Writer) error {
	if path == "" {
		var err error
		path, err = chatgpt.DefaultPath()
		if err != nil {
			return err
		}
	}
	hc := netproxy.DefaultHTTPClient()
	trojan := netproxy.ConfigFromEnv()
	if override := chatGPTHTTPClient(); override != nil && (trojan.Addr == "" || trojan.Password == "") {
		hc = override
	}
	store := &chatgpt.Store{Path: path, HTTP: hc}
	switch action {
	case "login":
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		if err := store.Login(ctx, address, func(url string) error {
			_, err := fmt.Fprintf(out, "Continue with ChatGPT: open this URL in your browser.\n%s\nWaiting for browser sign-in (10 minutes)…\n", url)
			return err
		}); err != nil {
			return err
		}
		fmt.Fprintln(out, "ChatGPT sign-in completed. Usage and app limits: https://chatgpt.com/settings/usage")
		return printChatGPTStatus(ctx, store, out)
	case "status":
		return printChatGPTStatus(ctx, store, out)
	case "logout":
		if err := store.Logout(ctx); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Signed out of ChatGPT.")
		return err
	case "models":
		if err := printChatGPTStatus(ctx, store, out); err != nil {
			return err
		}
		return listChatGPTModels(ctx, store.Token, store.HTTP, out)
	default:
		return errors.New("chatgpt-auth must be login, status, logout or models")
	}
}

func printChatGPTStatus(ctx context.Context, store *chatgpt.Store, out io.Writer) error {
	status, err := store.Status(ctx)
	if err != nil {
		return err
	}
	if err := json.MarshalWrite(out, status); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out)
	return err
}

func listChatGPTModels(ctx context.Context, token func(context.Context) (string, error), hc *http.Client, out io.Writer) error {
	client := &llm.Client{API: "chatgpt", AccessToken: token, HTTP: hc}
	models, err := client.Models(ctx)
	if err != nil {
		return err
	}
	for _, model := range models {
		if _, err := fmt.Fprintf(out, "%q\t%q\n", model.ID, model.Name); err != nil {
			return err
		}
	}
	return nil
}
