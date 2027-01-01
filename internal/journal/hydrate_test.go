package journal

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadRecentTurnsTailSeekCorruptLinesAndIsolation(t *testing.T) {
	t.Run("non-existent returns nil", func(t *testing.T) {
		got, err := ReadRecentTurns(filepath.Join(t.TempDir(), "missing.jsonl"), 0, time.Hour)
		if err != nil || got != nil {
			t.Fatalf("expected (nil, nil), got (%v, %v)", got, err)
		}
		got, err = ReadRecentTurns("", 0, time.Hour)
		if err != nil || got != nil {
			t.Fatalf("empty path expected (nil, nil), got (%v, %v)", got, err)
		}
		emptyPath := filepath.Join(t.TempDir(), "empty.jsonl")
		if err := os.WriteFile(emptyPath, nil, 0600); err != nil {
			t.Fatal(err)
		}
		got, err = ReadRecentTurns(emptyPath, 0, time.Hour)
		if err != nil || got != nil {
			t.Fatalf("zero-byte file expected (nil, nil), got (%v, %v)", got, err)
		}
	})

	t.Run("small file default maxBytes and no-newline tail", func(t *testing.T) {
		dir := t.TempDir()
		smallPath := filepath.Join(dir, "small.jsonl")
		now := time.Now().UTC()
		b1, _ := json.Marshal(Event{Time: now.Add(-time.Minute), Request: "r1", Event: "request", Speaker: "sp1", Text: "привет"})
		b2, _ := json.Marshal(Event{Time: now.Add(-30 * time.Second), Request: "r1", Event: "response", Route: "llm", Delivered: true, Text: "здравствуйте"})
		if err := os.WriteFile(smallPath, append(append(b1, '\n'), append(b2, '\n')...), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadRecentTurns(smallPath, 0, time.Hour)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got["sp1"]) != 1 || got["sp1"][0].User != "привет" || got["sp1"][0].Answer != "здравствуйте" {
			t.Fatalf("unexpected small-file turns: %+v", got)
		}

		noNLPath := filepath.Join(dir, "nonl.jsonl")
		if err := os.WriteFile(noNLPath, []byte(strings.Repeat("x", 200)), 0600); err != nil {
			t.Fatal(err)
		}
		got, err = ReadRecentTurns(noNLPath, 64, time.Hour)
		if err != nil || got != nil {
			t.Fatalf("no-newline tail expected (nil, nil), got (%v, %v)", got, err)
		}
	})

	t.Run("tail seek corrupt lines routes speakers and maxAge", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "conversations.jsonl")
		now := time.Now().UTC()

		marshalLine := func(ev Event) string {
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}

		// Pad prefix so file exceeds maxBytes and size-maxBytes lands mid-line inside a JSON line.
		var lines []string
		for i := range 20 {
			lines = append(lines, marshalLine(Event{
				Time:      now.Add(-2 * time.Hour),
				Request:   "old-pad-" + string(rune('a'+i)),
				Event:     "request",
				Route:     "llm",
				Text:      strings.Repeat("x", 120),
				Speaker:   "speaker-a",
				Delivered: false,
			}))
		}

		// 5) Expired turn (older than maxAge = 30m) even though in the tail.
		expiredAt := now.Add(-45 * time.Minute)
		lines = append(lines,
			marshalLine(Event{Time: expiredAt, Request: "req-expired", Event: "transcript", Speaker: "speaker-a", Text: "старый вопрос"}),
			marshalLine(Event{Time: expiredAt.Add(time.Second), Request: "req-expired", Event: "route", Route: "llm", Speaker: "speaker-a"}),
			marshalLine(Event{Time: expiredAt.Add(2 * time.Second), Request: "req-expired", Event: "response", Delivered: true, Text: "старый ответ"}),
		)

		// 3) Non-llm route (yandex) should be ignored.
		yandexAt := now.Add(-10 * time.Minute)
		lines = append(lines,
			marshalLine(Event{Time: yandexAt, Request: "req-yandex", Event: "transcript", Speaker: "speaker-a", Text: "включи музыку"}),
			marshalLine(Event{Time: yandexAt.Add(time.Second), Request: "req-yandex", Event: "route", Route: "yandex"}),
			marshalLine(Event{Time: yandexAt.Add(2 * time.Second), Request: "req-yandex", Event: "response", Delivered: true, Text: "включаю"}),
		)

		// 3) Undelivered response should be ignored.
		undelivAt := now.Add(-9 * time.Minute)
		lines = append(lines,
			marshalLine(Event{Time: undelivAt, Request: "req-undeliv", Event: "request", Speaker: "speaker-a", Text: "недоставленный"}),
			marshalLine(Event{Time: undelivAt.Add(time.Second), Request: "req-undeliv", Event: "route", Route: "llm"}),
			marshalLine(Event{Time: undelivAt.Add(2 * time.Second), Request: "req-undeliv", Event: "response", Delivered: false, Text: "черновик"}),
		)

		// 2) Malformed / truncated JSONL lines mixed in the tail.
		lines = append(lines, `{"time":"2027-01-01T00:00:00Z","event":"request","text":"broken`, `not json at all`)

		// 3 & 4) Turn 1 for speaker-a: route "llm" on the route event, progress ignored, transcript + final response paired.
		t1 := now.Add(-8 * time.Minute)
		lines = append(lines,
			marshalLine(Event{Time: t1, Request: "req-a1", Event: "request", Speaker: "speaker-a", Text: ""}),
			marshalLine(Event{Time: t1.Add(time.Second), Request: "req-a1", Event: "transcript", Text: "кто написал войну и мир"}),
			marshalLine(Event{Time: t1.Add(2 * time.Second), Request: "req-a1", Event: "route", Route: "llm"}),
			marshalLine(Event{Time: t1.Add(3 * time.Second), Request: "req-a1", Event: "progress", Delivered: true, Text: "Лев"}),
			marshalLine(Event{Time: t1.Add(4 * time.Second), Request: "req-a1", Event: "response", Delivered: true, Text: "Лев Толстой."}),
		)

		// 3 & 4) Turn 1 for speaker-b: route "llm" only on response event (no separate route event).
		t2 := now.Add(-6 * time.Minute)
		lines = append(lines,
			marshalLine(Event{Time: t2, Request: "req-b1", Event: "transcript", Speaker: "speaker-b", Text: "сколько планет"}),
			marshalLine(Event{Time: t2.Add(time.Second), Request: "req-b1", Event: "response", Route: "llm", Delivered: true, Text: "Восемь."}),
		)

		// 4) Legacy untagged turn (speaker == "").
		t3 := now.Add(-4 * time.Minute)
		lines = append(lines,
			marshalLine(Event{Time: t3, Request: "req-legacy", Event: "request", Text: "привет"}),
			marshalLine(Event{Time: t3.Add(time.Second), Request: "req-legacy", Event: "route", Route: "llm"}),
			marshalLine(Event{Time: t3.Add(2 * time.Second), Request: "req-legacy", Event: "response", Delivered: true, Text: "Привет!"}),
		)

		// 4) Turn 2 for speaker-a: ensures chronological order per speaker.
		t4 := now.Add(-2 * time.Minute)
		lines = append(lines,
			marshalLine(Event{Time: t4, Request: "req-a2", Event: "transcript", Speaker: "speaker-a", Text: "а когда он родился"}),
			marshalLine(Event{Time: t4.Add(time.Second), Request: "req-a2", Event: "route", Route: "llm"}),
			marshalLine(Event{Time: t4.Add(2 * time.Second), Request: "req-a2", Event: "response", Delivered: true, Text: "В 1828 году."}),
		)

		payload := strings.Join(lines, "\n") + "\n"
		if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}

		// Choose maxBytes so size - maxBytes lands strictly inside the padding lines (mid-line).
		tailLen := int64(0)
		for _, l := range lines[20:] {
			tailLen += int64(len(l)) + 1
		}
		maxBytes := tailLen + int64(len(lines[19])/2)
		if int64(len(payload)) <= maxBytes {
			t.Fatalf("test setup error: payload %d <= maxBytes %d", len(payload), maxBytes)
		}

		got, err := ReadRecentTurns(path, maxBytes, 30*time.Minute)
		if err != nil {
			t.Fatalf("ReadRecentTurns unexpected error: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("expected 3 speaker buckets (speaker-a, speaker-b, \"\"), got %d: %+v", len(got), got)
		}
		if len(got["speaker-a"]) != 2 {
			t.Fatalf("speaker-a expected 2 turns, got %+v", got["speaker-a"])
		}
		if got["speaker-a"][0].User != "кто написал войну и мир" || got["speaker-a"][0].Answer != "Лев Толстой." {
			t.Fatalf("unexpected speaker-a[0]: %+v", got["speaker-a"][0])
		}
		if got["speaker-a"][1].User != "а когда он родился" || got["speaker-a"][1].Answer != "В 1828 году." {
			t.Fatalf("unexpected speaker-a[1]: %+v", got["speaker-a"][1])
		}
		if !got["speaker-a"][0].At.Before(got["speaker-a"][1].At) {
			t.Fatalf("expected chronological order for speaker-a: %v vs %v", got["speaker-a"][0].At, got["speaker-a"][1].At)
		}
		if len(got["speaker-b"]) != 1 || got["speaker-b"][0].User != "сколько планет" || got["speaker-b"][0].Answer != "Восемь." {
			t.Fatalf("unexpected speaker-b: %+v", got["speaker-b"])
		}
		if len(got[""]) != 1 || got[""][0].User != "привет" || got[""][0].Answer != "Привет!" {
			t.Fatalf("unexpected legacy bucket: %+v", got[""])
		}
	})
}

func TestHydrateLineRelevantPreFilter(t *testing.T) {
	yes := []string{
		`{"event":"request","request":"r1","text":"hi"}`,
		`{"event" : "transcript", "request": "r1", "text": "hi"}`,
		`{"event":"route","request":"r1","route":"llm"}`,
		`{"event":"response","request":"r1","delivered":true,"text":"ok"}`,
		`{"event":"req\u0075est","request":"r1"}`,
	}
	for _, line := range yes {
		if !hydrateLineRelevant([]byte(line)) {
			t.Errorf("hydrateLineRelevant(%s) = false, want true", line)
		}
	}
	no := []string{
		``,
		`not json`,
		`{"event":"request","text":"truncated`,
		`{"event":"progress","request":"r1","delivered":true,"text":"part"}`,
		`{"event":"cancel","request":"r1"}`,
		`{"event":"response","request":"r1","delivered":false,"text":"draft"}`,
	}
	for _, line := range no {
		if hydrateLineRelevant([]byte(line)) {
			t.Errorf("hydrateLineRelevant(%s) = true, want false", line)
		}
	}
}
