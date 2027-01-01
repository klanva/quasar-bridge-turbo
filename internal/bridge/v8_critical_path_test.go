package bridge

import (
	"context"
	"encoding/binary"
	"errors"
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
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	"github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/push"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
)

func TestTurnCancelNeverPassesTurnCtxToWebsocketSenders(t *testing.T) {
	connCtx, connCancel := context.WithCancel(t.Context())
	defer connCancel()

	var upCtx, downCtx context.Context
	n := NewNative(connCtx, func(ctx context.Context, _ websocket.MessageType, _ []byte) error {
		upCtx = ctx
		return nil
	}, func(ctx context.Context, _ websocket.MessageType, _ []byte) error {
		downCtx = ctx
		return nil
	}, nil)
	defer n.Close()

	turnCtx, turnCancel := context.WithCancel(connCtx)
	if err := n.sendTtsGenerate(turnCtx, "tts-1", "привет", false); err != nil {
		t.Fatal(err)
	}
	if upCtx != n.ctx {
		t.Fatal("sendTtsGenerate passed per-turn context instead of connection context to n.up")
	}

	p := &nativeRequest{id: "req-1", requestID: "app-1", ctx: turnCtx, cancel: turnCancel}
	if err := n.ack(p); err != nil {
		t.Fatal(err)
	}
	if downCtx != n.ctx {
		t.Fatal("ack passed per-turn context instead of connection context to n.down")
	}

	// Once turnCtx is canceled, upForTurn/downForTurn must fail before touching n.up/n.down.
	turnCancel()
	upCtx, downCtx = nil, nil
	if err := n.sendTtsGenerate(turnCtx, "tts-2", "привет", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if upCtx != nil {
		t.Fatal("sendTtsGenerate invoked n.up on canceled turnCtx")
	}
	if err := n.ack(p); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if downCtx != nil {
		t.Fatal("ack invoked n.down on canceled turnCtx")
	}
}

func TestSingleWordFastPathSpeculativePreTTSAndSingleShotEOS(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	engine := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		t.Fatal("fastpath must not call LLM")
		return "", nil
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
		Header: &header.TEventHeader{MessageId: "fp-1w-req"},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-fp-1w")},
			Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}},
		}},
	}}}
	if err := n.Client(t.Context(), websocket.MessageBinary, aa(voiceIn)); err != nil {
		t.Fatal(err)
	}
	<-up // gated VoiceInput

	// Single-word fastpath partial ("спасибо", 7 runes >= 4) must launch speculatively + Pre-TTS!
	partial := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-fp-1", RefMessageId: "fp-1w-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("спасибо")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial)); err != nil {
		t.Fatal(err)
	}
	<-down

	var preTTSID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" {
			t.Fatalf("expected 1-word fastpath Pre-TTS, got %s", f.Kind())
		}
		preTTSID = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("1-word fastpath Pre-TTS did not fire (defer specCancel bug or 1-word guard)")
	}

	// Feed a distinctive Opus packet (NOT silence {0xf8, 0xff, 0xfe}) before EndOfUtt.
	realPacket := []byte{0xf8, 0xaa, 0xbb, 0xcc}
	feedSpeech(t, n, preTTSID, 151, false, realPacket)

	finalASR := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-fp-2", RefMessageId: "fp-1w-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(true),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Спасибо!")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(finalASR)); err != nil {
		t.Fatal(err)
	}

	var sawSpeak, sawClose, sawRealEOS, sawExtraSilence bool
	deadline := time.After(2 * time.Second)
	for !(sawSpeak && sawClose) {
		select {
		case f := <-down:
			if f.Server == nil && len(f.Raw) > 4 && binary.BigEndian.Uint32(f.Raw[:4]) == 151 {
				for off := 4; off+27 <= len(f.Raw); {
					if string(f.Raw[off:off+4]) != "OggS" {
						break
					}
					flags := f.Raw[off+5]
					segs := int(f.Raw[off+26])
					if off+27+segs > len(f.Raw) {
						break
					}
					sz := 27 + segs
					for _, l := range f.Raw[off+27 : off+27+segs] {
						sz += int(l)
					}
					payload := f.Raw[off+27+segs : off+sz]
					if flags&4 != 0 {
						if len(payload) == len(realPacket) && payload[1] == 0xaa {
							sawRealEOS = true
						}
						if len(payload) == 3 && payload[0] == 0xf8 && payload[1] == 0xff && payload[2] == 0xfe {
							sawExtraSilence = true
						}
					}
					off += sz
				}
			} else if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				sawSpeak = true
			} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for single-shot fastpath delivery: speak=%v close=%v realEOS=%v", sawSpeak, sawClose, sawRealEOS)
		}
	}
	if !sawRealEOS {
		t.Fatal("single-shot fastpath did not emit EOS (flags=4) on the real audio packet")
	}
	if sawExtraSilence {
		t.Fatal("single-shot fastpath emitted unnecessary 20ms silence page")
	}
}

