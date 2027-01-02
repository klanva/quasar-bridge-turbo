package bridge

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

// makeSilenceOgg builds a valid chained Ogg Opus stream containing nFrames of
// 20ms RFC 6716 silence packets (16kHz decoded -> 320 samples/frame -> 20ms each).
func makeSilenceOgg(serial uint32, nFrames int) []byte {
	src := oggSpeech{serial: serial}
	head := append([]byte("OpusHead"), []byte{1, 1, 0, 0, 0x80, 0xbb, 0, 0, 0, 0, 0}...)
	tags := append([]byte("OpusTags"), make([]byte, 8)...)
	out := src.page(head, 2, 0)
	out = append(out, src.page(tags, 0, 0)...)
	var granule uint64
	for i := range nFrames {
		granule += 960
		var flags byte
		if i == nFrames-1 {
			flags = 4
		}
		out = append(out, src.page([]byte{0xf8, 0xff, 0xfe}, flags, granule)...)
	}
	return out
}

func TestWhisperStreamIncrementalO1AndActiveSpeechFrames(t *testing.T) {
	voiced, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	aperiodic, err := os.ReadFile("testdata/whisper-aperiodic.ogg")
	if err != nil {
		t.Fatal(err)
	}
	silence800ms := makeSilenceOgg(99, 40) // 40 * 20ms = 800ms trailing EPD silence

	// Feed voiced speech + 800ms trailing silence incrementally.
	ws := newWhisperStream()
	for off := 0; off < len(voiced); off += 250 {
		ws.Enqueue(voiced[off:min(off+250, len(voiced))])
		ws.Drain()
	}
	snap, snapDiag, ok := ws.SnapshotMetricsWithDiag()
	if !ok || snap.Whisper || snap.Active < 35 {
		t.Fatalf("snapshot voiced failed: ok=%v m=%+v d=%+v", ok, snap, snapDiag)
	}
	activeAtSnap := ws.ActiveSpeechFrames()
	if activeAtSnap != snap.Active {
		t.Fatalf("ActiveSpeechFrames()=%d, want %d", activeAtSnap, snap.Active)
	}

	// Append 800ms trailing silence -> PCMMS grows by ~800ms, active speech frames delta == 0!
	ws.Enqueue(silence800ms)
	ws.Drain()
	finalPCMMS, ok := ws.DrainPCMMS()
	if !ok || finalPCMMS-snapDiag.PCMMS < 700 {
		t.Fatalf("expected >=700ms PCM growth from trailing silence, got snap=%d final=%d", snapDiag.PCMMS, finalPCMMS)
	}
	totalActive, newActive, ok := ws.ActiveSpeechFramesSince(snapDiag.Frames)
	if !ok || newActive > 2 || totalActive-activeAtSnap > 2 {
		t.Fatalf("trailing 800ms silence added too many active frames (expected <=2 boundary-overlap frames): total=%d snap=%d new=%d", totalActive, activeAtSnap, newActive)
	}

	// Finish must be fast (<5ms even on slow CI; typically <0.1ms) and exact-match batch decode.
	start := time.Now()
	got, _, err := ws.FinishWithDiag()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("FinishWithDiag err=%v", err)
	}
	if elapsed > 10*time.Millisecond {
		t.Fatalf("incremental FinishWithDiag took %v, expected O(1) <10ms", elapsed)
	}
	combined := append(append([]byte(nil), voiced...), silence800ms...)
	pcm, err := decodeWhisperOpus(combined)
	if err != nil {
		t.Fatal(err)
	}
	want := acousticWhisper(pcm)
	if got != want {
		t.Fatalf("incremental Finish mismatch vs batch:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Verify aperiodic (whisper) parity too.
	wsA := newWhisperStream()
	for off := 0; off < len(aperiodic); off += 200 {
		wsA.Enqueue(aperiodic[off:min(off+200, len(aperiodic))])
		wsA.Drain()
	}
	gotA, err := wsA.Finish()
	if err != nil || !gotA.Whisper {
		t.Fatalf("aperiodic incremental Finish = (%+v, %v), want Whisper=true", gotA, err)
	}
}

func TestSpecPreTTSActiveFramesDeltaSkipsSyncWhisperDuringTrailingSilence(t *testing.T) {
	t.Setenv("QUASAR_AUTO_WHISPER", "1")
	voiced, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	silence800ms := makeSilenceOgg(101, 40) // 800ms > old 400ms raw PCM threshold

	ws := newWhisperStream()
	ws.Enqueue(voiced)
	ws.Drain()
	snap, snapDiag, ok := ws.SnapshotMetricsWithDiag()
	if !ok {
		t.Fatal("SnapshotMetricsWithDiag failed")
	}
	// Simulate 800ms trailing EPD silence arriving between Pre-TTS snapshot and EndOfUtt.
	ws.Enqueue(silence800ms)
	ws.Drain()

	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(_ context.Context, _ websocket.MessageType, data []byte) error {
			down <- decodeServerFrame(websocket.MessageBinary, data)
			return nil
		},
		&Engine{},
	)
	defer n.Close()
	n.StreamingTTS = true

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()

	doneCh := make(chan struct{})
	close(doneCh)
	// Mark snapshot whisper=true intentionally: if sync FinishWithTiming ran
	// (old raw-PCMMS check would trigger because +800ms >= 400ms), it would
	// overwrite p.inputWhisper=false (voiced) and discard Pre-TTS. With active
	// speech frame delta == 0, snapshot is reused cleanly!
	spec := &speculativeRun{
		text:              "сколько планет в солнечной системе",
		norm:              "сколько планет в солнечной системе",
		canonical:         canonicalSpecKey("сколько планет в солнечной системе"),
		decision:          RouteDecision{Route: "llm"},
		ctx:               specCtx,
		cancel:            specCancel,
		started:           time.Now(),
		preSplitter:       &sentenceSplitter{},
		preTTSID:          "pre-silence-reuse",
		preTTSText:        "Восемь планет.",
		whisperChecked:    true,
		whisper:           true,
		whisperSnapPCMMS:  snapDiag.PCMMS,
		whisperSnapActive: snap.Active,
		whisperSnapFrames: snapDiag.Frames,
		result:            Resolution{Route: "llm", Answer: "Восемь планет."},
		done:              doneCh,
	}
	p := &nativeRequest{
		id:            "req-silence-reuse",
		requestID:     "app-silence-reuse",
		text:          "сколько планет в солнечной системе",
		final:         true,
		ctx:           pctx,
		cancel:        pcancel,
		whisperStream: ws,
		spec:          spec,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.tts["pre-silence-reuse"] = p
	n.listenTurn = p
	n.mu.Unlock()
	feedSpeech(t, n, "pre-silence-reuse", 240, false)

	n.maybeResolve(p)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-down:
			if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				n.mu.Lock()
				gotW := p.inputWhisper
				n.mu.Unlock()
				if !gotW {
					t.Fatal("trailing 800ms EPD silence triggered sync whisper instead of reusing snapshot via active frames delta")
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for promoted Pre-TTS close")
		}
	}
}

