package dialogue

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestActionDialogueLimits(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxTurns, cfg.MaxChars = 2, 512
	s := New(cfg)
	ctx := t.Context()
	_, first := s.Begin(ctx)
	s.Commit(ctx, first, "тема", "ответ", true)
	appendAnswer := func(answer string) Snapshot {
		t.Helper()
		_, ticket := s.Begin(ctx)
		if !s.FinishAction(ctx, ticket, Append, "вопрос", answer) {
			t.Fatal("action rejected")
		}
		return s.View(ctx)
	}
	for _, answer := range []string{"  ", strings.Repeat("я", cfg.MaxChars)} {
		if got := appendAnswer(answer); len(got.Messages) != 2 || !got.PrivateHistory {
			t.Fatal("empty or oversized answer displaced the topic", got)
		}
	}
	if got := appendAnswer("раз"); len(got.Messages) != 4 || !got.PrivateHistory {
		t.Fatal(got)
	}
	if got := appendAnswer("два"); len(got.Messages) != 4 || got.PrivateHistory || got.Messages[1].Content != "раз" {
		t.Fatal("turn limit", got)
	}
	if got := appendAnswer(strings.Repeat("я", 505)); len(got.Messages) != 2 {
		t.Fatal("character limit", got)
	}
}

func TestHomeRouteSharesContextExpiryAndLimits(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxTurns = 1
	s := New(cfg)
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	for _, text := range []string{"Включи свет в кабинете", "да"} {
		_, ticket := s.Begin(t.Context())
		if !s.CommitRoute(t.Context(), ticket, "home", text, "Уточнение", false) {
			t.Fatal("home turn not committed")
		}
	}
	if got := s.View(t.Context()); got.Route != "home" || len(got.Messages) != 2 || got.Messages[0].Content != "да" {
		t.Fatalf("home context ignored limits: %+v", got)
	}
	now = now.Add(301 * time.Second)
	if got := s.View(t.Context()); got.Route != "" || len(got.Messages) != 0 {
		t.Fatal("expired home confirmation remained active", got)
	}
	_, ticket := s.Begin(t.Context())
	s.Commit(t.Context(), ticket, "новый вопрос", "ответ", false)
	if got := s.View(t.Context()); got.Route != "llm" {
		t.Fatal("ordinary model turns lost route", got)
	}
}

func TestHomeQuestionIsConsumedOnceByCurrentTurn(t *testing.T) {
	s := New(DefaultConfig())
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	ctx := t.Context()
	for _, elapsed := range []time.Duration{44 * time.Second, 45 * time.Second} {
		_, question := s.Begin(ctx)
		s.CommitRoute(ctx, question, "home", "Выключи свет", "Уточните комнату.", false)
		_, older := s.Begin(ctx)
		now = now.Add(elapsed)
		_, current := s.Begin(ctx)
		if s.TakeHomeQuestion(ctx, older) {
			t.Fatal("superseded request consumed the question")
		}
		if got := s.TakeHomeQuestion(ctx, current); got != (elapsed < 45*time.Second) {
			t.Fatalf("question available after %s: %t", elapsed, got)
		}
		if s.TakeHomeQuestion(ctx, current) {
			t.Fatal("question was available twice")
		}
	}
}

