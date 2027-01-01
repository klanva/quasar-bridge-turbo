package bridge

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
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

func TestSentenceSplitterV6ImmediateRussianCutsAndGuards(t *testing.T) {
	// Immediate clause cut on comma/dash without trailing space once >=24 runes.
	var s1 sentenceSplitter
	if got := s1.Feed("Сегодня в столице пасмурно,"); !slices.Equal(got, []string{"Сегодня в столице пасмурно,"}) {
		t.Fatalf("expected immediate comma cut at EOB, got %q", got)
	}

	// Digit guard: decimal comma "3,14" and time colon "12:30" must NOT split at EOB.
	var s2 sentenceSplitter
	if got := s2.Feed("Сегодня на улице около 12:"); len(got) != 0 {
		t.Fatalf("digit colon should not split at EOB, got %q", got)
	}
	var s3 sentenceSplitter
	if got := s3.Feed("Число пи приблизительно 3,"); len(got) != 0 {
		t.Fatalf("digit comma should not split at EOB, got %q", got)
	}

	// Immediate Cyrillic period cut at EOB for >=3-letter Cyrillic word on first chunk.
	var s4 sentenceSplitter
	if got := s4.Feed("Погода отличная."); !slices.Equal(got, []string{"Погода отличная."}) {
		t.Fatalf("expected immediate Cyrillic dot cut at EOB, got %q", got)
	}
	// Domains and abbreviations must still wait for whitespace.
	var s5 sentenceSplitter
	if got := s5.Feed("Сайт example."); len(got) != 0 {
		t.Fatalf("ASCII domain dot should not cut at EOB, got %q", got)
	}
	var s6 sentenceSplitter
	if got := s6.Feed("В 1995 г."); len(got) != 0 {
		t.Fatalf("abbreviation dot should not cut at EOB, got %q", got)
	}

	// Bare-number tail guard on word fallback (>=65 runes): must NOT split right after "15 " before "градусов".
	var s7 sentenceSplitter
	prefix := "По текущему прогнозу днём в городе сохранится прохладная погода около 15 "
	if got := s7.Feed(prefix); len(got) != 0 {
		t.Fatalf("bare number tail should not split, got %q", got)
	}
	if got := s7.Feed("градусов "); !slices.Equal(got, []string{strings.TrimSpace(prefix + "градусов")}) {
		t.Fatalf("expected clean split after unit word, got %q", got)
	}

	// Unclosed markdown bold / brackets must suppress mid-token word fallback.
	var s8 sentenceSplitter
	if got := s8.Feed("Открой **важную новость "); len(got) != 0 {
		t.Fatalf("unclosed **bold should not split mid-span, got %q", got)
	}
	var s9 sentenceSplitter
	if got := s9.Feed("Подробнее [на сайте "); len(got) != 0 {
		t.Fatalf("unclosed [bracket should not split mid-link, got %q", got)
	}
}