func TestSpecCanonMatchFuzzyFillersAndTranslit(t *testing.T) {
	shouldMatch := [][2]string{
		// Cyrillic <-> Latin brand transliteration
		{"а у sky lake хорошее лекало", "а у скай лейк хорошее лекало"},
		{"а сыр natura сливочный хороший", "а сыр натура сливочный хороший"},
		{"кто такая bottega veneta", "кто такая боттега венета"},
		{"хорошая ли машина datsun", "хорошая ли машина дацан"},
		{"хорошая ли машина datsun", "хорошая ли машина датсун"},
		// Bounded <=2 rune edit distance on >=12-rune transcripts
		{"расскажи про черные дыры в космосе", "расскажи про черные дыры в космоса"},
		{"в каких они были нарядах расскажи", "в каких они были наряде расскажи"},
		{"сыр натура сливочный хороший", "сыр натура сливочное хороший"},
		// Harmless mid/edge filler particles with token Jaccard >= 0.85
		{"расскажи же мне про луну на ночном небе", "расскажи мне про луну на ночном небе"},
		{"а сколько планет сейчас в солнечной системе земли", "сколько планет сейчас в солнечной системе земли"},
		{"ну да расскажи мне про спутники юпитера в космосе", "расскажи мне про спутники юпитера в космосе"},
	}
	for _, pair := range shouldMatch {
		a, b := canonicalSpecKey(pair[0]), canonicalSpecKey(pair[1])
		if !specCanonMatch(a, b) {
			t.Errorf("expected specCanonMatch(%q, %q) == true (canon: %q vs %q)", pair[0], pair[1], a, b)
		}
	}

	mustNotMatch := [][2]string{
		// Digit changes must NEVER match
		{"число 100", "число 10"},
		{"пиджак рост 158 см", "пиджак рост 168 см"},
		{"события 2026 года в мире", "события 2027 года в мире"},
		// Negation polarity flips must NEVER match
		{"не включай свет в комнате", "включай свет в комнате"},
		{"кофе без сахара пожалуйста", "кофе с сахаром пожалуйста"},
		// Interrogative swaps must NEVER match
		{"где купить молоко сегодня", "как купить молоко сегодня"},
		{"кто был президентом сша", "что был президентом сша"},
		// Short (<12 rune) non-identical queries must NOT fuzzy-match
		{"погода в уфе", "погода в омске"},
		{"скажи коту", "скажи году"},
		// Low Jaccard (<0.85) with filler must NOT match
		{"а да луна", "луна"},
		// Different questions must NEVER match
		{"какая погода в москве", "какая погода в питере"},
		{"сколько лет трампу", "сколько лет маску"},
	}
	for _, pair := range mustNotMatch {
		a, b := canonicalSpecKey(pair[0]), canonicalSpecKey(pair[1])
		if specCanonMatch(a, b) {
			t.Errorf("false positive specCanonMatch(%q, %q) == true (canon: %q vs %q)", pair[0], pair[1], a, b)
		}
	}
}