func TestStartSpecPreTTSFailureAfterPromotionAbortsOpenStream(t *testing.T) {
	down := make(chan wire.Frame, 32)
	blockTts := make(chan struct{})
	ttsEntered := make(chan struct{})
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		f := wire.Decode(data, wire.ClientToServer)
		if f.Kind() == "TtsGenerate" {
			close(ttsEntered)
			<-blockTts
			return errors.New("upstream tts failed")
		}
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, nil)
	defer n.Close()

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()
	spec := &speculativeRun{ctx: specCtx, cancel: specCancel, done: make(chan struct{})}
	p := &nativeRequest{id: "fail-after-promote", requestID: "app-fap", ctx: pctx, cancel: pcancel, spec: spec}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	n.startSpecPreTTS(p, spec, "Привет мир.")
	<-ttsEntered

	// Promote while sendTtsGenerate is in flight -> sets spec.preTTSUsed = true and opens stream.
	if !n.promoteSpecPreTTS(p, spec, false) {
		t.Fatal("promoteSpecPreTTS failed")
	}
	// Now fail sendTtsGenerate -> must abort open stream (DeferredAliceResponse IsLast=true) and cancel p!
	close(blockTts)

	var sawLast bool
	deadline := time.After(2 * time.Second)
	for !sawLast {
		select {
		case f := <-down:
			if d := f.Server.GetEvent().GetDeferredAliceResponse(); d != nil && d.GetIsLast() {
				sawLast = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for abortOpenStream IsLast=true after promoted Pre-TTS failure")
		}
	}
	select {
	case <-p.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected p.ctx to be canceled after promoted Pre-TTS failure")
	}
}

