package bridge

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/ngram"
)

// ClassifierSettings apply only to routing, never to a dialogue or tool call.
type ClassifierSettings struct {
	Cascade         []ClassifierStage      `json:"cascade,omitzero"`
	Local           string                 `json:"local,omitempty"`
	MinConfidence   float64                `json:"min_confidence,omitzero"`
	LocalFallback   string                 `json:"local_fallback,omitempty"`
	LocalTimeoutMS  int                    `json:"local_timeout_ms,omitzero"`
	Provider        string                 `json:"provider,omitempty"`
	Model           string                 `json:"model,omitempty"`
	BaseURL         string                 `json:"base_url,omitempty"`
	ReasoningEffort string                 `json:"reasoning_effort,omitempty"`
	ContextMessages *int                   `json:"context_messages,omitempty"`
	Cache           *ClassifierCacheConfig `json:"cache,omitempty"`
}

type ClassifierCacheConfig struct {
	Enabled    bool `json:"enabled"`
	MaxEntries int  `json:"max_entries"`
	TTLSeconds int  `json:"ttl_seconds"`
}

func (c ClassifierSettings) validate() error {
	if c.Cascade != nil {
		if len(c.Cascade) < 1 || len(c.Cascade) > 3 || c.Local != "" || c.MinConfidence != 0 || c.LocalFallback != "" {
			return errors.New("classifier cascade requires 1..3 stages without legacy local, min_confidence or local_fallback")
		}
		seen := map[string]bool{}
		for _, stage := range c.Cascade {
			switch stage.Type {
			case "builtin", "plugin", "llm":
			default:
				return errors.New("unknown classifier cascade stage")
			}
			if seen[stage.Type] {
				return errors.New("duplicate classifier cascade stage")
			}
			seen[stage.Type] = true
			if v := stage.MinConfidence; !(v >= .01 && v <= 1 || stage.Type == "llm" && v == 0) {
				return errors.New("classifier stage confidence must be 0.01..1 or 0 for unscored LLM")
			}
		}
	}
	if c.Local != "" && c.Local != "builtin" && c.Local != "plugin" {
		return errors.New("invalid classifier local mode")
	}
	if c.LocalFallback != "" && c.LocalFallback != "llm" && c.LocalFallback != "on_error" {
		return errors.New("invalid classifier local_fallback")
	}
	if c.MinConfidence != 0 && c.MinConfidence < .01 || c.MinConfidence > 1 || math.IsNaN(c.MinConfidence) || c.LocalTimeoutMS < 0 || c.LocalTimeoutMS > 10000 {
		return errors.New("invalid classifier min_confidence or local_timeout_ms")
	}
	if len(c.Model) > 256 || strings.TrimSpace(c.Model) != c.Model || strings.ContainsAny(c.Model, "\r\n\t") {
		return errors.New("invalid classifier model")
	}
	if n := c.ContextMessages; n != nil && (*n < 0 || *n > 100) {
		return errors.New("classifier context_messages must be between 0 and 100")
	}
	switch c.Provider {
	case "", "inherit":
		if c.BaseURL != "" {
			return errors.New("classifier URL requires a separate provider")
		}
	case "chat_completions", "responses":
		u, err := url.Parse(c.BaseURL)
		if err != nil || len(c.BaseURL) > 2048 || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || (u.Scheme != "https" && u.Scheme != "http") || c.Model == "" {
			return errors.New("classifier requires a model and HTTP(S) URL without credentials, query or fragment")
		}
	default:
		return errors.New("invalid classifier provider")
	}
	switch c.ReasoningEffort {
	case "", "auto", "none", "minimal", "low", "medium", "high", "xhigh", "max":
	default:
		return errors.New("invalid classifier reasoning_effort")
	}
	if v := c.Cache; v != nil && (v.Enabled || v.MaxEntries != 0 || v.TTLSeconds != 0) && (v.MaxEntries < 1 || v.MaxEntries > 4096 || v.TTLSeconds < 1 || v.TTLSeconds > 86400) {
		return errors.New("classifier cache requires 1..4096 entries and 1..86400 seconds")
	}
	return nil
}

// A policy reload drops the entire cache. Never retain utterances, responses,
// session tickets, actions or service callbacks in a shared entry.
type routeKey [sha256.Size]byte
type routeEntry struct {
	key        routeKey
	route      string
	confidence float64
	expires    time.Time
}
type routeNode struct {
	entry routeEntry
	prev  int
	next  int
}
type routeCache struct {
	mu      sync.Mutex
	limit   int
	ttl     time.Duration
	head    int
	tail    int
	free    int
	nodes   []routeNode
	entries map[routeKey]int
}

func newRouteCache(c *ClassifierCacheConfig) *routeCache {
	if c == nil || !c.Enabled {
		return nil
	}
	return &routeCache{
		limit:   c.MaxEntries,
		ttl:     time.Duration(c.TTLSeconds) * time.Second,
		head:    -1,
		tail:    -1,
		free:    -1,
		entries: make(map[routeKey]int, min(c.MaxEntries, 64)),
	}
}

func isClassifierTrimRune(r rune) bool {
	return r == ' ' || r == '.' || r == '!' || r == '?' || r == '…'
}