func TestSpeculativeFuzzyHitRequiresRouteRuleAndWebSearchAgreement(t *testing.T) {
	var calls atomic.Int32
	eng := &Engine{LLM: completionFunc(func(_ context.Context, _ []llm.Message, _ bool) (string, error) {
		calls.Add(1)
		return "Ответ модели.", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = []RoutingRule{
		{Name: "custom_rule", Route: "llm", Match: RoutingMatch{Regex: "космоса"}},
	}
	cfg.DefaultRoute = "llm"
	if err := eng.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}

	// Rule flip ("космосе" -> default rule "", "космоса" -> "custom_rule") must reject fuzzy reuse.
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		eng,
	)
	defer n.Close()
	n.SpeculativeASR = true
	n.Metrics = NewMetricsStore(10)

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()
	doneCh := make(chan struct{})
	close(doneCh)

	p := &nativeRequest{
		id:        "rule-flip-req",
		requestID: "app-rule-flip",
		text:      "расскажи про черные дыры в космоса",
		final:     true,
		ctx:       pctx,
		cancel:    cancel,
		spec: &speculativeRun{
			text:      "расскажи про черные дыры в космосе",
			norm:      normalizeSpecText("расскажи про черные дыры в космосе"),
			canonical: canonicalSpecKey("расскажи про черные дыры в космосе"),
			decision:  RouteDecision{Route: "llm", Rule: ""},
			ctx:       specCtx,
			cancel:    specCancel,
			started:   time.Now(),
			result:    Resolution{Route: "llm", Answer: "Старый ответ."},
			done:      doneCh,
		},
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.mu.Unlock()
	n.maybeResolve(p)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected rule flip to force fresh LLM call, got calls=%d", calls.Load())
	}
	if snap := n.Metrics.Snapshot(); snap["speculative_hits"].(int) != 0 {
		t.Fatalf("expected 0 speculative_hits on rule flip, got %v", snap)
	}
}

func TestSpeculativeFlickerGraceDebounceAndTrailingImperative(t *testing.T) {
	t.Run("transient_shorter_flicker_survives_grace_window", func(t *testing.T) {
		res := &mockSpecResolver{started: make(chan string, 4), release: make(chan struct{})}
		n := NewNative(t.Context(),
			func(context.Context, websocket.MessageType, []byte) error { return nil },
			func(context.Context, websocket.MessageType, []byte) error { return nil },
			res,
		)
		defer n.Close()
		n.SpeculativeASR = true
		n.SpeculativeIdleDelay = 15 * time.Millisecond
		n.specFlickerGrace = 120 * time.Millisecond
		n.Metrics = NewMetricsStore(10)

		voice := aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
			Header: &header.TEventHeader{MessageId: "flicker-1"},
			Event:  &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}},
		}}})
		if err := n.Client(t.Context(), websocket.MessageBinary, voice); err != nil {
			t.Fatal(err)
		}

		// Trailing imperative with >=4 words MUST launch speculatively!
		fullText := "в каких они были нарядах расскажи"
		sendPartial := func(text string) {
			msg := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
				Header: &header.TEventHeader{RefMessageId: "flicker-1"},
				Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
					EndOfUtt:     new(false),
					ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
					Recognition:  []*recognition.TAsrRecognition{{Normalized: new(text)}},
				}},
			}}})
			if err := n.Server(t.Context(), websocket.MessageBinary, msg); err != nil {
				t.Fatal(err)
			}
		}

		sendPartial(fullText)
		select {
		case got := <-res.started:
			if got != fullText {
				t.Fatalf("spec launched %q, want %q", got, fullText)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("trailing imperative >=4 words did not launch speculatively")
		}

		// Transient shorter prefix flicker must NOT immediately abort p.spec!
		sendPartial("в каких они были")
		time.Sleep(35 * time.Millisecond)
		// Recover before 120ms grace expires.
		sendPartial(fullText)
		time.Sleep(130 * time.Millisecond)

		n.mu.Lock()
		req := n.requests["flicker-1"]
		stillAlive := req != nil && req.spec != nil && !req.spec.aborted.Load()
		n.mu.Unlock()
		if !stillAlive {
			t.Fatal("transient prefix flicker aborted active speculation despite recovery within grace window")
		}

		// Confirm EndOfUtt hits the surviving speculative run with 1 LLM call total!
		final := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{RefMessageId: "flicker-1"},
			Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
				EndOfUtt:     new(true),
				ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
				Recognition:  []*recognition.TAsrRecognition{{Normalized: new("В каких они были нарядах, расскажи?")}},
			}},
		}}})
		close(res.release)
		if err := n.Server(t.Context(), websocket.MessageBinary, final); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if snap := n.Metrics.Snapshot(); snap["total_turns"].(uint64) >= 1 {
				if snap["speculative_hits"].(int) != 1 {
					t.Fatalf("expected speculative_hits=1 after recovered flicker, got %v", snap)
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if res.calls.Load() != 1 {
			t.Fatalf("expected 1 LLM call, got %d", res.calls.Load())
		}
	})

	t.Run("sustained_flicker_aborts_after_grace", func(t *testing.T) {
		res := &mockSpecResolver{started: make(chan string, 4), release: make(chan struct{})}
		defer close(res.release)
		n := NewNative(t.Context(),
			func(context.Context, websocket.MessageType, []byte) error { return nil },
			func(context.Context, websocket.MessageType, []byte) error { return nil },
			res,
		)
		defer n.Close()
		n.SpeculativeASR = true
		n.SpeculativeIdleDelay = 15 * time.Millisecond
		n.specFlickerGrace = 40 * time.Millisecond

		pctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &nativeRequest{id: "flicker-2", ctx: pctx, cancel: cancel}
		n.mu.Lock()
		n.requests[p.id] = p
		n.handleSpeculativePartialLocked(p, &asr.TAsrResult{
			ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("как работает квантовый компьютер объясни")}},
		})
		n.mu.Unlock()
		select {
		case <-res.started:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("spec did not launch")
		}
		n.mu.Lock()
		origSpec := p.spec
		n.handleSpeculativePartialLocked(p, &asr.TAsrResult{
			ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("как работает")}},
		})
		n.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		if !origSpec.aborted.Load() {
			t.Fatal("sustained shorter partial did not abort spec after grace window")
		}
	})
}

func TestSpeculativePassesTraceTag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Ответ."}]}]}`)
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	handler := slog.NewTextHandler(&lockedWriter{w: &logBuf, mu: &logMu}, nil)
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(handler))
	defer slog.SetDefault(prevLogger)

	eng := &Engine{LLM: &llm.Client{API: "responses", BaseURL: srv.URL, Model: "test"}}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := eng.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		eng,
	)
	defer n.Close()
	n.SpeculativeASR = true

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{id: "trace-spec-id", tag: "spec-trace-42", ctx: pctx, cancel: cancel, specCandidate: "расскажи про марс"}
	n.tryLaunchSpeculative(p, "расскажи про марс", "расскажи про марс", canonicalSpecKey("расскажи про марс"), true)

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "spec-trace-42") {
		t.Fatalf("expected trace tag spec-trace-42 in speculative LLM logs, got:\n%s", logs)
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}