func TestStoreIsolationExpiryAndReset(t *testing.T) {
	s := New(DefaultConfig())
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	a, b := WithSpeaker(t.Context(), "speaker-a"), WithSpeaker(t.Context(), "speaker-b")
	_, ticket := s.Begin(a)
	s.Commit(a, ticket, "вопрос", "ответ", true)
	s.Commit(b, ticket, "wrong", "cross-device", false)
	got := s.View(a)
	if len(got.Messages) != 2 || !got.PrivateHistory {
		t.Fatal(got)
	}
	got.Messages[0].Content = "changed"
	if s.View(a).Messages[0].Content != "вопрос" {
		t.Fatal("caller changed stored messages")
	}
	if len(s.View(b).Messages) != 0 {
		t.Fatal("another speaker saw private context")
	}
	now = now.Add(301 * time.Second)
	if len(s.View(a).Messages) != 0 {
		t.Fatal("expired memory retained")
	}
	_, old := s.Begin(a)
	s.Reset(a)
	_, newer := s.Begin(a)
	s.Commit(a, old, "old", "stale", false)
	if len(s.View(a).Messages) != 0 {
		t.Fatal("completion resurrected reset memory")
	}
	s.Commit(a, newer, "new", "fresh", false)
	if s.View(a).Messages[1].Content != "fresh" {
		t.Fatal("fresh turn missing")
	}
}
func TestStoreCancellationAndSupersededRequests(t *testing.T) {
	s := New(DefaultConfig())
	ctx, cancel := context.WithCancel(t.Context())
	_, ticket := s.Begin(ctx)
	cancel()
	s.Commit(ctx, ticket, "canceled", "answer", false)
	if len(s.View(t.Context()).Messages) != 0 {
		t.Fatal("canceled request committed")
	}
	_, older := s.Begin(t.Context())
	_, newer := s.Begin(t.Context())
	s.Commit(t.Context(), newer, "new", "answer", false)
	s.Commit(t.Context(), older, "old", "answer", false)
	if got := s.View(t.Context()); len(got.Messages) != 2 || got.Messages[0].Content != "new" {
		t.Fatal("late turn reordered conversation", got)
	}
}
func TestStoreBoundsAndDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxTurns = 2
	cfg.MaxChars = 512
	s := New(cfg)
	for _, q := range []string{"first", "second", "third"} {
		_, ticket := s.Begin(t.Context())
		s.Commit(t.Context(), ticket, q, "answer", false)
	}
	if got := s.View(t.Context()); len(got.Messages) != 4 || got.Messages[0].Content != "second" {
		t.Fatal(got)
	}
	_, ticket := s.Begin(t.Context())
	s.Commit(t.Context(), ticket, strings.Repeat("я", 513), "answer", false)
	if len(s.View(t.Context()).Messages) != 0 {
		t.Fatal("oversized dialogue retained")
	}
	cfg.Enabled = false
	s = New(cfg)
	_, ticket = s.Begin(t.Context())
	s.Commit(t.Context(), ticket, "a", "b", true)
	if len(s.View(t.Context()).Messages) != 0 {
		t.Fatal("disabled context retained memory")
	}
}
func TestStoreCapacityEvictsOldSessions(t *testing.T) {
	s := New(DefaultConfig())
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	for i := range 140 {
		now = now.Add(time.Second)
		ctx := WithSpeaker(t.Context(), strings.Repeat("a", i+1))
		_, ticket := s.Begin(ctx)
		s.Commit(ctx, ticket, "a", "b", false)
	}
	if len(s.entries) != 128 {
		t.Fatal("unbounded speaker metadata", len(s.entries))
	}
}
func TestConfigValidation(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Config{{TTLSeconds: 0, MaxTurns: 6, MaxChars: 12000}, {TTLSeconds: 300, MaxTurns: 0, MaxChars: 12000}, {TTLSeconds: 300, MaxTurns: 6, MaxChars: 0}} {
		if c.Validate() == nil {
			t.Fatal("invalid limits accepted")
		}
	}
}