func TestPromoteSpecPreTTSAndLookaheadArmWatchdog(t *testing.T) {
	t.Run("promote_unspeaking_preTTS", func(t *testing.T) {
		up := make(chan wire.Frame, 16)
		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
			up <- wire.Decode(data, wire.ClientToServer)
			return nil
		}, func(_ context.Context, _ websocket.MessageType, _ []byte) error { return nil }, nil)
		defer n.Close()
		n.ttsWatchdogTimeout = 40 * time.Millisecond

		pctx, pcancel := context.WithCancel(t.Context())
		defer pcancel()
		specCtx, specCancel := context.WithCancel(pctx)
		defer specCancel()
		spec := &speculativeRun{ctx: specCtx, cancel: specCancel, preTTSID: "pre-1", preTTSText: "Тестовый текст.", done: make(chan struct{})}
		p := &nativeRequest{id: "wd-pre", requestID: "app-wd-pre", ctx: pctx, cancel: pcancel, spec: spec}
		n.mu.Lock()
		n.requests[p.id] = p
		n.tts["pre-1"] = p
		n.listenTurn = p
		n.mu.Unlock()

		if !n.promoteSpecPreTTS(p, spec, false) {
			t.Fatal("promoteSpecPreTTS returned false")
		}
		deadline := time.After(2 * time.Second)
		for {
			select {
			case f := <-up:
				if f.Kind() == "TtsGenerate" && f.Client.GetEvent().GetTtsGenerate().GetText() == "Тестовый текст." {
					return
				}
			case <-deadline:
				t.Fatal("watchdog did not retry unspeaking promoted preTTSID")
			}
		}
	})

	t.Run("lookahead_not_ready_promotion", func(t *testing.T) {
		up := make(chan wire.Frame, 16)
		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
			up <- wire.Decode(data, wire.ClientToServer)
			return nil
		}, func(_ context.Context, _ websocket.MessageType, _ []byte) error { return nil }, nil)
		defer n.Close()
		n.ttsWatchdogTimeout = 40 * time.Millisecond

		pctx, pcancel := context.WithCancel(t.Context())
		defer pcancel()
		p := &nativeRequest{id: "wd-la", requestID: "app-wd-la", ctx: pctx, cancel: pcancel}
		n.mu.Lock()
		n.requests[p.id] = p
		n.listenTurn = p
		n.mu.Unlock()

		n.enqueueStreamSpeech(p, "Первое предложение.")
		var id1 string
		for id1 == "" {
			f := <-up
			if f.Kind() == "TtsGenerate" {
				id1 = f.Client.GetEvent().GetHeader().GetMessageId()
			}
		}
		speak1 := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{MessageId: "s1", RefMessageId: id1, StreamId: new(int64(160))},
			Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
		}}}
		if err := n.Server(t.Context(), websocket.MessageBinary, aa(speak1)); err != nil {
			t.Fatal(err)
		}
		audio1 := append(binary.BigEndian.AppendUint32(nil, 160), speechFixture(160)...)
		if err := n.Server(t.Context(), websocket.MessageBinary, audio1); err != nil {
			t.Fatal(err)
		}
		// Queue sentence 2 (lookahead) WITHOUT delivering its TtsSpeak (wasReady == false).
		n.enqueueStreamSpeech(p, "Второе предложение.")
		var id2 string
		for id2 == "" {
			f := <-up
			if f.Kind() == "TtsGenerate" {
				id2 = f.Client.GetEvent().GetHeader().GetMessageId()
			}
		}
		// Close sentence 1 -> promotes !wasReady lookahead id2 -> MUST arm watchdog!
		close1 := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
			MessageId: id1, StreamId: 160, Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}},
		}}}
		if err := n.Server(t.Context(), websocket.MessageBinary, aa(close1)); err != nil {
			t.Fatal(err)
		}
		deadline := time.After(2 * time.Second)
		for {
			select {
			case f := <-up:
				if f.Kind() == "TtsGenerate" && f.Client.GetEvent().GetHeader().GetMessageId() != id2 && f.Client.GetEvent().GetTtsGenerate().GetText() == "Второе предложение." {
					return
				}
			case <-deadline:
				t.Fatal("watchdog did not retry promoted !wasReady lookahead nextTTSID")
			}
		}
	})
}

func TestSpecHitBuffersPreTTSFramesDuringDeferredStart(t *testing.T) {
	var mu sync.Mutex
	var downOrder []string
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	var blockedOnce sync.Once

	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, _ []byte) error { return nil }, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		f := decodeServerFrame(websocket.MessageBinary, data)
		kind := f.Kind()
		if f.Server == nil {
			kind = "Audio"
		}
		if kind == "AliceResponse" {
			blockedOnce.Do(func() {
				close(startEntered)
				<-releaseStart
			})
		}
		mu.Lock()
		downOrder = append(downOrder, kind)
		mu.Unlock()
		return nil
	}, nil)
	defer n.Close()

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()
	spec := &speculativeRun{ctx: specCtx, cancel: specCancel, preTTSID: "pre-race", preTTSText: "Ок.", done: make(chan struct{})}
	p := &nativeRequest{id: "race-req", requestID: "app-race", ctx: pctx, cancel: pcancel, gated: true, spec: spec}
	n.mu.Lock()
	n.requests[p.id] = p
	n.tts["pre-race"] = p
	n.listenTurn = p
	n.mu.Unlock()

	donePromote := make(chan bool, 1)
	go func() {
		donePromote <- n.promoteSpecPreTTS(p, spec, false)
	}()

	<-startEntered
	// While sendDeferredStart is STILL blocked, Yandex delivers complete Pre-TTS!
	// Because p.spec is still non-nil, these frames MUST buffer and NEVER overtake AliceResponse!
	feedSpeech(t, n, "pre-race", 171, false)
	close(releaseStart)

	if !<-donePromote {
		t.Fatal("promoteSpecPreTTS returned false")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(downOrder) < 3 || downOrder[0] != "AliceResponse" || downOrder[1] != "DeferredAliceResponse" || downOrder[2] != "TtsSpeak" {
		t.Fatalf("frames leaked out of order during sendDeferredStart window: %v", downOrder)
	}
}