func TestAnswerCacheWorksWithBackgroundMusicForStandaloneQueries(t *testing.T) {
	var calls atomic.Int32
	eng := &Engine{
		LLM: completionFunc(func(_ context.Context, msgs []llm.Message, _ bool) (string, error) {
			n := calls.Add(1)
			return fmt.Sprintf("Ответ %d.", n), nil
		}),
		AnswerCache: NewAnswerCache(16),
	}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := eng.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}

	musicCtx := withTurnMoment(t.Context(), turnMoment{
		MusicPlaying: true,
		TrackTitle:   "Starlight",
		TrackArtist:  "Muse",
	})

	// 1. Standalone question while music plays -> populates and hits AnswerCache!
	r1, err := eng.Resolve(musicCtx, "Сколько планет в солнечной системе?")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := eng.Resolve(musicCtx, "Сколько планет в солнечной системе?")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || r1.Answer != r2.Answer {
		t.Fatalf("standalone query with background music should hit AnswerCache: calls=%d r1=%q r2=%q", calls.Load(), r1.Answer, r2.Answer)
	}

	// 2. Music-related question must bypass AnswerCache.
	if _, err := eng.Resolve(musicCtx, "Что сейчас играет?"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(musicCtx, "Что сейчас играет?"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("music query must bypass AnswerCache, got calls=%d want 3", calls.Load())
	}

	// 3. Anaphoric comment while music plays must bypass AnswerCache.
	if _, err := eng.Resolve(musicCtx, "Вот это лучше"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(musicCtx, "Вот это лучше"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 5 {
		t.Fatalf("anaphoric query with music must bypass AnswerCache, got calls=%d want 5", calls.Load())
	}
}

func TestSentenceCutTightenedFirstChunkAndSafeDots(t *testing.T) {
	// 1. firstClauseMinRunes = 18 avoids 2-word prosody shatter (<18) while cutting at >=18 runes.
	var sShort sentenceSplitter
	if got := sShort.Feed("Да, это правда,"); len(got) != 0 {
		t.Fatalf("15-rune comma should wait until >=18 runes, got %q", got)
	}
	var sClause sentenceSplitter
	if got := sClause.Feed("Сегодня в столице,"); !slices.Equal(got, []string{"Сегодня в столице,"}) {
		t.Fatalf("expected 18-rune clause cut (>=18), got %q", got)
	}

	// 2. firstWordFallbackRunes = 42 cuts long run-on earlier than 65 runes.
	var sWord sentenceSplitter
	runOn := "Космический телескоп Джеймс Уэбб сделал новые снимки далёких галактик "
	if got := sWord.Feed(runOn); len(got) != 1 || len([]rune(got[0])) < 40 || len([]rune(got[0])) > 55 {
		t.Fatalf("expected word fallback around 42-55 runes, got %q (len=%d)", got, len([]rune(strings.Join(got, ""))))
	}

	// 3. Safe '.' cuts after digits, Latin words, and short Russian words when followed by space or newline.
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"Да. Это действительно так.", []string{"Да.", "Это действительно так."}},
		{"Да.\nКонечно.", []string{"Да.", "Конечно."}},
		{"49. Это квадрат семи.", []string{"49.", "Это квадрат семи."}},
		{"Ему 49. Он живёт в Москве.", []string{"Ему 49.", "Он живёт в Москве."}},
		{"Sky Lake. Отличная школьная форма.", []string{"Sky Lake.", "Отличная школьная форма."}},
		{"Sky Lake.\nОтличная марка.", []string{"Sky Lake.", "Отличная марка."}},
		{"Скай Лейк. Отличная форма.", []string{"Скай Лейк.", "Отличная форма."}},
	} {
		var s sentenceSplitter
		got := s.Feed(tc.in)
		if rem, _, _ := s.Flush(); rem != "" {
			got = append(got, rem)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("Feed(%q) => %q, want %q", tc.in, got, tc.want)
		}
	}

	// 4. Abbreviations, decimals, and numbered list prefixes remain strictly protected!
	for _, protected := range []string{
		"И т.д. и т.п. далее",
		"В 1995 г. указом",
		"Адрес ул. Ленина",
		"Дом д. 5 корпус",
		"Цена 500 руб. за штуку",
		"Примерно 3.5 метра",
		"1. Первый пункт списка",
	} {
		var s sentenceSplitter
		if got := s.Feed(protected); len(got) != 0 {
			t.Errorf("protected phrase %q split prematurely into %q", protected, got)
		}
	}
}

func TestWaitWhisperReadyCappedAt20ms(t *testing.T) {
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		nil,
	)
	defer n.Close()

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id:          "cap-whisper",
		ctx:         pctx,
		cancel:      cancel,
		whisperDone: make(chan struct{}), // never closed
	}
	start := time.Now()
	n.waitWhisperReady(p)
	elapsed := time.Since(start)
	if elapsed < 15*time.Millisecond || elapsed > 200*time.Millisecond {
		t.Fatalf("waitWhisperReady elapsed %v, want bounded near 20ms cap", elapsed)
	}
}