func TestRequestReservationPrecedesClassification(t *testing.T) {
	s := New(DefaultConfig())
	ctx := WithSpeaker(t.Context(), "speaker-a")
	first, _, ticket := s.Start(ctx)
	_, _, again := s.Start(first)
	if ticket != again {
		t.Fatal("one request reserved multiple generations")
	}
	_, _, newer := s.Start(ctx)
	if s.Current(first, ticket) || s.Commit(first, ticket, "old", "answer", false) {
		t.Fatal("superseded request remained current")
	}
	if !s.Clear(ctx, newer) {
		t.Fatal("latest request could not clear topic")
	}
}
func TestIdleTTLDoesNotDiscardInFlightAnswer(t *testing.T) {
	cfg := DefaultConfig()
	cfg.TTLSeconds = 30
	s := New(cfg)
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	ctx, _, ticket := s.Start(t.Context())
	now = now.Add(45 * time.Second)
	s.View(ctx)
	other := WithSpeaker(t.Context(), "other-device")
	s.Begin(other)
	if !s.Current(ctx, ticket) || !s.Commit(ctx, ticket, "question", "late answer", false) {
		t.Fatal("processing time was mistaken for idle time")
	}
	if len(s.View(ctx).Messages) != 2 {
		t.Fatal("answer lost after TTL while processing")
	}
	now = now.Add(31 * time.Second)
	if len(s.View(ctx).Messages) != 0 {
		t.Fatal("completed dialogue ignored idle expiry")
	}
}

func TestCloudRefusalTicketSurvivesDialogueExpiry(t *testing.T) {
	cfg := DefaultConfig()
	cfg.TTLSeconds = 30
	s := New(cfg)
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	ctx, _, ticket := s.Start(t.Context())
	if !s.Clear(ctx, ticket) {
		t.Fatal("cloud route did not clear old topic")
	}
	now = now.Add(45 * time.Second)
	_, view, same := s.Start(ctx)
	if same != ticket || !s.Current(ctx, ticket) || len(view.Messages) != 0 {
		t.Fatal("expired topic discarded live cloud fallback ticket")
	}
}

func TestConfigValidationAllowsUpTo100Turns(t *testing.T) {
	for _, maxTurns := range []int{40, 100} {
		cfg := DefaultConfig()
		cfg.MaxTurns = maxTurns
		if err := cfg.Validate(); err != nil {
			t.Fatalf("MaxTurns=%d rejected: %v", maxTurns, err)
		}
	}
	cfg := DefaultConfig()
	cfg.MaxTurns = 101
	if cfg.Validate() == nil {
		t.Fatal("MaxTurns=101 unexpectedly accepted")
	}
}

