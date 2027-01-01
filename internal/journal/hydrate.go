package journal

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"time"
)

const defaultTailBytes int64 = 256 << 10

// RecentTurn represents a completed LLM user-assistant turn recovered from the journal tail.
type RecentTurn struct {
	User, Answer string
	At           time.Time
}

type requestTurnState struct {
	user      string
	answer    string
	route     string
	speaker   string
	at        time.Time
	completed bool
}

var (
	hydrateKeyEvent = []byte(`"event"`)
	hydrateTrueVal  = []byte("true")
)

// hydrateLineRelevant performs a zero-allocation byte pre-filter so non-dialogue
// JSONL records (progress, cancel, undelivered responses, malformed lines) skip
// full json.Unmarshal during startup hydration on slow eMMC.
func hydrateLineRelevant(line []byte) bool {
	if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
		return false
	}
	idx := bytes.Index(line, hydrateKeyEvent)
	if idx < 0 {
		return false
	}
	i := idx + len(hydrateKeyEvent)
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] != ':' {
		return true // conservative fallback for non-standard formatting
	}
	i++
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] != '"' {
		return true
	}
	i++
	start := i
	for i < len(line) && line[i] != '"' {
		if line[i] == '\\' {
			return true // escaped string; let json.Unmarshal decode it
		}
		i++
	}
	if i >= len(line) {
		return false
	}
	switch string(line[start:i]) {
	case "request", "transcript", "route":
		return true
	case "response":
		return bytes.Contains(line, hydrateTrueVal)
	default:
		return false
	}
}

// ReadRecentTurns reads up to maxBytes from the tail of the JSONL journal at path
// and returns completed, delivered LLM turns within maxAge grouped by speaker hash.
func ReadRecentTurns(path string, maxBytes int64, maxAge time.Duration) (map[string][]RecentTurn, error) {
	if path == "" {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultTailBytes
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size == 0 {
		return nil, nil
	}

	tailed := size > maxBytes
	if tailed {
		if _, err := f.Seek(size-maxBytes, io.SeekStart); err != nil {
			return nil, err
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if tailed {
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			return nil, nil
		}
		data = data[idx+1:]
	}

	states := make(map[string]*requestTurnState)
	var order []string

	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if !hydrateLineRelevant(line) {
			continue
		}
		var e Event
		if err := json.Unmarshal(line, &e); err != nil {
			continue
		}
		if e.Request == "" {
			continue
		}
		st := states[e.Request]
		if st == nil {
			st = &requestTurnState{}
			states[e.Request] = st
		}
		switch e.Event {
		case "request", "transcript":
			if e.Text != "" {
				st.user = e.Text
			}
			if e.Speaker != "" {
				st.speaker = e.Speaker
			}
		case "route":
			if e.Route != "" {
				st.route = e.Route
			}
			if e.Speaker != "" {
				st.speaker = e.Speaker
			}
		case "response":
			if !e.Delivered {
				continue
			}
			if e.Route != "" {
				st.route = e.Route
			}
			if e.Speaker != "" {
				st.speaker = e.Speaker
			}
			if e.Text != "" {
				st.answer = e.Text
				st.at = e.Time
				if !st.completed {
					st.completed = true
					order = append(order, e.Request)
				}
			}
		}
	}

	if len(order) == 0 {
		return nil, nil
	}

	now := time.Now()
	result := make(map[string][]RecentTurn)
	for _, reqID := range order {
		st := states[reqID]
		if st.route != "llm" || st.user == "" || st.answer == "" {
			continue
		}
		if maxAge > 0 && now.Sub(st.at) >= maxAge {
			continue
		}
		result[st.speaker] = append(result[st.speaker], RecentTurn{
			User:   st.user,
			Answer: st.answer,
			At:     st.at,
		})
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}