func TestOggLeadInFramesWarmVsCold(t *testing.T) {
	if got := audioLeadInFrames(false); got != 4 {
		t.Fatalf("cold audioLeadInFrames(false) = %d, want 4", got)
	}
	if got := audioLeadInFrames(true); got != 2 {
		t.Fatalf("warm audioLeadInFrames(true) = %d, want 2", got)
	}

	countPages := func(leadIn int) (int, time.Duration) {
		o := oggSpeech{leadInFrames: leadIn}
		o.next()
		out, err := o.feed(speechFixture(51))
		if err != nil {
			t.Fatal(err)
		}
		if err := o.endSource(); err != nil {
			t.Fatal(err)
		}
		out = append(out, o.finish()...)
		pages := 0
		for len(out) > 0 {
			n := int(out[26])
			size := 27 + n
			for _, s := range out[27 : 27+n] {
				size += int(s)
			}
			out = out[size:]
			pages++
		}
		return pages, o.duration()
	}

	warmPages, warmDur := countPages(audioLeadInFrames(true))
	coldPages, coldDur := countPages(audioLeadInFrames(false))
	if warmPages != 2+2+1 || warmDur != 60*time.Millisecond {
		t.Fatalf("warm Ogg lead-in: pages=%d dur=%v, want 5 pages / 60ms", warmPages, warmDur)
	}
	if coldPages != 2+4+1 || coldDur != 100*time.Millisecond {
		t.Fatalf("cold Ogg lead-in: pages=%d dur=%v, want 7 pages / 100ms", coldPages, coldDur)
	}
}

func TestSearchCuesOffByDefaultAndNoBlindEarlyRegex(t *testing.T) {
	// Default zero-value Native and RuntimeTuning keep SearchCues OFF.
	nDef := &Native{}
	if nDef.searchCuesEnabled() {
		t.Fatal("SearchCues must be OFF by default on Native")
	}
	nDef.Tuning = &RuntimeTuning{}
	if nDef.searchCuesEnabled() {
		t.Fatal("SearchCues must be OFF by default on RuntimeTuning")
	}

	cache := newWebCueCache()
	speak := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "s-noblink", StreamId: new(int64(10))},
		Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
	}}}
	ogg := speechFixture(10)
	for _, phrase := range webSearchCueTexts {
		cache.put(phrase, speak, [][]byte{ogg}, 500)
	}

	var speakCount atomic.Int32
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(_ context.Context, _ websocket.MessageType, data []byte) error {
			f := decodeServerFrame(websocket.MessageBinary, data)
			if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				speakCount.Add(1)
			}
			return nil
		},
		nil,
	)
	defer n.Close()
	n.SearchCues = true
	n.webCues = cache
	n.EarlyCueDelay = 20 * time.Millisecond  // blind legacy regex delay MUST be ignored
	n.SlowCueDelay = 140 * time.Millisecond  // slow timer still works

	// 1. False-positive regex query ("сегодня") must NOT fire at 20ms EarlyCueDelay!
	p1ctx, p1cancel := context.WithCancel(t.Context())
	defer p1cancel()
	p1 := &nativeRequest{id: "no-blind-1", requestID: "app-nb1", ctx: p1ctx, cancel: p1cancel}
	n.mu.Lock()
	n.requests[p1.id] = p1
	n.listenTurn = p1
	n.mu.Unlock()
	stop1 := n.startEarlyCueTimer(p1, "Мой муж сегодня сделал мясо по дижонски")
	time.Sleep(60 * time.Millisecond)
	if got := speakCount.Load(); got != 0 {
		stop1()
		t.Fatalf("blind 20ms EarlyCueDelay fired on false-positive regex query (%d cues)", got)
	}
	// After SlowCueDelay (140ms) it fires cleanly.
	deadline := time.After(400 * time.Millisecond)
	for speakCount.Load() == 0 {
		select {
		case <-deadline:
			stop1()
			t.Fatal("SlowCueDelay cue did not fire")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	stop1()

	// 2. Real onWebSearchStart SSE event (triggerWebSearchCue) fires immediately (<50ms)!
	speakCount.Store(0)
	p2ctx, p2cancel := context.WithCancel(t.Context())
	defer p2cancel()
	p2 := &nativeRequest{id: "sse-now-2", requestID: "app-nb2", ctx: p2ctx, cancel: p2cancel}
	n.mu.Lock()
	n.requests[p2.id] = p2
	n.listenTurn = p2
	n.mu.Unlock()
	start := time.Now()
	n.triggerWebSearchCue(p2)
	deadline = time.After(200 * time.Millisecond)
	for speakCount.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("real onWebSearchStart cue did not fire immediately")
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
	if time.Since(start) >= n.SlowCueDelay {
		t.Fatalf("real onWebSearchStart cue waited for SlowCueDelay (%v)", time.Since(start))
	}
}

func TestSentenceSplitterChunk2IntermediateThresholds(t *testing.T) {
	// Chunk #1 cuts at comma >=18 runes; Chunk #2 (s.emitted == 1) cuts at intermediate
	// 38-rune comma (instead of starving until 90 runes!), preventing mid-sentence stutter.
	var s sentenceSplitter
	first := s.Feed("Да, это чистая правда, ")
	if !slices.Equal(first, []string{"Да, это чистая правда,"}) {
		t.Fatalf("chunk #1 = %q, want 1 clause chunk", first)
	}
	// 42-rune clause on Chunk #2 must cut immediately at comma (>=38, <90).
	second := s.Feed("петарда может полететь в любую сторону, и травмировать")
	if !slices.Equal(second, []string{"петарда может полететь в любую сторону,"}) {
		t.Fatalf("chunk #2 did not cut at 38-rune comma: got %q", second)
	}
	// Chunk #3 (s.emitted == 2) widens back to 90-rune clause threshold.
	if third := s.Feed(" рядом стоящих людей, но потом всё равно"); len(third) != 0 {
		t.Fatalf("chunk #3 should hold 90-rune clause threshold, got %q", third)
	}

	// Chunk #2 word-boundary fallback fires at >=70 runes (instead of 140).
	var sWord sentenceSplitter
	if got := sWord.Feed("Первое предложение."); len(got) != 1 {
		t.Fatalf("chunk #1 = %q", got)
	}
	chunk2RunOn := "Второе длинное предложение без запятых которое продолжает спокойно объяснять суть вопроса дальше "
	if got := sWord.Feed(chunk2RunOn); len(got) != 1 || len([]rune(got[0])) < 65 || len([]rune(got[0])) > 90 {
		t.Fatalf("chunk #2 word fallback expected ~70 runes, got %q (len=%d)", got, len([]rune(strings.Join(got, ""))))
	}
}

func TestPrimeDeferredLocalWarm140msCold220msAnd40msSilenceBurst(t *testing.T) {
	// 1. Verify oggSpeech.silence() emits 2 x 20ms = 40ms (1920 samples @ 48kHz).
	var o oggSpeech
	o.next()
	_ = o.silence()
	if o.duration() != 40*time.Millisecond {
		t.Fatalf("silence() burst duration = %v, want 40ms", o.duration())
	}

	// 2. Verify primeDeferredLocal sends 140ms when musicPlaying=true and 220ms when cold/idle.
	speak := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "s-prime", StreamId: new(int64(10))},
		Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
	}}}
	head, tags, ok := extractOggHeadAndTags(speechFixture(10))
	if !ok {
		t.Fatal("extractOggHeadAndTags failed")
	}
	primerCache := &opusPrimerCache{}
	primerCache.put(speak, head, tags)
	primer := primerCache.get()

	for _, tc := range []struct {
		name         string
		musicPlaying bool
		wantDur      time.Duration
	}{
		{"warm_music_140ms", true, 140 * time.Millisecond},
		{"cold_idle_220ms", false, 220 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := NewNative(t.Context(),
				func(context.Context, websocket.MessageType, []byte) error { return nil },
				func(context.Context, websocket.MessageType, []byte) error { return nil },
				nil,
			)
			defer n.Close()
			pctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &nativeRequest{
				id:                "prime-" + tc.name,
				requestID:         "app-" + tc.name,
				ctx:               pctx,
				cancel:            cancel,
				musicPlaying:      tc.musicPlaying,
				progressAudioDone: make(chan struct{}),
			}
			if err := n.primeDeferredLocal(p, primer); err != nil {
				t.Fatal(err)
			}
			cancel() // stop waitAudio pump immediately after primer check
			n.serverMu.Lock()
			gotDur := p.audio.duration()
			n.serverMu.Unlock()
			if gotDur != tc.wantDur {
				t.Fatalf("%s: primed audio duration = %v, want %v", tc.name, gotDur, tc.wantDur)
			}
		})
	}
}