func TestStoreHydrateRespectsTTLResetBoundsAndDefaultClaim(t *testing.T) {
	t.Run("expired tail is ignored", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.TTLSeconds = 60
		s := New(cfg)
		now := time.Unix(1000, 0)
		s.now = func() time.Time { return now }

		ctx := WithSpeaker(t.Context(), "speaker-a")
		got := s.Hydrate(SpeakerKey(ctx), []RestoredTurn{
			{User: "старый вопрос", Answer: "старый ответ", At: now.Add(-61 * time.Second)},
		})
		if got != 0 {
			t.Fatalf("expected 0 hydrated turns for expired tail, got %d", got)
		}
		if len(s.View(ctx).Messages) != 0 {
			t.Fatal("expired tail appeared in View")
		}
	})

	t.Run("reset phrase discards prior turns", func(t *testing.T) {
		s := New(DefaultConfig())
		now := time.Unix(1000, 0)
		s.now = func() time.Time { return now }

		ctx := WithSpeaker(t.Context(), "speaker-a")
		got := s.Hydrate(SpeakerKey(ctx), []RestoredTurn{
			{User: "первый вопрос", Answer: "первый ответ", At: now.Add(-30 * time.Second)},
			{User: "Начни новый разговор", Answer: "Хорошо", At: now.Add(-20 * time.Second)},
			{User: "второй вопрос", Answer: "второй ответ", At: now.Add(-10 * time.Second)},
		})
		if got != 1 {
			t.Fatalf("expected 1 post-reset turn, got %d", got)
		}
		snap := s.View(ctx)
		if len(snap.Messages) != 2 || snap.Messages[0].Content != "второй вопрос" || snap.Messages[1].Content != "второй ответ" {
			t.Fatalf("unexpected post-reset snapshot: %+v", snap)
		}
	})

	t.Run("front-trimmed to MaxTurns and MaxChars", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxTurns = 2
		cfg.MaxChars = 512
		s := New(cfg)
		now := time.Unix(1000, 0)
		s.now = func() time.Time { return now }

		ctx := WithSpeaker(t.Context(), "speaker-a")
		got := s.Hydrate(SpeakerKey(ctx), []RestoredTurn{
			{User: "   ", Answer: "ignored", At: now.Add(-40 * time.Second)},
			{User: "turn-1", Answer: strings.Repeat("a", 300), At: now.Add(-30 * time.Second)},
			{User: "turn-2", Answer: strings.Repeat("b", 300), At: now.Add(-20 * time.Second)},
			{User: "turn-3", Answer: "ans-3", At: now.Add(-10 * time.Second)},
		})
		if got != 2 {
			t.Fatalf("expected 2 trimmed turns, got %d", got)
		}
		snap := s.View(ctx)
		if len(snap.Messages) != 4 || snap.Messages[0].Content != "turn-2" || snap.Messages[2].Content != "turn-3" {
			t.Fatalf("unexpected trimmed messages: %+v", snap)
		}

		// Oversized single turn returns 0
		ctxBig := WithSpeaker(t.Context(), "speaker-big")
		if got := s.Hydrate(SpeakerKey(ctxBig), []RestoredTurn{{User: strings.Repeat("я", 513), Answer: "x", At: now}}); got != 0 {
			t.Fatalf("expected 0 for oversized single turn, got %d", got)
		}
	})

	t.Run("HydrateDefault claimed once and never overwrites live turns", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.TTLSeconds = 60
		s := New(cfg)
		now := time.Unix(1000, 0)
		s.now = func() time.Time { return now }

		liveCtx := WithSpeaker(t.Context(), "live-speaker")
		_, ticket := s.Begin(liveCtx)
		if !s.Commit(liveCtx, ticket, "живой вопрос", "живой ответ", false) {
			t.Fatal("failed to commit live turn")
		}

		// Hydrate must not overwrite live turns.
		if got := s.Hydrate(SpeakerKey(liveCtx), []RestoredTurn{{User: "hydrated", Answer: "ignored", At: now}}); got != 0 {
			t.Fatalf("Hydrate overwrote live speaker turns: got %d", got)
		}

		if got := s.HydrateDefault([]RestoredTurn{{User: "из файла", Answer: "ответ из файла", At: now.Add(-10 * time.Second)}}); got != 1 {
			t.Fatalf("expected 1 default turn, got %d", got)
		}

		// Live speaker keeps its own turns and does NOT consume defaultTurns.
		liveSnap := s.View(liveCtx)
		if len(liveSnap.Messages) != 2 || liveSnap.Messages[0].Content != "живой вопрос" {
			t.Fatalf("live speaker altered by default turns: %+v", liveSnap)
		}

		// First new speaker calling Begin claims defaultTurns once.
		firstCtx := WithSpeaker(t.Context(), "first-speaker")
		firstSnap, _ := s.Begin(firstCtx)
		if len(firstSnap.Messages) != 2 || firstSnap.Messages[0].Content != "из файла" {
			t.Fatalf("first speaker did not claim default turns: %+v", firstSnap)
		}

		// Second new speaker does not inherit already-claimed defaultTurns.
		secondCtx := WithSpeaker(t.Context(), "second-speaker")
		if len(s.View(secondCtx).Messages) != 0 {
			t.Fatal("second speaker inherited already-claimed default turns")
		}

		// HydrateDefault claimed via View also works and expires after TTL.
		s.HydrateDefault([]RestoredTurn{{User: "view-claim", Answer: "ok", At: now}})
		now = now.Add(61 * time.Second)
		lateCtx := WithSpeaker(t.Context(), "late-speaker")
		if len(s.View(lateCtx).Messages) != 0 {
			t.Fatal("expired default turns were claimed")
		}
	})
}