func TestProgressLocalPrimerZeroWANRTTAndColdPipelining(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	releaseLLM := make(chan struct{})
	emitDelta := make(chan struct{})

	var turnNum atomic.Int32
	engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
		tnum := turnNum.Add(1)
		if tnum == 1 {
			<-emitDelta
			if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
				onDelta("Холодный ответ готов.")
			}
			if onDone := llm.TextDoneForTest(ctx); onDone != nil {
				onDone()
			}
			<-releaseLLM
			return "Холодный ответ готов.", nil
		}
		<-releaseLLM
		if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
			onDelta("Тёплый ответ готов.")
		}
		if onDone := llm.TextDoneForTest(ctx); onDone != nil {
			onDone()
		}
		return "Тёплый ответ готов.", nil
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
	n.ProgressAfter = 5 * time.Millisecond

	// Turn 1 (cold): progress sends "а", LLM emits sentence 1 BEFORE "а" finishes ->
	// real answer TTS must pipeline immediately into nextTTSID without waiting for "а"!
	p1ctx, p1cancel := context.WithCancel(t.Context())
	defer p1cancel()
	p1ctx = engine.Prepare(p1ctx)
	p1 := &nativeRequest{id: "prog-1", requestID: "app-prog-1", text: "объясни тему один", final: true, ctx: p1ctx, cancel: p1cancel}
	n.mu.Lock()
	n.requests[p1.id] = p1
	n.listenTurn = p1
	n.mu.Unlock()
	n.maybeResolve(p1)

	var progID string
	for progID == "" {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" && f.Client.GetEvent().GetTtsGenerate().GetText() == "а" {
				progID = f.Client.GetEvent().GetHeader().GetMessageId()
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cold progress did not send dummy 'а'")
		}
	}

	// Emit real LLM delta BEFORE feeding "а" audio!
	close(emitDelta)
	var pipelinedID string
	for pipelinedID == "" {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" && f.Client.GetEvent().GetTtsGenerate().GetText() == "Холодный ответ готов." {
				pipelinedID = f.Client.GetEvent().GetHeader().GetMessageId()
			}
		case <-time.After(2 * time.Second):
			t.Fatal("real answer TTS blocked on progressAudioDone instead of pipelining into nextTTSID")
		}
	}

	// Feed "а" (with distinctive discarded packet) + pipelined real answer.
	discarded := []byte{0xf8, 0x11, 0x22, 0x33}
	feedSpeech(t, n, progID, 180, false, discarded)
	close(releaseLLM)
	feedSpeech(t, n, pipelinedID, 181, false, []byte{0xf8, 0x44, 0x55, 0x66})

	var sawClose1 bool
	deadline := time.After(2 * time.Second)
	for !sawClose1 {
		select {
		case f := <-down:
			if f.Server == nil && strings.Contains(string(f.Raw), string(discarded)) {
				t.Fatal("progress dummy 'а' speech leaked downstream")
			}
			if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose1 = true
			}
		case <-deadline:
			t.Fatal("turn 1 did not close")
		}
	}

	if n.getOpusPrimer() == nil {
		t.Fatal("Opus primer was not captured after Turn 1")
	}

	// Turn 2 (warm on same Native): progress MUST open stream locally with ZERO "а" TtsGenerate!
	releaseLLM = make(chan struct{})
	p2ctx, p2cancel := context.WithCancel(t.Context())
	defer p2cancel()
	p2ctx = engine.Prepare(p2ctx)
	p2 := &nativeRequest{id: "prog-2", requestID: "app-prog-2", text: "объясни тему два", final: true, ctx: p2ctx, cancel: p2cancel}
	n.mu.Lock()
	n.requests[p2.id] = p2
	n.listenTurn = p2
	n.mu.Unlock()
	n.maybeResolve(p2)

	var sawLocalSpeak bool
	deadline = time.After(2 * time.Second)
	for !sawLocalSpeak {
		select {
		case f := <-down:
			if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				sawLocalSpeak = true
			}
		case <-deadline:
			t.Fatal("warm local Opus primer did not emit TtsSpeak")
		}
	}
	for len(up) > 0 {
		f := <-up
		if f.Kind() == "TtsGenerate" && f.Client.GetEvent().GetTtsGenerate().GetText() == "а" {
			t.Fatal("warm turn sent dummy 'а' TtsGenerate instead of using local Opus primer")
		}
	}
	close(releaseLLM)
	var ans2ID string
	deadline = time.After(2 * time.Second)
	for ans2ID == "" {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" {
				ans2ID = f.Client.GetEvent().GetHeader().GetMessageId()
			}
		case <-deadline:
			t.Fatal("turn 2 answer TtsGenerate not sent")
		}
	}
	feedSpeech(t, n, ans2ID, 182, false)
}