func TestFastAudioCacheSpeculativeHitCaptureAndDynamicExclusion(t *testing.T) {
	// 1. Dynamic time/date Russian phrases without digits must NEVER enter ttsAudioCache.
	if maxFastAudioCacheEntries < 64 {
		t.Fatalf("maxFastAudioCacheEntries = %d, want >= 64", maxFastAudioCacheEntries)
	}
	for _, dyn := range []string{
		"Сейчас четырнадцать часов тридцать две минуты.",
		"Сейчас ровно восемь часов.",
		"Сегодня четверг, второе января.",
		"До Нового года 5 дней.",
	} {
		if isStaticFastPathPhrase(dyn) {
			t.Errorf("dynamic phrase %q must NOT be cached in ttsAudioCache", dyn)
		}
	}
	for _, stat := range []string{
		"Всегда рада помочь!",
		"С удовольствием!",
		"Привет! Слушаю тебя.",
	} {
		if !isStaticFastPathPhrase(stat) {
			t.Errorf("static phrase %q should be cacheable in ttsAudioCache", stat)
		}
	}

	// 2. Speculative fastpath MISS captures into n.fastAudio; repeat HIT skips live WAN TtsGenerate!
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	eng := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		t.Fatal("fastpath must not call LLM")
		return "", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := eng.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	// Use a deterministic fastpath resolver wrapper so both turns produce the exact same static reply.
	const fixedReply = "Всегда рада помочь!"
	fixedRes := &fixedFastPathResolver{Engine: eng, ans: fixedReply}

	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, fixedRes)
	defer n.Close()
	n.StreamingTTS = true
	n.SpeculativeASR = true
	n.fastAudio = newTTSAudioCache(maxFastAudioCacheEntries)

	// Turn 1: cache cold -> single-word fastpath launches in ~80ms, synthesizes Pre-TTS, and captures into fastAudio!
	p1ctx, p1cancel := context.WithCancel(t.Context())
	defer p1cancel()
	p1 := &nativeRequest{id: "fp-spec-1", requestID: "app-fps-1", ctx: p1ctx, cancel: p1cancel}
	n.mu.Lock()
	n.requests[p1.id] = p1
	n.listenTurn = p1
	t0 := time.Now()
	n.handleSpeculativePartialLocked(p1, &asr.TAsrResult{
		ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
		Recognition:  []*recognition.TAsrRecognition{{Normalized: new("спасибо")}},
	})
	n.mu.Unlock()

	var preID string
	deadline := time.After(500 * time.Millisecond)
	for preID == "" {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" {
				preID = f.Client.GetEvent().GetHeader().GetMessageId()
			}
		case <-deadline:
			t.Fatal("single-word fastpath speculative Pre-TTS did not launch promptly")
		}
	}
	if elapsed := time.Since(t0); elapsed > 250*time.Millisecond {
		t.Fatalf("single-word fastpath idle delay too slow: %v (expected ~80ms)", elapsed)
	}
	feedSpeech(t, n, preID, 310, false)
	if n.fastAudio.get(fixedReply) == nil {
		t.Fatal("speculative fastpath Pre-TTS did not capture audio into n.fastAudio")
	}

	// Turn 2: cache warm -> tryLaunchSpeculative MUST skip live WAN TtsGenerate completely!
	for len(up) > 0 {
		<-up
	}
	p2ctx, p2cancel := context.WithCancel(t.Context())
	defer p2cancel()
	p2 := &nativeRequest{id: "fp-spec-2", requestID: "app-fps-2", ctx: p2ctx, cancel: p2cancel, specCandidate: "спасибо"}
	n.mu.Lock()
	n.requests[p2.id] = p2
	n.listenTurn = p2
	n.mu.Unlock()
	n.tryLaunchSpeculative(p2, "спасибо", "спасибо", canonicalSpecKey("спасибо"), true)
	time.Sleep(40 * time.Millisecond)
	for len(up) > 0 {
		if f := <-up; f.Kind() == "TtsGenerate" {
			t.Fatalf("warm fastAudio cache unexpectedly sent live WAN TtsGenerate: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	}
	// EndOfUtt delivers directly from RAM cache with 0 TtsGenerate calls!
	for len(down) > 0 {
		<-down
	}
	n.mu.Lock()
	p2.text = "Спасибо"
	p2.final = true
	n.mu.Unlock()
	n.maybeResolve(p2)

	var sawSpeak, sawAudio, sawClose bool
	deadline = time.After(2 * time.Second)
	for !(sawSpeak && sawAudio && sawClose) {
		select {
		case f := <-down:
			if f.Server == nil {
				sawAudio = true
			} else if f.Server.GetEvent().GetTtsSpeak() != nil {
				sawSpeak = true
			} else if f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatalf("warm cached speculative fastpath did not deliver audio: speak=%v audio=%v close=%v", sawSpeak, sawAudio, sawClose)
		}
	}
	for len(up) > 0 {
		if f := <-up; f.Kind() == "TtsGenerate" {
			t.Fatalf("warm fastAudio delivery sent live WAN TtsGenerate: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	}
}

type fixedFastPathResolver struct {
	*Engine
	ans string
}

func (f *fixedFastPathResolver) PreviewFastPath(text string) (string, bool) {
	if _, ok := f.Engine.PreviewFastPath(text); ok {
		return f.ans, true
	}
	return "", false
}

func (f *fixedFastPathResolver) PreviewRoute(ctx context.Context, text string) RouteDecision {
	d := f.Engine.PreviewRoute(ctx, text)
	if d.Route == "fastpath" {
		d.fastPathAnswer = f.ans
		d.hasFastPath = true
	}
	return d
}

func TestMomentNoteDoesNotBreakAutoReasoningSimple(t *testing.T) {
	gotEffort := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(r.Body)
		if strings.Contains(raw.String(), `"effort":"none"`) {
			gotEffort <- "none"
		} else {
			gotEffort <- raw.String()
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Стих готов."}]}]}`)
	}))
	defer srv.Close()

	e := &Engine{
		LLM:           &llm.Client{API: "responses", BaseURL: srv.URL, Model: "test"},
		AutoReasoning: true,
	}
	musicCtx := withTurnMoment(t.Context(), turnMoment{
		MusicPlaying: true,
		TrackTitle:   "Chihuahua",
		TrackArtist:  "Mambo King",
	})
	if _, err := e.Fallback(musicCtx, "Сочини стих про космос"); err != nil {
		t.Fatal(err)
	}
	if eff := <-gotEffort; eff != "none" {
		t.Fatalf("momentNote broke AutoReasoning/ngram.Simple: got %s, want effort=none", eff)
	}
}

func TestBargeInNewVoiceInputCancelsPreviousTurn(t *testing.T) {
	upCancels := make(chan string, 16)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		f := wire.Decode(data, wire.ClientToServer)
		if c := f.Client.GetEvent().GetCancelRequest(); c != nil {
			upCancels <- c.GetRequestMessageId()
		}
		return nil
	}, func(context.Context, websocket.MessageType, []byte) error { return nil }, nil)
	defer n.Close()

	prevCtx, prevCancel := context.WithCancel(t.Context())
	defer prevCancel()
	prev := &nativeRequest{
		id:        "prev-turn",
		ctx:       prevCtx,
		cancel:    prevCancel,
		ttsID:     "prev-tts-1",
		nextTTSID: "prev-tts-2",
	}
	n.mu.Lock()
	n.requests[prev.id] = prev
	n.tts[prev.ttsID] = prev
	n.tts[prev.nextTTSID] = prev
	n.listenTurn = prev
	n.mu.Unlock()

	newVoice := aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "new-turn"},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-new-turn")},
			Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}},
		}},
	}}})
	if err := n.Client(t.Context(), websocket.MessageBinary, newVoice); err != nil {
		t.Fatal(err)
	}

	n.mu.Lock()
	canceled := prev.canceled
	n.mu.Unlock()
	if !canceled || prevCtx.Err() == nil {
		t.Fatalf("new VoiceInput did not cancel previous listenTurn: canceled=%v ctxErr=%v", canceled, prevCtx.Err())
	}

	var got []string
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case id := <-upCancels:
			got = append(got, id)
		case <-deadline:
			t.Fatalf("expected async cancels for prev ttsID + nextTTSID, got %v", got)
		}
	}
	if !slices.Contains(got, "prev-tts-1") || !slices.Contains(got, "prev-tts-2") {
		t.Fatalf("missing prev TTS cancels on barge-in VoiceInput: got %v", got)
	}
}