func TestCanonicalSpecKeyAndSpeculativeITNHit(t *testing.T) {
	if got, want := canonicalSpecKey("Ну, сколько стоит айфон шестнадцать, пожалуйста?"), canonicalSpecKey("Сколько стоит айфон 16?"); got != want {
		t.Fatalf("canonicalSpecKey mismatch: %q vs %q", got, want)
	}
	if got, want := canonicalSpecKey("События две тысячи двадцать шесть"), canonicalSpecKey("События 2026"); got != want {
		t.Fatalf("year canonicalSpecKey mismatch: %q vs %q", got, want)
	}
	// Negations must NEVER be stripped as fillers.
	if canonicalSpecKey("не включай свет") == canonicalSpecKey("включай свет") {
		t.Fatal("negation was wrongly stripped by canonicalSpecKey")
	}

	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	var llmCalls atomic.Int32
	engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
		llmCalls.Add(1)
		if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
			onDelta("Айфон 16 стоит от семидесяти тысяч рублей.")
		}
		if onDone := llm.TextDoneForTest(ctx); onDone != nil {
			onDone()
		}
		return "Айфон 16 стоит от семидесяти тысяч рублей.", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := engine.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, engine)
	defer n.Close()
	n.StreamingTTS = true
	n.SpeculativeASR = true
	n.SpeculativeIdleDelay = 15 * time.Millisecond

	voiceIn := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "spec-itn-req"},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-spec-itn")},
			Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}},
		}},
	}}}
	voiceBytes, err := (wire.Frame{Client: voiceIn, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Client(t.Context(), websocket.MessageBinary, voiceBytes); err != nil {
		t.Fatal(err)
	}
	<-up // consume gated VoiceInput

	// Partial 1 uses spoken number + filler.
	partial1 := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-itn-1", RefMessageId: "spec-itn-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("ну сколько стоит айфон шестнадцать")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial1)); err != nil {
		t.Fatal(err)
	}
	<-down

	// Wait for speculative pre-TTS before EndOfUtt.
	var preTTSID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" {
			t.Fatalf("expected speculative pre-TTS, got %s", f.Kind())
		}
		preTTSID = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("speculative pre-TTS did not launch")
	}

	// Partial 2 is canonical-equivalent (Yandex ITN switches "шестнадцать" -> "16") — MUST NOT abort!
	partial2 := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-itn-2", RefMessageId: "spec-itn-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("сколько стоит айфон 16")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial2)); err != nil {
		t.Fatal(err)
	}
	<-down

	feedSpeech(t, n, preTTSID, 95, false)

	// Final EndOfUtt has ITN digits + trailing courtesy filler — must count as SPEC HIT (1 LLM call total!).
	finalASR := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-itn-3", RefMessageId: "spec-itn-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(true),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Сколько стоит айфон 16, пожалуйста?")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(finalASR)); err != nil {
		t.Fatal(err)
	}

	var sawSpeak, sawAudio, sawClose bool
	deadline := time.After(2 * time.Second)
	for !(sawSpeak && sawAudio && sawClose) {
		select {
		case f := <-down:
			if f.Server == nil && len(f.Raw) > 4 && binary.BigEndian.Uint32(f.Raw[:4]) == 95 {
				sawAudio = true
			} else if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				sawSpeak = true
			} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for canonical spec hit delivery: speak=%v audio=%v close=%v", sawSpeak, sawAudio, sawClose)
		}
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 LLM call on canonical ITN spec hit, got %d", llmCalls.Load())
	}
}