func classifierKey(model, text string) routeKey {
	var stack [512]byte
	buf := stack[:0]
	buf = append(buf, model...)
	buf = append(buf, 0)
	phraseStart := len(buf)
	needSpace := false
	for i := 0; i < len(text); {
		var r rune
		var size int
		if b := text[i]; b < utf8.RuneSelf {
			r, size = rune(b), 1
			if b >= 'A' && b <= 'Z' {
				r = rune(b + ('a' - 'A'))
			}
		} else {
			r, size = utf8.DecodeRuneInString(text[i:])
			if r >= 'А' && r <= 'Я' {
				r += 'а' - 'А'
			} else if r == 'ё' || r == 'Ё' {
				r = 'е'
			} else {
				r = unicode.ToLower(r)
			}
		}
		i += size
		if unicode.IsSpace(r) {
			if len(buf) > phraseStart {
				needSpace = true
			}
			continue
		}
		if needSpace {
			buf = append(buf, ' ')
			needSpace = false
		}
		buf = utf8.AppendRune(buf, r)
	}
	for len(buf) > phraseStart {
		r, size := utf8.DecodeLastRune(buf[phraseStart:])
		if !isClassifierTrimRune(r) {
			break
		}
		buf = buf[:len(buf)-size]
	}
	return sha256.Sum256(buf)
}

func (c *routeCache) unlink(idx int) {
	n := &c.nodes[idx]
	if n.prev >= 0 {
		c.nodes[n.prev].next = n.next
	} else {
		c.head = n.next
	}
	if n.next >= 0 {
		c.nodes[n.next].prev = n.prev
	} else {
		c.tail = n.prev
	}
	n.prev, n.next = -1, -1
}

func (c *routeCache) pushFront(idx int) {
	n := &c.nodes[idx]
	n.prev = -1
	n.next = c.head
	if c.head >= 0 {
		c.nodes[c.head].prev = idx
	} else {
		c.tail = idx
	}
	c.head = idx
}

func (c *routeCache) moveToFront(idx int) {
	if c.head == idx {
		return
	}
	c.unlink(idx)
	c.pushFront(idx)
}

func (c *routeCache) removeIdx(idx int) {
	delete(c.entries, c.nodes[idx].entry.key)
	c.unlink(idx)
	c.nodes[idx].entry = routeEntry{}
	c.nodes[idx].next = c.free
	c.free = idx
}

func (c *routeCache) get(key routeKey, now time.Time) routeEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx, ok := c.entries[key]; ok {
		v := c.nodes[idx].entry
		if now.Before(v.expires) {
			c.moveToFront(idx)
			return v
		}
		c.removeIdx(idx)
	}
	return routeEntry{}
}

func (c *routeCache) put(key routeKey, route string, confidence float64, now time.Time) {
	if route != "yandex" && route != "llm" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := routeEntry{key: key, route: route, confidence: confidence, expires: now.Add(c.ttl)}
	if idx, ok := c.entries[key]; ok {
		c.nodes[idx].entry = entry
		c.moveToFront(idx)
		return
	}
	// Purge expired entries from tail first when full.
	if len(c.entries) >= c.limit {
		for swept := 0; swept < 8 && c.tail >= 0; swept++ {
			if !now.Before(c.nodes[c.tail].entry.expires) {
				c.removeIdx(c.tail)
			} else {
				break
			}
		}
	}
	var idx int
	if c.free >= 0 {
		idx = c.free
		c.free = c.nodes[idx].next
	} else if len(c.nodes) < c.limit {
		idx = len(c.nodes)
		c.nodes = append(c.nodes, routeNode{prev: -1, next: -1})
	} else {
		// Evict least-recently-used slot in place (0 allocs).
		idx = c.tail
		delete(c.entries, c.nodes[idx].entry.key)
		c.unlink(idx)
	}
	c.nodes[idx].entry = entry
	c.pushFront(idx)
	c.entries[key] = idx
}

// ClassifierProvider receives only the current utterance and the descriptions
// of commands explicitly enabled for classification. It never runs the action.
type ClassifierProvider interface {
	Classify(context.Context, string, map[string]string) (Classification, error)
}
type Classification struct {
	Route      string  `json:"route"`
	Command    string  `json:"command,omitempty"`
	Confidence float64 `json:"confidence"`
}

func (e *Engine) localDecision(ctx context.Context, cfg ClassifierConfig, text string, private bool) RouteDecision {
	d := RouteDecision{Source: "classifier_" + cfg.Local}
	var c Classification
	switch cfg.Local {
	case "builtin":
		c.Route, c.Confidence = ngram.Predict(text)
	case "plugin":
		provider, ok := e.Extensions.(ClassifierProvider)
		if private || !ok {
			d.LocalIssue = "unavailable"
			return d
		}
		ms := cfg.LocalTimeoutMS
		if ms == 0 {
			ms = 1500
		}
		local, cancel := context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
		defer cancel()
		var err error
		c, err = provider.Classify(local, text, cfg.Commands)
		if local.Err() != nil {
			d.LocalIssue = "timeout"
			return d
		}
		if err != nil {
			d.LocalIssue = "unavailable"
			return d
		}
	}
	valid := directRoute(c.Route) && c.Command == "" || c.Route == "command" && c.Command != "" && cfg.Commands[c.Command] != ""
	if !(valid || c.Route == "unknown" && c.Command == "") || c.Confidence < 0 || c.Confidence > 1 || math.IsNaN(c.Confidence) {
		d.LocalIssue = "invalid"
		return d
	}
	d.Confidence = &c.Confidence
	threshold := cfg.MinConfidence
	if threshold == 0 {
		threshold = 0.8
	}
	if !valid || c.Confidence < threshold {
		d.LocalIssue = "uncertain"
		return d
	}
	d.Route, d.Command = c.Route, c.Command
	return d
}