func TestNormalizeEquivalenceAndZeroAllocFastPath(t *testing.T) {
	ref := func(text string) string {
		return strings.Trim(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(text)), "ё", "е"), " .,!?:;«»\"")
	}
	cases := []string{
		"",
		"   ",
		"привет мир",
		"  «Привет, Ёжик!»  ",
		"А ПОЧЕМУ ЁЛКА ЗЕЛЁНАЯ?!",
		"\"...тест...\"",
		"Начни новый разговор.",
		"  \t«Что из этого?»\n ",
		"12345",
		"ещё подробнее",
	}
	for _, tc := range cases {
		got, want := Normalize(tc), ref(tc)
		if got != want {
			t.Errorf("Normalize(%q) = %q, want %q", tc, got, want)
		}
	}
	allocs := testing.AllocsPerRun(100, func() {
		if Normalize("почему небо голубое") != "почему небо голубое" {
			t.Fatal("mismatch")
		}
	})
	if allocs != 0 {
		t.Fatalf("already-normalized text allocated %.1f times, want 0", allocs)
	}
}

func TestFollowupAndResetStripLeadingWakeWord(t *testing.T) {
	for _, text := range []string{"Алиса, а зимой?", "Алиса а завтра", "Яндекс, подробнее", "Алиса, отвечай"} {
		if !IsFollowup(text) {
			t.Fatalf("expected IsFollowup(%q) == true", text)
		}
	}
	if IsFollowup("Алиса") {
		t.Fatal("bare wake word must not be treated as followup")
	}
	for _, text := range []string{"Алиса, начни новый разговор", "Яндекс сбрось диалог"} {
		if !IsReset(text) {
			t.Fatalf("expected IsReset(%q) == true", text)
		}
	}
}

func BenchmarkHotpathDialogueNormalizeFollowup(b *testing.B) {
	inputs := []string{"почему небо голубое", "А что ещё?", "  «Ёлка!» ", "подробнее"}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		_ = IsFollowup(inputs[i&3])
	}
}

func BenchmarkHotpathDialogueStartCommit(b *testing.B) {
	cfg := DefaultConfig()
	cfg.MaxTurns = 6
	s := New(cfg)
	ctx := WithSpeaker(b.Context(), "bench-speaker")
	b.ReportAllocs()
	for b.Loop() {
		turnCtx, _, ticket := s.Start(ctx)
		s.Commit(turnCtx, ticket, "какая погода завтра", "завтра ясно и тепло", false)
	}
}

