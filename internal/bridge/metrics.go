package bridge

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// RuntimeTuning holds live, lock-free feature toggles shared between Engine,
// Native sessions, and the diagnostics panel.
type RuntimeTuning struct {
	StreamingTTS      atomic.Bool
	SmartWebSearch    atomic.Bool
	SpeculativeASR    atomic.Bool
	SkipListenOnMusic atomic.Bool
	AutoWhisper       atomic.Bool
	SearchCues        atomic.Bool
}

// TurnMetric captures latency and routing telemetry for a single voice/text turn.
type TurnMetric struct {
	Time             time.Time `json:"time"`
	Route            string    `json:"route"`
	Model            string    `json:"model,omitempty"`
	WebSearch        bool      `json:"web_search"`
	WebSearchMS      int64     `json:"web_search_ms,omitempty"`
	InputTokens      int       `json:"input_tokens,omitempty"`
	CachedTokens     int       `json:"cached_tokens,omitempty"`
	CacheWriteTokens int       `json:"cache_write_tokens,omitempty"`
	StreamingTTS     bool      `json:"streaming_tts"`
	SpeculativeHit   bool      `json:"speculative_hit"`
	DecideMS         int64     `json:"decide_ms"`
	LLMTTFTMS        int64     `json:"llm_ttft_ms"`
	FirstTTSMS       int64     `json:"first_tts_ms"`
	TotalMS          int64     `json:"total_ms"`
}

// MetricsStore retains a bounded ring buffer of recent TurnMetric records.
type MetricsStore struct {
	mu    sync.Mutex
	buf   []TurnMetric
	head  int
	count int
	total uint64
}

// NewMetricsStore allocates a ring buffer holding up to capacity recent turns.
func NewMetricsStore(capacity int) *MetricsStore {
	if capacity <= 0 {
		capacity = 20
	}
	return &MetricsStore{buf: make([]TurnMetric, capacity)}
}

// Record appends one completed turn metric to the ring buffer.
func (s *MetricsStore) Record(m TurnMetric) {
	if s == nil {
		return
	}
	if m.Time.IsZero() {
		m.Time = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) == 0 {
		return
	}
	idx := (s.head + s.count) % len(s.buf)
	if s.count == len(s.buf) {
		s.head = (s.head + 1) % len(s.buf)
	} else {
		s.count++
	}
	s.buf[idx] = m
	s.total++
}

// Snapshot returns recent turns (newest first) and p50/p95 latency summaries.
func (s *MetricsStore) Snapshot() map[string]any {
	if s == nil {
		return map[string]any{
			"total_turns":              uint64(0),
			"recent":                   []TurnMetric{},
			"cached_tokens_total":      0,
			"input_tokens_total":       0,
			"cache_write_tokens_total": 0,
			"cache_hit_pct":            0,
		}
	}
	s.mu.Lock()
	recent := make([]TurnMetric, s.count)
	for i := range s.count {
		// Newest first for direct display in the diagnostics overview.
		idx := (s.head + s.count - 1 - i) % len(s.buf)
		recent[i] = s.buf[idx]
	}
	total := s.total
	s.mu.Unlock()

	var decide, ttft, firstTTS, tot []int64
	var specHits, cachedTotal, inputTotal, cacheWriteTotal, cacheHits int
	for _, m := range recent {
		if m.DecideMS > 0 {
			decide = append(decide, m.DecideMS)
		}
		if m.LLMTTFTMS > 0 {
			ttft = append(ttft, m.LLMTTFTMS)
		}
		if m.FirstTTSMS > 0 {
			firstTTS = append(firstTTS, m.FirstTTSMS)
		}
		if m.TotalMS > 0 {
			tot = append(tot, m.TotalMS)
		}
		if m.SpeculativeHit {
			specHits++
		}
		if m.InputTokens > 0 {
			inputTotal += m.InputTokens
		}
		if m.CachedTokens > 0 {
			cachedTotal += m.CachedTokens
			cacheHits++
		}
		if m.CacheWriteTokens > 0 {
			cacheWriteTotal += m.CacheWriteTokens
		}
	}
	cacheHitPct := 0
	if inputTotal > 0 {
		cacheHitPct = min(100, cachedTotal*100/inputTotal)
	}
	return map[string]any{
		"total_turns":              total,
		"recent":                   recent,
		"speculative_hits":         specHits,
		"cache_hits":               cacheHits,
		"cached_tokens_total":      cachedTotal,
		"input_tokens_total":       inputTotal,
		"cache_write_tokens_total": cacheWriteTotal,
		"cache_hit_pct":            cacheHitPct,
		"p50_decide_ms":            percentileInt64(decide, 50),
		"p95_decide_ms":            percentileInt64(decide, 95),
		"p50_llm_ttft_ms":          percentileInt64(ttft, 50),
		"p95_llm_ttft_ms":          percentileInt64(ttft, 95),
		"p50_first_tts_ms":         percentileInt64(firstTTS, 50),
		"p95_first_tts_ms":         percentileInt64(firstTTS, 95),
		"p50_total_ms":             percentileInt64(tot, 50),
		"p95_total_ms":             percentileInt64(tot, 95),
	}
}

func percentileInt64(vals []int64, p int) int64 {
	if len(vals) == 0 {
		return 0
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	idx := (len(cp)*p + 99) / 100
	if idx < 1 {
		idx = 1
	}
	if idx > len(cp) {
		idx = len(cp)
	}
	return cp[idx-1]
}
