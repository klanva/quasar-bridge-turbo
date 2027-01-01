package assistant

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

const (
	historyChunkSize    = 64 << 10
	historyMaxLineBytes = 1 << 20
)

type HistoryQuery struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
	Since string `json:"since"`
	Until string `json:"until"`
}
type HistoryItem struct {
	Time   time.Time `json:"time"`
	Query  string    `json:"query"`
	Answer string    `json:"answer"`
	Route  string    `json:"route,omitempty"`
	Status string    `json:"status,omitempty"`
}
type HistoryResult struct {
	Timezone  string        `json:"timezone,omitempty"`
	Items     []HistoryItem `json:"items"`
	Partial   bool          `json:"partial,omitzero"`
	Recording bool          `json:"recording"`
}

type historyTurn struct {
	HistoryItem
	final, interrupted bool
}

type pendingHistoryTurn struct {
	events []journal.Event
}

func SearchHistory(ctx context.Context, c journal.Config, q HistoryQuery, maxScanMB int) (HistoryResult, error) {
	result := HistoryResult{Items: []HistoryItem{}, Recording: c.Enabled}
	if q.Limit == 0 {
		q.Limit = 5
	}
	if q.Limit < 1 || q.Limit > 20 || len([]rune(q.Query)) > 200 {
		return result, errors.New("invalid history query or limit")
	}
	since := time.Time{}
	if q.Since != "" {
		var err error
		since, err = time.Parse(time.RFC3339, q.Since)
		if err != nil {
			return result, errors.New("since must be an RFC3339 timestamp")
		}
	}
	until := time.Time{}
	if q.Until != "" {
		var err error
		until, err = time.Parse(time.RFC3339, q.Until)
		if err != nil || (!since.IsZero() && !until.After(since)) {
			return result, errors.New("until must be an RFC3339 timestamp after since")
		}
	}
	if c.Path == "" || maxScanMB < 1 {
		return result, errors.New("history is not configured")
	}
	budget := int64(maxScanMB) << 20
	pending := map[string]*pendingHistoryTurn{}
	hits := map[string]HistoryItem{}
	var minHitTime time.Time
	normalize := func(s string) string { return strings.ReplaceAll(strings.ToLower(s), "ё", "е") }
	keywords := strings.Fields(normalize(q.Query))
	trim := func(s string) string {
		if len(s) <= 1200 || utf8.RuneCountInString(s) <= 1200 {
			return s
		}
		n := 0
		for i := range s {
			if n == 1200 {
				return s[:i] + "…"
			}
			n++
		}
		return s
	}
	recomputeMinHit := func() {
		minHitTime = time.Time{}
		for _, v := range hits {
			if minHitTime.IsZero() || v.Time.Before(minHitTime) {
				minHitTime = v.Time
			}
		}
	}
	add := func(key string, item HistoryItem) {
		// Replies to internal device events are not user conversations.
		if strings.TrimSpace(item.Query) == "" {
			return
		}
		if item.Time.Before(since) || (!until.IsZero() && !item.Time.Before(until)) {
			return
		}
		text := normalize(item.Query + " " + item.Answer)
		for _, word := range keywords {
			if !strings.Contains(text, word) {
				return
			}
		}
		item.Query = trim(item.Query)
		item.Answer = trim(item.Answer)
		hits[key] = item
		if len(hits) > q.Limit {
			oldest := ""
			for k, v := range hits {
				if oldest == "" || v.Time.Before(hits[oldest].Time) {
					oldest = k
				}
			}
			delete(hits, oldest)
		}
		if len(hits) >= q.Limit {
			recomputeMinHit()
		}
	}
	foldTurn := func(events []journal.Event) historyTurn {
		var p historyTurn
		for i := len(events) - 1; i >= 0; i-- {
			e := events[i]
			if p.Time.IsZero() {
				p.Time = e.Time
			}
			if e.Route != "" {
				p.Route = e.Route
			}
			switch e.Event {
			case "request", "transcript":
				if e.Text != "" {
					p.Query = trim(e.Text)
				}
			case "progress", "response":
				if !e.Delivered {
					continue
				}
				answer := e.Speech
				if answer == "" {
					answer = e.Text
				}
				if answer != "" {
					switch {
					case e.Event == "response" && e.Text != "" &&
						(e.Kind == "DeferredAliceResponse" || e.Kind == "AliceResponse" && p.Route == "llm"):
						// Final display text is complete; local LLM speech may omit source links.
						p.Answer = trim(e.Text)
					case p.Answer == "", strings.HasPrefix(answer, p.Answer):
						p.Answer = trim(answer)
					case strings.HasSuffix(p.Answer, answer):
						// A repeated frame must not duplicate the delivered text.
					default:
						p.Answer = trim(p.Answer + " " + answer)
					}
				}
				p.final = p.final || e.Event == "response"
			case "cancel":
				p.interrupted = !p.final
			case "route":
			}
		}
		return p
	}
	finish := func(key string, p historyTurn) {
		// Exclude the question currently waiting for its own history tool result.
		if !p.final && !p.interrupted && time.Since(p.Time) <= 90*time.Second {
			return
		}
		switch {
		case p.interrupted:
			p.Status = "interrupted"
		case !p.final:
			p.Status = "incomplete"
		case p.Answer == "":
			p.Status = "no_answer"
		}
		add(key, p.HistoryItem)
	}

	stopped := false
	processLine := func(line []byte) bool {
		if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
			result.Partial = true
			return false
		}
		// Zero-allocation pre-filter before reflection json.Unmarshal: skip lines
		// lacking a session key or carrying irrelevant/undelivered events while
		// still validating JSON syntax to preserve Partial reporting.
		if !bytes.Contains(line, historyKeySession) {
			if !jsontext.Value(line).IsValid() {
				result.Partial = true
			}
			return false
		}
		if len(hits) < q.Limit || minHitTime.IsZero() {
			if ev, ok := extractHistoryEventFast(line); ok {
				switch ev {
				case "request", "transcript", "cancel", "route":
				case "progress", "response":
					if !bytes.Contains(line, historyTrueVal) {
						if !jsontext.Value(line).IsValid() {
							result.Partial = true
						}
						return false
					}
				default:
					if !jsontext.Value(line).IsValid() {
						result.Partial = true
					}
					return false
				}
			}
		}
		var e journal.Event
		if json.Unmarshal(line, &e) != nil {
			result.Partial = true
			return false
		}
		if e.Request == "" || e.Session == "" {
			return false
		}
		if len(hits) >= q.Limit && !minHitTime.IsZero() && e.Time.Before(minHitTime) {
			stopped = true
			return true
		}
		switch e.Event {
		case "request", "transcript", "cancel", "route":
		case "progress", "response":
			if !e.Delivered {
				return false
			}
		default:
			return false
		}
		key := e.Session + ":" + e.Request
		pt := pending[key]
		if pt == nil {
			pt = &pendingHistoryTurn{}
			pending[key] = pt
		}
		pt.events = append(pt.events, e)
		if e.Event == "request" {
			finish(key, foldTurn(pt.events))
			delete(pending, key)
			if len(hits) >= q.Limit && len(pending) == 0 {
				stopped = true
				return true
			}
		} else if len(pending) > 256 {
			// Evict the newest (earliest-seen during backward scan) orphan turn.
			evictKey := ""
			var evictTime time.Time
			for k, v := range pending {
				t := v.events[0].Time
				if evictKey == "" || t.After(evictTime) {
					evictKey = k
					evictTime = t
				}
			}
			finish(evictKey, foldTurn(pending[evictKey].events))
			delete(pending, evictKey)
		}
		return false
	}

	chunkBuf := make([]byte, historyChunkSize)
	// Scan newest journal files first, backwards in 64 KiB chunks, stopping once
	// q.Limit completed matching turns are collected.
	for i := 0; i <= c.MaxBackups && !stopped; i++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		path := c.Path
		if i > 0 {
			path = fmt.Sprintf("%s.%d", c.Path, i)
		}
		f, info, err := localfile.Open(path, localfile.NoFollow)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return result, errors.New("cannot open history file")
		}
		if budget <= 0 {
			f.Close()
			result.Partial = true
			break
		}
		fileSize := info.Size()
		size := min(fileSize, budget)
		offset := fileSize - size
		budget -= size

		pos := fileSize
		var tail []byte
		oversized := false
		atEOF := true

		emit := func(seg []byte) bool {
			if oversized {
				oversized = false
				tail = nil
				return false
			}
			var line []byte
			if len(tail) == 0 {
				line = seg
			} else if len(seg) == 0 {
				line = tail
			} else {
				if len(seg)+len(tail) > historyMaxLineBytes {
					result.Partial = true
					tail = nil
					return false
				}
				line = make([]byte, len(seg)+len(tail))
				copy(line, seg)
				copy(line[len(seg):], tail)
			}
			tail = nil
			line = bytes.TrimSuffix(line, []byte{'\r'})
			return processLine(line)
		}

		for pos > offset && !stopped {
			if err := ctx.Err(); err != nil {
				f.Close()
				return result, err
			}
			chunkStart := max(offset, pos-historyChunkSize)
			chunkLen := int(pos - chunkStart)
			n, readErr := f.ReadAt(chunkBuf[:chunkLen], chunkStart)
			if readErr != nil && !(errors.Is(readErr, io.EOF) && n == chunkLen) {
				f.Close()
				return result, errors.New("cannot read history file")
			}
			pos = chunkStart
			chunk := chunkBuf[:n]
			endIdx := len(chunk)
			for endIdx > 0 && !stopped {
				nl := bytes.LastIndexByte(chunk[:endIdx], '\n')
				if nl < 0 {
					rem := chunk[:endIdx]
					if !oversized {
						if len(rem)+len(tail) > historyMaxLineBytes {
							result.Partial = true
							oversized = true
							tail = nil
						} else {
							nextTail := make([]byte, len(rem)+len(tail))
							copy(nextTail, rem)
							copy(nextTail[len(rem):], tail)
							tail = nextTail
						}
					}
					atEOF = false
					break
				}
				seg := chunk[nl+1 : endIdx]
				endIdx = nl
				if atEOF && len(seg) == 0 && len(tail) == 0 {
					atEOF = false
					continue
				}
				atEOF = false
				if emit(seg) {
					break
				}
			}
		}
		f.Close()
		if !stopped {
			if offset > 0 {
				result.Partial = true
			} else if len(tail) > 0 || oversized {
				emit(nil)
			}
		}
	}
	if !stopped {
		for key, pt := range pending {
			finish(key, foldTurn(pt.events))
		}
	}
	for _, p := range hits {
		result.Items = append(result.Items, p)
	}
	slices.SortFunc(result.Items, func(a, b HistoryItem) int { return b.Time.Compare(a.Time) })
	return result, nil
}

var (
	historyKeyEvent   = []byte(`"event"`)
	historyKeySession = []byte(`"session"`)
	historyTrueVal    = []byte("true")
)

func extractHistoryEventFast(line []byte) (string, bool) {
	idx := bytes.Index(line, historyKeyEvent)
	if idx < 0 {
		return "", false
	}
	i := idx + len(historyKeyEvent)
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] != ':' {
		return "", false
	}
	i++
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] != '"' {
		return "", false
	}
	i++
	start := i
	for i < len(line) && line[i] != '"' {
		if line[i] == '\\' {
			return "", false
		}
		i++
	}
	if i >= len(line) {
		return "", false
	}
	return string(line[start:i]), true
}