func TestPreviewRouteDialogueFollowupAndStandaloneAnswerCache(t *testing.T) {
	var calls atomic.Int32
	eng := &Engine{
		AnswerCache: NewAnswerCache(16),
		LLM: completionFunc(func(_ context.Context, _ []llm.Message, _ bool) (string, error) {
			calls.Add(1)
			return "Ответ модели.", nil
		}),
	}
	cfg := DefaultRoutingConfig()
	cfg.DefaultRoute = "yandex"
	if err := eng.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	ctx := dialogue.WithSpeaker(t.Context(), "followup-speaker")
	if _, err := eng.Fallback(ctx, "Столица Японии"); err != nil {
		t.Fatal(err)
	}
	// Follow-up must preview as "llm" via read-only dialogue.View even when defaultRoute is yandex.
	if d := eng.PreviewRoute(ctx, "А подробнее?"); d.Route != "llm" || d.Source != "dialogue" {
		t.Fatalf("expected PreviewRoute followup to route llm/dialogue, got %+v", d)
	}
	// Standalone repeated query during active dialogue window must hit AnswerCache (0 extra LLM calls).
	if res, err := eng.Fallback(ctx, "столица японии?"); err != nil || res.Answer != "Ответ модели." {
		t.Fatalf("standalone repeat during dialogue failed: res=%+v err=%v", res, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected AnswerCache hit on standalone query within dialogue window, got %d calls", calls.Load())
	}
	// Anaphoric/follow-up query must NOT falsely hit AnswerCache.
	if _, err := eng.Fallback(ctx, "А подробнее?"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected follow-up to bypass AnswerCache, got %d calls", calls.Load())
	}
}

func TestWebSearchCueLiveCaptureCachedSpliceAndWhisperSkip(t *testing.T) {
	cueCache := newWebCueCache()
	metrics := NewMetricsStore(10)

	runTurn := func(t *testing.T, reqID string, whisper bool, expectCached bool) (uint32, []string) {
		t.Helper()
		up := make(chan wire.Frame, 32)
		down := make(chan wire.Frame, 64)
		releaseLLM := make(chan struct{})
		engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
			if onWS := llm.WebSearchStartForTest(ctx); onWS != nil {
				onWS()
			}
			<-releaseLLM
			if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
				onDelta("Курс доллара сегодня девяносто рублей.")
			}
			if onDone := llm.TextDoneForTest(ctx); onDone != nil {
				onDone()
			}
			if onTel := llm.ResponseTelemetryForTest(ctx); onTel != nil {
				onTel(llm.ResponseTelemetry{InputTokens: 500, CachedTokens: 320, WebSearchCalls: 1, WebSearchMS: 850})
			}
			return "Курс доллара сегодня девяносто рублей.", nil
		})}
		cfg := DefaultRoutingConfig()
		cfg.Rules = nil
		cfg.DefaultRoute = "llm"
		if err := engine.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
			up <- wire.Decode(data, wire.ClientToServer)
			return nil
		}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
			down <- decodeServerFrame(websocket.MessageBinary, data)
			return nil
		}, engine)
		defer n.Close()
		n.StreamingTTS = true
		n.SearchCues = true
		n.Metrics = metrics
		n.webCues = cueCache
		n.ProgressAfter = 2 * time.Second

		pctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pctx = engine.Prepare(pctx)
		p := &nativeRequest{
			id:           reqID,
			requestID:    "app-" + reqID,
			text:         "Какой курс доллара?",
			final:        true,
			ctx:          pctx,
			cancel:       cancel,
			inputWhisper: whisper,
		}
		n.mu.Lock()
		n.requests[p.id] = p
		n.listenTurn = p
		n.mu.Unlock()

		n.maybeResolve(p)

		var ttsTexts []string
		var openedStream uint32

		if whisper {
			// Whisper mode must NOT emit audible cue while searching.
			select {
			case f := <-up:
				if f.Kind() == "TtsGenerate" {
					t.Fatalf("whisper turn unexpectedly sent cue TtsGenerate: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
				}
			case <-time.After(60 * time.Millisecond):
			}
			close(releaseLLM)
			var ansID string
			deadline := time.After(2 * time.Second)
			for ansID == "" {
				select {
				case f := <-up:
					if f.Kind() == "TtsGenerate" {
						ttsTexts = append(ttsTexts, f.Client.GetEvent().GetTtsGenerate().GetText())
						ansID = f.Client.GetEvent().GetHeader().GetMessageId()
					}
				case <-deadline:
					t.Fatal("timed out waiting for whisper answer TtsGenerate")
				}
			}
			feedSpeech(t, n, ansID, 120, false)
			return 120, ttsTexts
		}

		if !expectCached {
			// Cold cache: expect live cue TtsGenerate first, feed Yandex audio -> populates RAM cache.
			var cueID string
			deadline := time.After(2 * time.Second)
			for cueID == "" {
				select {
				case f := <-up:
					if f.Kind() == "TtsGenerate" {
						ttsTexts = append(ttsTexts, f.Client.GetEvent().GetTtsGenerate().GetText())
						cueID = f.Client.GetEvent().GetHeader().GetMessageId()
					}
				case <-deadline:
					t.Fatal("timed out waiting for live web_search cue TtsGenerate")
				}
			}
			feedSpeech(t, n, cueID, 110, false)
			openedStream = 110
		} else {
			// Warm RAM cache: expect TtsSpeak + Ogg audio downstream with ZERO cue TtsGenerate upstream!
			var sawSpeak, sawCueAudio bool
			deadline := time.After(2 * time.Second)
			for !(sawSpeak && sawCueAudio) {
				select {
				case f := <-down:
					if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
						sawSpeak = true
						openedStream = uint32(f.Server.GetEvent().GetHeader().GetStreamId())
					} else if f.Server == nil && len(f.Raw) > 4 {
						sawCueAudio = true
					}
				case <-deadline:
					t.Fatalf("timed out waiting for RAM-cached cue: speak=%v audio=%v", sawSpeak, sawCueAudio)
				}
			}
			for len(up) > 0 {
				f := <-up
				if f.Kind() == "TtsGenerate" {
					t.Fatalf("RAM-cached cue must not send upstream TtsGenerate, got %q", f.Client.GetEvent().GetTtsGenerate().GetText())
				}
			}
		}

		// Now release real answer from OpenAI -> must synthesize and splice onto the EXACT same openedStream!
		close(releaseLLM)
		var ansID string
		deadline := time.After(2 * time.Second)
		for ansID == "" {
			select {
			case f := <-up:
				if f.Kind() == "TtsGenerate" {
					ttsTexts = append(ttsTexts, f.Client.GetEvent().GetTtsGenerate().GetText())
					ansID = f.Client.GetEvent().GetHeader().GetMessageId()
				}
			case <-deadline:
				t.Fatal("timed out waiting for real answer TtsGenerate after cue")
			}
		}
		feedSpeech(t, n, ansID, 111, false)

		var splicedOnSameStream, sawEOS, sawClose bool
		deadline = time.After(2 * time.Second)
		for !(splicedOnSameStream && sawEOS && sawClose) {
			select {
			case f := <-down:
				if f.Server == nil && len(f.Raw) > 4 {
					sid := binary.BigEndian.Uint32(f.Raw[:4])
					if sid == openedStream {
						splicedOnSameStream = true
						// Scan all Ogg pages inside the binary frame for EOS flag (0x04).
						for off := 4; off+27 <= len(f.Raw); {
							if string(f.Raw[off:off+4]) != "OggS" {
								break
							}
							if f.Raw[off+5]&4 != 0 {
								sawEOS = true
							}
							segs := int(f.Raw[off+26])
							if off+27+segs > len(f.Raw) {
								break
							}
							sz := 27 + segs
							for _, l := range f.Raw[off+27 : off+27+segs] {
								sz += int(l)
							}
							off += sz
						}
					}
				} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
					if uint32(f.Server.GetStreamControl().GetStreamId()) == openedStream {
						sawClose = true
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for spliced final audio on stream %d: spliced=%v eos=%v close=%v canceled=%v llmFinished=%v ttsInFlight=%v ctxErr=%v",
					openedStream, splicedOnSameStream, sawEOS, sawClose, p.canceled, p.llmFinished, p.ttsInFlight, p.ctx.Err())
			}
		}
		return openedStream, ttsTexts
	}

	// Cold turns rotate across all varied cue phrases, capturing each into RAM cache on first use.
	for i, wantCue := range webSearchCueTexts {
		_, coldTexts := runTurn(t, fmt.Sprintf("ws-cold-%d", i+1), false, false)
		if len(coldTexts) != 2 || coldTexts[0] != wantCue {
			t.Fatalf("cold turn %d expected cue %q + answer, got %q", i+1, wantCue, coldTexts)
		}
	}
	// Once all cue phrases are cached, subsequent turns replay from RAM with 0ms WAN cue RTT.
	for _, id := range []string{"ws-cached-1", "ws-cached-2"} {
		cachedStream, cachedTexts := runTurn(t, id, false, true)
		if cachedStream < 0x40000000 {
			t.Fatalf("%s: expected non-colliding high synthetic stream ID, got %d", id, cachedStream)
		}
		if len(cachedTexts) != 1 || !strings.Contains(cachedTexts[0], "Курс доллара") {
			t.Fatalf("%s: cached turn expected only 1 upstream TtsGenerate (real answer), got %q", id, cachedTexts)
		}
	}
	// 4th turn with inputWhisper=true -> skips audible cue cleanly.
	_, whisperTexts := runTurn(t, "ws-whisper-4", true, false)
	if len(whisperTexts) != 1 || !strings.Contains(whisperTexts[0], `<speaker is_whisper="true">`) {
		t.Fatalf("whisper turn expected single whispered answer TtsGenerate, got %q", whisperTexts)
	}

	snap := metrics.Snapshot()
	recent, _ := snap["recent"].([]TurnMetric)
	if len(recent) == 0 || !recent[0].WebSearch || recent[0].WebSearchMS != 850 || recent[0].CachedTokens != 320 {
		t.Fatalf("expected SSE telemetry in TurnMetric, got %+v", recent)
	}
}