func TestSpeculativeFuzzyHitIgnoresWebSearchDiffWhenSmartWebSearchOff(t *testing.T) {
	var calls atomic.Int32
	eng := &Engine{
		LLM: completionFunc(func(_ context.Context, _ []llm.Message, _ bool) (string, error) {
			calls.Add(1)
			return "Свежий ответ.", nil
		}),
		SmartWebSearch: false, // default OFF
	}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := eng.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		eng,
	)
	defer n.Close()
	n.SpeculativeASR = true
	n.Metrics = NewMetricsStore(10)

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()
	doneCh := make(chan struct{})
	close(doneCh)

	// "расскажи про черные дыры в космосе" vs "расскажи про черные дыры в космоса":
	// even if one hypothetical trigger differed, SmartWebSearch=false must allow the fuzzy spec hit!
	p := &nativeRequest{
		id:        "sws-off-hit",
		requestID: "app-sws-off",
		text:      "почему небо голубое сегодня днем",
		final:     true,
		ctx:       pctx,
		cancel:    cancel,
		spec: &speculativeRun{
			text:      "почему небо голубое сегодн днем", // <=2 rune ASR drift flipping temporal regex!
			norm:      normalizeSpecText("почему небо голубое сегодн днем"),
			canonical: canonicalSpecKey("почему небо голубое сегодн днем"),
			decision:  RouteDecision{Route: "llm", Rule: ""},
			ctx:       specCtx,
			cancel:    specCancel,
			started:   time.Now(),
			result:    Resolution{Route: "llm", Answer: "Спекулятивный ответ."},
			done:      doneCh,
		},
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.mu.Unlock()
	n.maybeResolve(p)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if snap := n.Metrics.Snapshot(); snap["total_turns"].(uint64) >= 1 {
			if snap["speculative_hits"].(int) != 1 {
				t.Fatalf("expected speculative_hits=1 when SmartWebSearch=false, got %v", snap)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 0 {
		t.Fatalf("SmartWebSearch=false wrongly vetoed fuzzy speculative hit (calls=%d)", calls.Load())
	}
}

func TestSkipWebSearchForSmartModeAll31LiveQueriesAndZeroSearchChat(t *testing.T) {
	// ALL 31+ genuine live-web queries from real Mini 2 full_timeline.txt + weather/prices:
	// MUST return skip=false (100% live-web recall, ZERO false skips!).
	liveWebQueries := []string{
		"Там datsun же у нас да есть в санкт петербурге как он работает на новогодних каникулах",
		"Нет это который буддийский храм дацан",
		"Алиса а когда там экскурсии будут когда можно рассчитывать на экскурсии в дацане",
		"5 числа тоже в 5 вечера да",
		"А сыр natura сливочный хороший",
		"Сыр natura хороший сыр",
		"Как 2 числа провести очень хорошо время выходной",
		"Расскажи как в петербурге встретили 2027 год",
		"Чья это была идея провести именно так новогоднюю ночь",
		"А писали в новостях какие то люди пострадали в новогоднюю ночь в санкт петербурге от петард",
		"Они живы",
		"2027 это год козы",
		"Какие цвета 2027 года",
		"А в мире моды какие сейчас актуальные цвета",
		"Расскажи как илон маск встретил 2027 год",
		"Так он встречал новый год с дональдом трампом",
		"А кто это шивон зирис",
		"Как их зовут детей",
		"А где они познакомились с илоном маском шион зиллис этот",
		"Про каких еще расскажешь знаменитостей как отпраздновали",
		"Про зарубежных",
		"Как отметил дональд трамп новый год",
		"Когда день рождения его",
		"Вот эти 700 гостей они это кто что это за люди",
		"А был ли у них салют",
		"А что было на ужин у них",
		"А что у них на завтрак было у этих гостей",
		"А в каких они были нарядах расскажи",
		"Это же принц уильямс хотел недавно воевать против россии",
		"Да принц гарри и все это восприняли так как будто он хочет воевать против россии",
		"А одежда sky lake продается на озоне",
		"А у sky lake хорошее лекало",
		"А если нужно купить например пиджак рост 158 1000 за полторы то это какой мне надо рассмотреть",
		"Какая завтра погода в санкт петербурге",
		"До скольки сегодня перекресток работает",
		"А когда у мелании трамп день рождения",
	}
	for _, q := range liveWebQueries {
		if skipWebSearchForSmartMode(q, nil) {
			t.Errorf("FALSE SKIP on live-web query %q (must keep web_search ON!)", q)
		}
	}

	// Unambiguous zero-search reactions/banter/compliments and timeless science/advice/etymology:
	// MUST return skip=true (strip web_search -> <1s, 645 tokens!).
	zeroSearchQueries := []string{
		"да",
		"понятно",
		"ты права",
		"да ты права",
		"у меня прекрасные дела",
		"береженого бог бережет да",
		"муж золотой",
		"получилось очень вкусно",
		"надо всей душой отдохнуть правда",
		"нужно же чилить правильно",
		"я не покупаю петарды",
		"мелания еще та красотка правда",
		"Мой муж сегодня сделал мясо по дижонски",
		"почему небо голубое",
		"как быстро проснуться утром",
		"а если кофе нельзя",
		"как следует выдохнуть научи",
		"что они означают",
		"Сочини стих про космос",
		"Как переводится come easy?",
	}
	for _, q := range zeroSearchQueries {
		if !skipWebSearchForSmartMode(q, nil) {
			t.Errorf("expected skipWebSearchForSmartMode(%q) == true", q)
		}
	}

	// Follow-up "а если ..." inherits live-web grounding when earlier turn needed web_search,
	// and skips web_search when earlier turn was timeless advice.
	timelessHistory := []llm.Message{{Role: "user", Content: "как быстро проснуться утром"}}
	if !skipWebSearchForSmartMode("а если кофе нельзя", timelessHistory) {
		t.Fatal("follow-up to timeless advice should skip web_search")
	}
	liveHistory := []llm.Message{{Role: "user", Content: "Как отметил дональд трамп новый год"}}
	if skipWebSearchForSmartMode("а если завтра приехать туда", liveHistory) {
		t.Fatal("follow-up to live-web turn must keep web_search")
	}
}