func TestTrimTurnsBlockEvictionPreservesPrefix(t *testing.T) {
	t.Run("MaxTurns block eviction keeps history prefix byte-identical for consecutive turns", func(t *testing.T) {
		cfg := Config{Enabled: true, TTLSeconds: 3600, MaxTurns: 40, MaxChars: 16384}
		s := New(cfg)
		ctx := WithSpeaker(t.Context(), "speaker-long")
		commit := func(i int) Snapshot {
			t.Helper()
			_, ticket := s.Begin(ctx)
			u := "вопрос-" + string(rune('A'+i%26)) + "-" + strings.Repeat("x", 10)
			a := "ответ-" + string(rune('a'+i%26)) + "-" + strings.Repeat("y", 10)
			if !s.Commit(ctx, ticket, u, a, false) {
				t.Fatalf("commit %d failed", i)
			}
			return s.View(ctx)
		}

		// Fill up to MaxTurns (40): no eviction yet.
		for i := range 40 {
			snap := commit(i)
			if len(snap.Messages) != (i+1)*2 {
				t.Fatalf("turn %d: got %d messages, want %d", i+1, len(snap.Messages), (i+1)*2)
			}
		}

		// Turn 41 exceeds MaxTurns=40: evicts a block down to 34 turns (68 messages).
		afterTrim := commit(40)
		if len(afterTrim.Messages) != 34*2 {
			t.Fatalf("after block trim: got %d turns, want 34", len(afterTrim.Messages)/2)
		}
		stablePrefix := afterTrim.Messages

		// Next 6 consecutive turns (42..47) must NOT evict anything and must keep
		// stablePrefix byte-identical from index 0!
		for step := 1; step <= 6; step++ {
			snap := commit(40 + step)
			wantTurns := 34 + step
			if len(snap.Messages) != wantTurns*2 {
				t.Fatalf("step %d: got %d turns, want %d", step, len(snap.Messages)/2, wantTurns)
			}
			for j := range stablePrefix {
				if snap.Messages[j].Role != stablePrefix[j].Role || snap.Messages[j].Content != stablePrefix[j].Content {
					t.Fatalf("step %d: prefix shifted at msg %d: got %+v, want %+v", step, j, snap.Messages[j], stablePrefix[j])
				}
			}
		}

		// Turn 48 (41st since trim) triggers the next block trim down to 34 turns.
		nextTrim := commit(47)
		if len(nextTrim.Messages) != 34*2 {
			t.Fatalf("second block trim: got %d turns, want 34", len(nextTrim.Messages)/2)
		}
	})

	t.Run("MaxChars hysteresis trims to ~75 percent and keeps at least one turn", func(t *testing.T) {
		cfg := Config{Enabled: true, TTLSeconds: 3600, MaxTurns: 40, MaxChars: 4000}
		s := New(cfg)
		ctx := WithSpeaker(t.Context(), "speaker-chars")
		commitSized := func(tag string, totalChars int) Snapshot {
			t.Helper()
			_, ticket := s.Begin(ctx)
			u := tag + strings.Repeat("u", totalChars/2-len(tag))
			a := strings.Repeat("a", totalChars-len(u))
			if !s.Commit(ctx, ticket, u, a, false) {
				t.Fatalf("commit %s failed", tag)
			}
			return s.View(ctx)
		}

		// 8 turns * 500 chars = 4000 chars (at cap).
		for i := range 8 {
			commitSized("t"+string(rune('0'+i)), 500)
		}
		// 9th turn (4500 > 4000) trims down to <= 75% (3000 chars = 6 turns).
		afterTrim := commitSized("t8", 500)
		if len(afterTrim.Messages) != 6*2 {
			t.Fatalf("after MaxChars block trim: got %d turns, want 6", len(afterTrim.Messages)/2)
		}
		stablePrefix := afterTrim.Messages

		// Turns 10 and 11 (3500, 4000 chars) keep prefix byte-identical.
		for _, tag := range []string{"t9", "tA"} {
			snap := commitSized(tag, 500)
			for j := range stablePrefix {
				if snap.Messages[j].Role != stablePrefix[j].Role || snap.Messages[j].Content != stablePrefix[j].Content {
					t.Fatalf("MaxChars prefix shifted after %s at msg %d", tag, j)
				}
			}
		}

		// A single large turn (3600 chars > 75% of 4000, <= 4000) must be kept (never drop to 0 turns).
		big := commitSized("big", 3600)
		if len(big.Messages) != 2 || !strings.HasPrefix(big.Messages[0].Content, "big") {
			t.Fatalf("single fitting turn was evicted: %+v", big.Messages)
		}
	})

	t.Run("small window MaxTurns<=4 preserves single-turn eviction", func(t *testing.T) {
		cfg := Config{Enabled: true, TTLSeconds: 300, MaxTurns: 4, MaxChars: 4000}
		s := New(cfg)
		ctx := WithSpeaker(t.Context(), "speaker-small")
		for _, q := range []string{"t1", "t2", "t3", "t4", "t5"} {
			_, ticket := s.Begin(ctx)
			s.Commit(ctx, ticket, q, "ok", false)
		}
		snap := s.View(ctx)
		if len(snap.Messages) != 8 || snap.Messages[0].Content != "t2" || snap.Messages[6].Content != "t5" {
			t.Fatalf("small window did not keep exact 4 turns: %+v", snap.Messages)
		}
	})
}