func TestCanonicalSpecKeyITNSymbolsBrandsOrdinalsAndCompounds(t *testing.T) {
	pairs := [][2]string{
		{"2 + 2", "два плюс два"},
		{"скидка 50%", "скидка пятьдесят процентов"},
		{"рост 1%", "рост один процент"},
		{"цена 500 ₽", "цена пятьсот рублей"},
		{"стоит 100$", "стоит сто долларов"},
		{"билет 20 €", "билет двадцать евро"},
		{"на улице -5°", "на улице минус пять градусов"},
		{"сколько стоит iphone 16", "сколько стоит айфон шестнадцать"},
		{"настрой wifi", "настрой вай фай"},
		{"открой youtube", "открой ютуб"},
		{"спроси у chatgpt", "спроси у чат жпт"},
		{"напиши в telegram", "напиши в телеграм"},
		{"поищи в google", "поищи в гугл"},
		{"праздник первого мая", "праздник 1 мая"},
		{"выходной двадцать третьего февраля", "выходной 23 февраля"},
		{"вечером тридцать первого декабря", "вечером 31 декабря"},
		{"слушай яндекс как дела", "как дела"},
		{"эй алиса как дела", "как дела"},
	}
	for _, pair := range pairs {
		a, b := canonicalSpecKey(pair[0]), canonicalSpecKey(pair[1])
		if a != b {
			t.Errorf("canonicalSpecKey mismatch for %q vs %q: %q != %q", pair[0], pair[1], a, b)
		}
	}
	// Non-unary hyphen inside identifier must NOT become "минус".
	if strings.Contains(canonicalSpecKey("covid-19"), "минус") {
		t.Fatalf("non-unary hyphen wrongly expanded to минус: %q", canonicalSpecKey("covid-19"))
	}
	// Split compounds match via secondary space-collapsed match.
	if !specCanonMatch(canonicalSpecKey("купить он лайн"), canonicalSpecKey("купить онлайн")) {
		t.Fatal("split compound 'он лайн' did not match 'онлайн'")
	}
	// Repeated Cyrillic letter ASR jitter (e.g. маздам vs мааздам) matches, while digits never collapse.
	if !specCanonMatch(canonicalSpecKey("Вкусный ли маздам"), canonicalSpecKey("Вкусный ли мааздам")) {
		t.Fatal("double-letter ASR jitter 'маздам' vs 'мааздам' did not match")
	}
	if specCanonMatch(canonicalSpecKey("число 100"), canonicalSpecKey("число 10")) {
		t.Fatal("digit collapse must NEVER equate 100 and 10")
	}
	// Bare 'Лайк' / 'Лайкни' / 'Дизлайкни' must match TurboSpeakerPlaybackPattern -> yandex.
	likeCfg := DefaultRoutingConfig()
	likeCfg.DefaultRoute = "llm"
	likeCfg.Rules = []RoutingRule{{Name: "speaker_playback", Route: "yandex", Match: RoutingMatch{Regex: TurboSpeakerPlaybackPattern}}}
	pol, err := CompileRouting(likeCfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, phrase := range []string{"Лайк", "Алиса, лайк", "лайкни", "дизлайкни", "Громче", "Тише", "Алиса, громче", "Звук 5", "на максимум", "Следующую", "Предыдущую", "Алиса замолчи", "Умолкни", "Выруби звук"} {
		if m, ok := pol.match(phrase, ""); !ok || m.Route != "yandex" {
			t.Fatalf("%q did not route to yandex via TurboSpeakerPlaybackPattern: ok=%v m=%+v", phrase, ok, m)
		}
	}
}

func TestEngineDecideReturnsFastPathDirectly(t *testing.T) {
	e := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		t.Fatal("fastpath must not call LLM")
		return "", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	d := e.Decide(t.Context(), "сколько будет 15 плюс 27")
	if d.Route != "fastpath" || !d.hasFastPath || d.fastPathAnswer == "" {
		t.Fatalf("expected Engine.Decide fastpath decision, got %+v", d)
	}
	res, err := e.ResolveDecision(t.Context(), "сколько будет 15 плюс 27", d)
	if err != nil || res.Route != "llm" || !res.fastPath || res.Answer != d.fastPathAnswer {
		t.Fatalf("ResolveDecision fastpath failed: res=%+v err=%v", res, err)
	}
}

func TestFindSentenceCutBalancedNewlineAndChunk2Fallbacks(t *testing.T) {
	// Unclosed parenthesis or bold must prevent \n cut.
	if idx := findSentenceCut("текст (первая строка\nвторая строка)", 4, true); idx != -1 {
		t.Fatalf("newline inside unclosed paren should not cut, got %d", idx)
	}
	if idx := findSentenceCut("текст **первая строка\nвторая строка**", 4, true); idx != -1 {
		t.Fatalf("newline inside unclosed bold should not cut, got %d", idx)
	}

	// isFirst == false clause fallback once runes >= 90.
	longClause := "Это очень длинное второе предложение без точки в середине которое подробно описывает механику, и затем продолжает объяснение дальше без пауз"
	idx := findSentenceCut(longClause, nextSentenceMinRunes, false)
	if idx <= 0 || !strings.HasSuffix(longClause[:idx], ",") {
		t.Fatalf("expected chunk-2 clause cut at comma >=90 runes, got idx=%d (%q)", idx, longClause[:max(0, idx)])
	}

	// isFirst == false word fallback once runes >= 140 without punctuation.
	longWords := "Это очень длинное второе предложение совершенно без знаков препинания которое продолжает объяснять важную тему подробно шаг за шагом чтобы убедиться что разбиение срабатывает вовремя для голосового синтеза"
	idx2 := findSentenceCut(longWords, nextSentenceMinRunes, false)
	if idx2 <= 0 {
		t.Fatal("expected chunk-2 word fallback cut >=140 runes")
	}
}

func TestStaticFastPathAudioCacheZeroWANRTT(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	engine := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		t.Fatal("fastpath must not call LLM")
		return "", nil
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

	// Pre-populate fastAudio cache for all static thanks replies after verifying capture on turn 1.
	p1ctx, p1cancel := context.WithCancel(t.Context())
	defer p1cancel()
	p1 := &nativeRequest{id: "fp-cache-1", requestID: "app-fpc-1", ctx: p1ctx, cancel: p1cancel, ttsID: "tts-fpc-1"}
	n.mu.Lock()
	n.requests[p1.id] = p1
	n.tts[p1.ttsID] = p1
	n.listenTurn = p1
	n.mu.Unlock()

	if err := n.reply(p1, Resolution{Route: "llm", Answer: "Всегда рад помочь.", fastPath: true}); err != nil {
		t.Fatal(err)
	}
	var tts1ID string
	for tts1ID == "" {
		f := <-up
		if f.Kind() == "TtsGenerate" {
			tts1ID = f.Client.GetEvent().GetHeader().GetMessageId()
		}
	}
	feedSpeech(t, n, tts1ID, 190, false)
	for len(down) > 0 {
		<-down
	}

	// Turn 2 with the exact same static fastpath phrase -> MUST replay locally with ZERO TtsGenerate!
	p2ctx, p2cancel := context.WithCancel(t.Context())
	defer p2cancel()
	p2 := &nativeRequest{id: "fp-cache-2", requestID: "app-fpc-2", ctx: p2ctx, cancel: p2cancel, ttsID: "tts-fpc-2"}
	n.mu.Lock()
	n.requests[p2.id] = p2
	n.tts[p2.ttsID] = p2
	n.listenTurn = p2
	n.mu.Unlock()

	if err := n.reply(p2, Resolution{Route: "llm", Answer: "Всегда рад помочь.", fastPath: true}); err != nil {
		t.Fatal(err)
	}
	for len(up) > 0 {
		if f := <-up; f.Kind() == "TtsGenerate" {
			t.Fatalf("cached static fastpath phrase unexpectedly sent TtsGenerate: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	}
	var sawResp, sawSpeak, sawAudio, sawClose bool
	for len(down) > 0 {
		f := <-down
		if f.Server == nil {
			sawAudio = true
		} else if f.Server.GetEvent().GetAliceResponse() != nil {
			sawResp = true
		} else if f.Server.GetEvent().GetTtsSpeak() != nil {
			sawSpeak = true
		} else if f.Server.GetStreamControl().GetClose() != nil {
			sawClose = true
		}
	}
	if !(sawResp && sawSpeak && sawAudio && sawClose) {
		t.Fatalf("cached fastpath playback incomplete: resp=%v speak=%v audio=%v close=%v", sawResp, sawSpeak, sawAudio, sawClose)
	}
}

func TestProxyDeliveredJournalCandidateTagPeek(t *testing.T) {
	aliceResp := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "m1"},
		Event:  &server.TServerMessage_TEvent_AliceResponse{AliceResponse: &response.TAliceResponseProto{}},
	}}})
	defResp := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "m2"},
		Event:  &server.TServerMessage_TEvent_DeferredAliceResponse{DeferredAliceResponse: &deferred.TDeferedAliceResponseProto{}},
	}}})
	asrRes := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "m3"},
		Event:  &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{}},
	}}})
	ttsSpk := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "m4"},
		Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
	}}})
	pushMsg := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "m5"},
		Event:  &server.TServerMessage_TEvent_Push{Push: &push.TPush{}},
	}}})
	scMsg := aa(&server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
		MessageId: "m6", StreamId: 4,
	}}})

	if !isDeliveredJournalCandidate(aliceResp) || !isDeliveredJournalCandidate(aliceResp[4:]) {
		t.Fatal("AliceResponse should be a delivered journal candidate")
	}
	if !isDeliveredJournalCandidate(defResp) || !isDeliveredJournalCandidate(defResp[4:]) {
		t.Fatal("DeferredAliceResponse should be a delivered journal candidate")
	}
	for name, msg := range map[string][]byte{"AsrResult": asrRes, "TtsSpeak": ttsSpk, "Push": pushMsg, "StreamControl": scMsg} {
		if isDeliveredJournalCandidate(msg) {
			t.Fatalf("%s should NOT be a delivered journal candidate", name)
		}
	}
}