func TestEarlyNextTTSLookaheadBeforeAudioStarted(t *testing.T) {
	up := make(chan wire.Frame, 16)
	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, nil)
	defer n.Close()

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id:        "early-lookahead",
		requestID: "app-early-lookahead",
		ctx:       pctx,
		cancel:    cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	// Dispatch Chunk 1; do NOT send TtsSpeak yet (p.audioStarted remains false!).
	n.enqueueStreamSpeech(p, "Конечно!")
	var id1 string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" {
			t.Fatalf("expected chunk 1 TtsGenerate, got %s", f.Kind())
		}
		id1 = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("chunk 1 TtsGenerate not sent")
	}

	// Finalize with Chunk 2 tail while Chunk 1 TtsSpeak has NOT arrived yet -> must launch lookahead nextTTSID immediately!
	if err := n.finishEarlyStream(p, "Конечно! Вот подробный ответ.", "Конечно! Вот подробный ответ.", "Вот подробный ответ."); err != nil {
		t.Fatal(err)
	}
	var id2 string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" || f.Client.GetEvent().GetTtsGenerate().GetText() != "Вот подробный ответ." {
			t.Fatalf("expected immediate lookahead TtsGenerate before audioStarted, got %s %q", f.Kind(), f.Client.GetEvent().GetTtsGenerate().GetText())
		}
		id2 = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("lookahead nextTTSID did not launch before audioStarted")
	}

	// Feed Chunk 2 BEFORE Chunk 1 finishes (proving serverFrame buffers lookahead safely).
	feedSpeech(t, n, id2, 132, false)
	feedSpeech(t, n, id1, 131, false)

	var sawClose bool
	deadline := time.After(2 * time.Second)
	for !sawClose {
		select {
		case f := <-down:
			if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for spliced stream close after early lookahead")
		}
	}
}

func TestTTSWatchdogRetriesStalledTtsGenerateOnce(t *testing.T) {
	up := make(chan wire.Frame, 16)
	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, nil)
	defer n.Close()
	n.ttsWatchdogTimeout = 40 * time.Millisecond

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id:        "tts-watchdog",
		requestID: "app-watchdog",
		ctx:       pctx,
		cancel:    cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	n.enqueueStreamSpeech(p, "Проверка сторожевого таймера.")
	var firstID, retryID string
	var sawCancel bool
	deadline := time.After(2 * time.Second)
	for retryID == "" {
		select {
		case f := <-up:
			switch f.Kind() {
			case "TtsGenerate":
				id := f.Client.GetEvent().GetHeader().GetMessageId()
				if firstID == "" {
					firstID = id
				} else {
					retryID = id
				}
			case "CancelRequest":
				if f.Client.GetEvent().GetCancelRequest().GetRequestMessageId() == firstID {
					sawCancel = true
				}
			}
		case <-deadline:
			t.Fatalf("watchdog did not retry stalled TtsGenerate: first=%q retry=%q cancel=%v", firstID, retryID, sawCancel)
		}
	}
	if !sawCancel || retryID == firstID {
		t.Fatalf("expected cancel of %q and fresh retryID, got retry=%q cancel=%v", firstID, retryID, sawCancel)
	}
	// Deliver TtsSpeak on retryID -> must disarm any further retry!
	speak := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "speak-retry", RefMessageId: retryID, StreamId: new(int64(140))},
		Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(speak)); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-up:
		if f.Kind() == "TtsGenerate" {
			t.Fatalf("unexpected second retry after TtsSpeak arrived: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSpeculativePreTTSPipelinesChunk2BeforeEndOfUtt(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
		if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
			onDelta("Первое предложение готово. ")
			onDelta("Второе предложение тоже синтезируется заранее.")
		}
		if onDone := llm.TextDoneForTest(ctx); onDone != nil {
			onDone()
		}
		return "Первое предложение готово. Второе предложение тоже синтезируется заранее.", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := engine.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, engine)
	defer n.Close()
	n.StreamingTTS = true
	n.SpeculativeASR = true
	n.SpeculativeIdleDelay = 15 * time.Millisecond

	voiceIn := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "spec-chunk2-req"},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-spec-chunk2")},
			Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}},
		}},
	}}}
	voiceBytes, err := (wire.Frame{Client: voiceIn, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Client(t.Context(), websocket.MessageBinary, voiceBytes); err != nil {
		t.Fatal(err)
	}
	<-up // gated VoiceInput

	partial := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-c2-1", RefMessageId: "spec-chunk2-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("объясни коротко что такое кэш")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial)); err != nil {
		t.Fatal(err)
	}
	<-down

	// Chunk 1 pre-TTS arrives before EndOfUtt.
	var chunk1ID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" {
			t.Fatalf("expected chunk 1 pre-TTS, got %s", f.Kind())
		}
		chunk1ID = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("chunk 1 pre-TTS did not launch")
	}

	// Complete chunk 1 TTS before EndOfUtt -> must immediately launch chunk 2 pre-TTS!
	feedSpeech(t, n, chunk1ID, 195, false)

	var chunk2ID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" {
			t.Fatalf("expected pipelined chunk 2 pre-TTS before EndOfUtt, got %s", f.Kind())
		}
		chunk2ID = f.Client.GetEvent().GetHeader().GetMessageId()
		if !strings.Contains(f.Client.GetEvent().GetTtsGenerate().GetText(), "Второе предложение") {
			t.Fatalf("unexpected chunk 2 text: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chunk 2 pre-TTS did not launch before EndOfUtt")
	}

	// Complete chunk 2 TTS before EndOfUtt too.
	feedSpeech(t, n, chunk2ID, 197, false)

	// Confirm EndOfUtt -> both chunks must splice onto stream 195 with 0 extra TtsGenerate calls.
	finalASR := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-c2-2", RefMessageId: "spec-chunk2-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(true),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("объясни коротко что такое кэш")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(finalASR)); err != nil {
		t.Fatal(err)
	}

	var sawSpeak, sawAudio, sawClose bool
	deadline := time.After(2 * time.Second)
	for !(sawSpeak && sawAudio && sawClose) {
		select {
		case f := <-down:
			if f.Server == nil && len(f.Raw) > 4 && binary.BigEndian.Uint32(f.Raw[:4]) == 195 {
				sawAudio = true
			} else if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				sawSpeak = true
			} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for spliced chunk1+chunk2 delivery: speak=%v audio=%v close=%v", sawSpeak, sawAudio, sawClose)
		}
	}
	// Ensure no redundant 3rd TtsGenerate was issued after EndOfUtt.
	for len(up) > 0 {
		f := <-up
		if f.Kind() == "TtsGenerate" {
			t.Fatalf("unexpected extra TtsGenerate after chunk1+chunk2 pre-TTS: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	}
}
