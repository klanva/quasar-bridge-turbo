package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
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
	cancellation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/cancel_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	exception "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/event_exception"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

// Fix #1A: If startSpecPreTTS returns false (e.g. p.started raced ahead of sentence 1),
// sentence 1 must be requeued/dispatched in order instead of being silently dropped.
func TestSpecHitSentence1NotDroppedOnStartRace(t *testing.T) {
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		nil,
	)
	defer n.Close()

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()

	spec := &speculativeRun{
		ctx:         specCtx,
		cancel:      specCancel,
		preSplitter: &sentenceSplitter{},
		done:        make(chan struct{}),
	}
	// p.started=true simulates maybeResolve winning the race before sentence 1 completes.
	p := &nativeRequest{id: "race-s1", ctx: pctx, cancel: pcancel, started: true, spec: nil}

	launch := func(chunk string) bool {
		return n.startSpecPreTTS(p, spec, chunk)
	}
	spec.handleDeltaWithPreTTS("Первое предложение для проверки. Второе предложение следом.", launch, nil)
	spec.handleTextDone(launch, nil)

	var got []string
	queued := spec.attachPreChunks(func(c string) { got = append(got, c) })
	got = append(queued, got...)
	if len(got) < 2 {
		t.Fatalf("expected both sentences preserved, got %q", got)
	}
	if !strings.Contains(got[0], "Первое предложение") || !strings.Contains(got[1], "Второе предложение") {
		t.Fatalf("sentences dropped or reordered: %q", got)
	}

	// Also verify handleTextDone path when sentence 1 finishes only at Flush().
	spec2 := &speculativeRun{
		ctx:         specCtx,
		cancel:      specCancel,
		preSplitter: &sentenceSplitter{},
		done:        make(chan struct{}),
	}
	spec2.handleDeltaWithPreTTS("Короткий ответ без точки", launch, nil)
	spec2.handleTextDone(launch, nil)
	queued2 := spec2.attachPreChunks(func(string) {})
	if len(queued2) != 1 || queued2[0] != "Короткий ответ без точки" {
		t.Fatalf("handleTextDone dropped sentence 1: got %q", queued2)
	}
}

// Fix #1B: When Pre-TTS fails via EventException right before promoteSpecPreTTS,
// maybeResolve must fall through into normal streaming and preserve sentence 1.
func TestSpecHitPreTTSFallbackWhenPromoteFails(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	releaseLLM := make(chan struct{})

	engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
		<-releaseLLM
		if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
			onDelta("Второе предложение ответа.")
		}
		if onDone := llm.TextDoneForTest(ctx); onDone != nil {
			onDone()
		}
		return "Первое предложение ответа. Второе предложение ответа.", nil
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

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()

	spec := &speculativeRun{
		text:        "столица франции",
		norm:        "столица франции",
		canonical:   canonicalSpecKey("столица франции"),
		decision:    RouteDecision{Route: "llm"},
		ctx:         specCtx,
		cancel:      specCancel,
		started:     time.Now(),
		preSplitter: &sentenceSplitter{},
		preStarted:  true,
		preTTSID:    "pre-fail-1",
		preTTSText:  "Первое предложение ответа.",
		done:        make(chan struct{}),
	}
	p := &nativeRequest{
		id:        "req-pre-fail",
		requestID: "app-pre-fail",
		text:      "столица франции",
		final:     true,
		ctx:       pctx,
		cancel:    pcancel,
		spec:      spec,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.tts["pre-fail-1"] = p
	n.listenTurn = p
	n.mu.Unlock()

	// Run speculative LLM in background so spec.done stays open during maybeResolve.
	go func() {
		defer close(spec.done)
		rctx := llm.WithTextDelta(specCtx, func(d string) {
			spec.handleDeltaWithPreTTS(d, func(c string) bool { return n.startSpecPreTTS(p, spec, c) }, nil)
		})
		rctx = llm.WithTextDone(rctx, func() {
			spec.handleTextDone(func(c string) bool { return n.startSpecPreTTS(p, spec, c) }, nil)
		})
		spec.result, spec.err = engine.ResolveDecision(rctx, p.text, spec.decision)
	}()

	// Fail Pre-TTS with EventException -> clears preTTSID and requeues sentence 1!
	exc := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "exc-1", RefMessageId: "pre-fail-1"},
		Event:  &server.TServerMessage_TEvent_EventException{EventException: &exception.TEventException{}},
	}}})
	if err := n.Server(t.Context(), websocket.MessageBinary, exc); err != nil {
		t.Fatal(err)
	}

	n.maybeResolve(p)

	// Sentence 1 MUST be dispatched via normal streaming TtsGenerate even before releaseLLM!
	var firstTTSID, firstTTSText string
	deadline := time.After(2 * time.Second)
	for firstTTSID == "" {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" {
				firstTTSID = f.Client.GetEvent().GetHeader().GetMessageId()
				firstTTSText = f.Client.GetEvent().GetTtsGenerate().GetText()
			}
		case <-deadline:
			t.Fatal("timed out waiting for fallback TtsGenerate of sentence 1 after Pre-TTS failure")
		}
	}
	if !strings.Contains(firstTTSText, "Первое предложение") {
		t.Fatalf("expected requeued sentence 1, got %q", firstTTSText)
	}
	close(releaseLLM)
	feedSpeech(t, n, firstTTSID, 210, false)
	// Drain any follow-up sentence TtsGenerate so n.Close() finishes cleanly.
	deadline = time.After(2 * time.Second)
	for {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" {
				id := f.Client.GetEvent().GetHeader().GetMessageId()
				feedSpeech(t, n, id, 211, false)
				return
			}
		case <-deadline:
			return
		}
	}
}

// Fix #2: No unused Tail pass, non-blocking TryLock in ws.Drain(), zero 192 KiB
// audioInput duplication when whisperStream != nil, and Pre-TTS promotion skips
// synchronous FinishWithDiag when <400ms new PCM arrived since snapshot.
func TestWhisperStreamNonBlockingDrainNoTailAndPreTTSSkip(t *testing.T) {
	t.Setenv("QUASAR_AUTO_WHISPER", "1")
	voiced, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}

	// 1. No unused Tail pass + TryLock in Drain does not block while decMu is held.
	ws := newWhisperStream()
	ws.Enqueue(voiced)
	ws.decMu.Lock()
	drainDone := make(chan struct{})
	go func() {
		ws.Drain()
		close(drainDone)
	}()
	select {
	case <-drainDone:
	case <-time.After(200 * time.Millisecond):
		ws.decMu.Unlock()
		t.Fatal("ws.Drain() blocked on held decMu instead of TryLock()")
	}
	ws.decMu.Unlock()

	m, diag, ok := ws.SnapshotMetricsWithDiag()
	if !ok || m.Whisper {
		t.Fatalf("SnapshotMetricsWithDiag => (%+v, %+v, %v), want voiced ok=true", m, diag, ok)
	}
	if diag.Tail != (whisperMetrics{}) {
		t.Fatalf("expected unused diag.Tail to be zero-valued, got %+v", diag.Tail)
	}
	pcmMS, ok := ws.DrainPCMMS()
	if !ok || pcmMS != diag.PCMMS {
		t.Fatalf("DrainPCMMS() => (%d, %v), want (%d, true)", pcmMS, ok, diag.PCMMS)
	}

	// 2. collectWhisperAudio avoids duplicating OggS bytes into p.audioInput.
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		nil,
	)
	defer n.Close()
	p := &nativeRequest{
		id:     "whisper-nodup",
		ctx:    t.Context(),
		cancel: func() {},
		header: &header.TEventHeader{StreamId: new(int64(55))},
	}
	n.requests[p.id] = p
	n.micStreams[55] = p
	for off := 0; off < len(voiced); off += 256 {
		end := min(off+256, len(voiced))
		frame := append(binary.BigEndian.AppendUint32(nil, 55), voiced[off:end]...)
		n.collectWhisperAudio(frame)
	}
	if p.audioInputBytes != len(voiced) {
		t.Fatalf("audioInputBytes=%d, want %d", p.audioInputBytes, len(voiced))
	}
	if len(p.audioInput) != 0 {
		t.Fatalf("p.audioInput duplicated %d bytes despite active whisperStream", len(p.audioInput))
	}
	if p.whisperStream == nil {
		t.Fatal("expected p.whisperStream != nil")
	}

	// 3. Pre-TTS promotion skips FinishWithDiag when spec.whisperChecked && <400ms new PCM.
	// Use a whisperStream with valid voiced audio and a snapshot marked whisper=true at
	// exact same PCMMS (delta=0 < 400ms). If FinishWithDiag ran synchronously, it would
	// flip p.inputWhisper to false and discard Pre-TTS; skipping it preserves spec.whisper=true.
	up := make(chan wire.Frame, 16)
	down := make(chan wire.Frame, 32)
	n2 := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, &Engine{})
	defer n2.Close()
	n2.StreamingTTS = true

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	specCtx, specCancel := context.WithCancel(pctx)
	defer specCancel()

	wsReuse := newWhisperStream()
	wsReuse.Enqueue(voiced)
	wsReuse.Drain()
	reuseMS, _ := wsReuse.DrainPCMMS()

	doneCh := make(chan struct{})
	close(doneCh)
	spec := &speculativeRun{
		text:             "сколько будет два плюс два",
		norm:             "сколько будет два плюс два",
		canonical:        canonicalSpecKey("сколько будет два плюс два"),
		decision:         RouteDecision{Route: "llm"},
		ctx:              specCtx,
		cancel:           specCancel,
		started:          time.Now(),
		preSplitter:      &sentenceSplitter{},
		preTTSID:         "pre-reuse-1",
		preTTSText:       "Четыре.",
		whisperChecked:   true,
		whisper:          true,
		whisperSnapPCMMS: reuseMS,
		result:           Resolution{Route: "llm", Answer: "Четыре."},
		done:             doneCh,
	}
	p2 := &nativeRequest{
		id:            "req-reuse",
		requestID:     "app-reuse",
		text:          "сколько будет два плюс два",
		final:         true,
		ctx:           pctx,
		cancel:        pcancel,
		whisperStream: wsReuse,
		spec:          spec,
	}
	n2.mu.Lock()
	n2.requests[p2.id] = p2
	n2.tts["pre-reuse-1"] = p2
	n2.listenTurn = p2
	n2.mu.Unlock()
	feedSpeech(t, n2, "pre-reuse-1", 220, false)

	n2.maybeResolve(p2)

	// Wait for StreamControl close on promoted stream 220.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-down:
			if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				n2.mu.Lock()
				gotW := p2.inputWhisper
				n2.mu.Unlock()
				if !gotW {
					t.Fatal("expected Pre-TTS promotion to reuse snapshot whisper verdict without running FinishWithDiag")
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for promoted Pre-TTS close")
		}
	}
}

// Fix #3: isRawBinaryStreamFrame catches non-OggS binary continuation chunks (stream IDs 1..65535)
// without false-matching AAPI or bare protobuf, and Proxy routes them to Native.collectWhisperAudio.
func TestIsRawBinaryStreamFrameAndProxyCollectWhisper(t *testing.T) {
	t.Setenv("QUASAR_AUTO_WHISPER", "1")
	if !isRawBinaryStreamFrame(websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, 1), []byte("OggSrest")...)) {
		t.Fatal("expected OggS frame to match")
	}
	if !isRawBinaryStreamFrame(websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, 42), []byte{0xde, 0xad, 0xbe, 0xef}...)) {
		t.Fatal("expected non-OggS small streamID continuation frame to match")
	}
	if !isRawBinaryStreamFrame(websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, 0x40000002), []byte("OggSrest")...)) {
		t.Fatal("expected synthetic high streamID OggS frame to match")
	}
	for _, neg := range [][]byte{
		[]byte("AAPI\x0a\x02hi"),
		{0x0a, 0x03, 'f', 'o', 'o'},
		{0, 0, 0, 0, 1, 2},
		{0, 0, 1},
		{0, 255, 1, 2, 128, 254},
	} {
		if isRawBinaryStreamFrame(websocket.MessageBinary, neg) {
			t.Errorf("unexpected match for %x", neg)
		}
	}
	if isRawBinaryStreamFrame(websocket.MessageText, []byte{0, 0, 0, 1, 'O', 'g', 'g', 'S'}) {
		t.Fatal("text frame must never match isRawBinaryStreamFrame")
	}

	// End-to-end Proxy -> Native: split real Ogg file into small non-OggS continuation chunks
	// and confirm collectWhisperAudio receives every single byte.
	voiced, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer up.Close()

	var nativeMu sync.Mutex
	var capturedNative *Native
	proxy := httptest.NewServer(&Proxy{
		Upstream: "ws" + strings.TrimPrefix(up.URL, "http"),
		NewSession: func(ctx context.Context, upSend, downSend Sender) Session {
			n := NewNative(ctx, upSend, downSend, nil)
			nativeMu.Lock()
			capturedNative = n
			nativeMu.Unlock()
			return n
		},
	})
	defer proxy.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(proxy.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()

	// Send VoiceInput on stream 7 to register micStreams[7].
	voiceIn := aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "proxy-mic-1", StreamId: new(int64(7))},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-proxy-mic-1")},
			Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{}},
		}},
	}}})
	if err := c.Write(ctx, websocket.MessageBinary, voiceIn); err != nil {
		t.Fatal(err)
	}
	// Send Ogg file in 200-byte chunks (most chunks do NOT start with "OggS"!).
	for off := 0; off < len(voiced); off += 200 {
		end := min(off+200, len(voiced))
		frame := append(binary.BigEndian.AppendUint32(nil, 7), voiced[off:end]...)
		if err := c.Write(ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatal(err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		nativeMu.Lock()
		n := capturedNative
		nativeMu.Unlock()
		if n != nil {
			n.mu.Lock()
			req := n.requests["proxy-mic-1"]
			gotBytes := 0
			var ws *whisperStream
			if req != nil {
				gotBytes = req.audioInputBytes
				ws = req.whisperStream
			}
			n.mu.Unlock()
			if gotBytes == len(voiced) && ws != nil {
				if _, _, err := ws.FinishWithDiag(); err != nil {
					t.Fatalf("whisperStream.FinishWithDiag failed after proxy continuation chunks: %v", err)
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("proxy did not deliver all non-OggS continuation audio chunks to Native.collectWhisperAudio")
}

// Fix #4: Russian incomplete question/command starters block premature speculative launch,
// and default SpeculativeIdleDelay is raised to 180ms (2 words) / 140ms (>=3 words).
func TestSpeculativeIncompleteStartersAndIdleDelay(t *testing.T) {
	launched := make(chan string, 8)
	engine := &Engine{LLM: completionFunc(func(_ context.Context, msgs []llm.Message, _ bool) (string, error) {
		if len(msgs) > 0 {
			launched <- msgs[len(msgs)-1].Content
		}
		return "Ответ.", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := engine.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}

	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		engine,
	)
	defer n.Close()

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	p := &nativeRequest{id: "spec-starters", ctx: pctx, cancel: pcancel}

	makePartial := func(text string) *asr.TAsrResult {
		return &asr.TAsrResult{
			Recognition: []*recognition.TAsrRecognition{{Normalized: new(text)}},
		}
	}

	for _, incomplete := range []string{
		"кто такая",
		"что такое",
		"а сколько",
		"ну почему",
		"алиса расскажи",
		"подскажи пожалуйста что",
		"можно",
		"а где",
	} {
		n.mu.Lock()
		n.handleSpeculativePartialLocked(p, makePartial(incomplete))
		if p.specTimerCancel != nil || p.spec != nil {
			n.mu.Unlock()
			t.Fatalf("incomplete starter %q unexpectedly armed speculative timer/launch", incomplete)
		}
		n.mu.Unlock()
	}

	// Complete 2-word phrase must NOT fire before 120ms (old 100ms), and MUST fire by 350ms (180ms default).
	n.mu.Lock()
	n.handleSpeculativePartialLocked(p, makePartial("столица франции"))
	n.mu.Unlock()
	select {
	case got := <-launched:
		t.Fatalf("2-word speculative launched too early (<120ms): %q", got)
	case <-time.After(120 * time.Millisecond):
	}
	select {
	case <-launched:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("2-word speculative did not launch after 180ms idle delay")
	}
}

// Fix #6: webCueCache rotates across varied search cue phrases (warming each
// on first use), pickCached returns an already-cached cue without WAN RTT, and
// triggerWebSearchCue splices cached cue onto an already-open progress stream.
func TestWebSearchCueSplicesOntoOpenProgressStream(t *testing.T) {
	cache := newWebCueCache()
	speak := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "s-cue", StreamId: new(int64(10))},
		Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
	}}}
	ogg := speechFixture(10)
	// First pick on cold cache returns phrase 0 with nil cached, then rotates to phrase 1.
	t1, c1 := cache.pickNext()
	if t1 != webSearchCueTexts[0] || c1 != nil {
		t.Fatalf("cold pickNext() => (%q, %v), want (%q, nil)", t1, c1, webSearchCueTexts[0])
	}
	cache.put(t1, speak, [][]byte{ogg}, 500)
	t2, _ := cache.pickNext()
	if t2 != webSearchCueTexts[1] {
		t.Fatalf("second pickNext() => %q, want rotated %q", t2, webSearchCueTexts[1])
	}
	// pickCached MUST return an already-cached cue for zero-RTT open-stream splicing.
	if tc, cc := cache.pickCached(); tc != t1 || cc == nil {
		t.Fatalf("pickCached() => (%q, %v), want cached %q", tc, cc, t1)
	}
	// Cache the next rotated phrase (t2) so the open-stream splice hits RAM cleanly.
	cache.put(t2, speak, [][]byte{ogg}, 500)

	// Now verify splicing onto an already-open progress stream (p.streaming && !p.earlyStream && !p.ttsInFlight).
	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { return nil },
		func(_ context.Context, _ websocket.MessageType, data []byte) error {
			down <- decodeServerFrame(websocket.MessageBinary, data)
			return nil
		},
		nil,
	)
	defer n.Close()
	n.SearchCues = true
	n.webCues = cache

	pctx, pcancel := context.WithCancel(t.Context())
	defer pcancel()
	ready := make(chan struct{})
	close(ready)
	const openStream uint32 = 0x40000010
	p := &nativeRequest{
		id:              "splice-prog",
		requestID:       "app-splice-prog",
		ctx:             pctx,
		cancel:          pcancel,
		local:           true,
		streaming:       true,
		earlyStream:     false,
		ttsInFlight:     false,
		audioStarted:    true,
		audioIsProgress: true,
		audioStream:     openStream,
		streamReady:     ready,
	}
	// Prime p.audio as progress primer already did.
	p.audio.next()
	if _, err := p.audio.feed(ogg); err != nil {
		t.Fatal(err)
	}
	if err := p.audio.endSource(); err != nil {
		t.Fatal(err)
	}
	_ = p.audio.flushPending(0, 0)

	n.triggerWebSearchCue(p)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-down:
			if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				t.Fatal("splicing onto open progress stream must not emit a duplicate TtsSpeak")
			}
			if f.Server == nil && len(f.Raw) > 8 && binary.BigEndian.Uint32(f.Raw[:4]) == openStream && string(f.Raw[4:8]) == "OggS" {
				n.mu.Lock()
				early := p.earlyStream
				isProg := p.audioIsProgress
				n.mu.Unlock()
				if !early || isProg {
					t.Fatalf("expected earlyStream=true audioIsProgress=false, got early=%v prog=%v", early, isProg)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for cached web_search cue spliced onto open progress stream")
		}
	}
}

// Fix #7: Yandex route releases n.serverMu across blocking WAN n.upForTurn writes
// while keeping p.outputPending=true, and barge-in CancelRequest cancels both ttsID & nextTTSID asynchronously.
func TestYandexRouteReleasesServerMuDuringUpWriteAndBargeInCancelsNextTTS(t *testing.T) {
	t.Run("yandex_releases_serverMu", func(t *testing.T) {
		continueEntered := make(chan struct{})
		releaseContinue := make(chan struct{})
		down := make(chan []byte, 32)

		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
			f := wire.Decode(data, wire.ClientToServer)
			if f.Kind() == "ContinueRequest" {
				close(continueEntered)
				<-releaseContinue
			}
			return nil
		}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
			down <- bytes.Clone(data)
			return nil
		}, resolverFunc(func(context.Context, string) (Resolution, error) {
			return Resolution{Route: "yandex"}, nil
		}))
		defer n.Close()

		if err := n.Client(t.Context(), websocket.MessageBinary, cloudGateInput("yn-1", "погода")); err != nil {
			t.Fatal(err)
		}
		// Buffer one cloud frame before ContinueRequest unblocks.
		frame1 := cloudGateResponse("yn-1")
		if err := n.Server(t.Context(), websocket.MessageBinary, frame1); err != nil {
			t.Fatal(err)
		}
		// Wait until maybeResolve is blocked inside n.upForTurn(ContinueRequest).
		select {
		case <-continueEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ContinueRequest write")
		}
		// While ContinueRequest is blocked on WAN, ServerFrame MUST NOT deadlock on n.serverMu!
		frame2 := cloudGatePart("yn-1", "Солнечно")
		srvDone := make(chan error, 1)
		go func() {
			srvDone <- n.Server(t.Context(), websocket.MessageBinary, frame2)
		}()
		select {
		case err := <-srvDone:
			if err != nil {
				t.Fatalf("ServerFrame failed while ContinueRequest blocked: %v", err)
			}
		case <-time.After(300 * time.Millisecond):
			close(releaseContinue)
			t.Fatal("ServerFrame stalled on n.serverMu while yandex ContinueRequest was blocked")
		}
		// Neither buffered frame should have leaked downstream before ContinueRequest finishes.
		assertCloudGateQuiet(t, down)

		close(releaseContinue)
		if got := nextCloudGate(t, down); !bytes.Equal(got, frame1) {
			t.Fatal("replayed frame 1 out of order")
		}
		if got := nextCloudGate(t, down); !bytes.Equal(got, frame2) {
			t.Fatal("replayed frame 2 out of order")
		}
	})

	t.Run("barge_in_cancels_tts_and_next_tts_async", func(t *testing.T) {
		up := make(chan string, 16)
		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
			f := wire.Decode(data, wire.ClientToServer)
			if c := f.Client.GetEvent().GetCancelRequest(); c != nil {
				up <- c.GetRequestMessageId()
			}
			return nil
		}, func(context.Context, websocket.MessageType, []byte) error { return nil }, nil)
		defer n.Close()

		pctx, pcancel := context.WithCancel(t.Context())
		defer pcancel()
		p := &nativeRequest{
			id:        "req-barge",
			ctx:       pctx,
			cancel:    pcancel,
			ttsID:     "tts-active-1",
			nextTTSID: "tts-next-2",
		}
		n.mu.Lock()
		n.requests[p.id] = p
		n.tts[p.ttsID] = p
		n.tts[p.nextTTSID] = p
		n.mu.Unlock()

		cancelMsg := aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
			Header: &header.TEventHeader{MessageId: "c-barge"},
			Event:  &client.TClientMessage_TEvent_CancelRequest{CancelRequest: &cancellation.TCancelRequest{RequestMessageId: "req-barge"}},
		}}})
		if err := n.Client(t.Context(), websocket.MessageBinary, cancelMsg); err != nil {
			t.Fatal(err)
		}

		// First frame sent upstream must be the client's own CancelRequest ("req-barge"),
		// followed asynchronously by both "tts-active-1" and "tts-next-2".
		var got []string
		deadline := time.After(2 * time.Second)
		for len(got) < 3 {
			select {
			case id := <-up:
				got = append(got, id)
			case <-deadline:
				t.Fatalf("expected 3 CancelRequest frames (client + ttsID + nextTTSID), got %v", got)
			}
		}
		if got[0] != "req-barge" {
			t.Fatalf("expected client CancelRequest forwarded first, got order %v", got)
		}
		if !slices.Contains(got[1:], "tts-active-1") || !slices.Contains(got[1:], "tts-next-2") {
			t.Fatalf("expected async cancels for both ttsID and nextTTSID, got %v", got)
		}
	})
}

func TestEarlyCueTimerFiresEarlyCancelsOnDeltaAndNeverDoubleFires(t *testing.T) {
	cache := newWebCueCache()
	speak := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "s-early", StreamId: new(int64(10))},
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
	n.EarlyCueDelay = 25 * time.Millisecond
	n.SlowCueDelay = 120 * time.Millisecond

	// 1) Web-search-like question fires cue promptly after EarlyCueDelay and ignores duplicate triggerWebSearchCue.
	p1ctx, p1cancel := context.WithCancel(t.Context())
	defer p1cancel()
	p1 := &nativeRequest{id: "early-1", requestID: "app-e1", ctx: p1ctx, cancel: p1cancel}
	n.mu.Lock()
	n.requests[p1.id] = p1
	n.listenTurn = p1
	n.mu.Unlock()
	stop1 := n.startEarlyCueTimer(p1, "Какие сегодня новости?")
	deadline := time.After(500 * time.Millisecond)
	for speakCount.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("early cue did not fire after EarlyCueDelay")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	// Later SSE web_search_call arriving on the same turn must NOT fire a second cue.
	n.triggerWebSearchCue(p1)
	stop1()
	time.Sleep(30 * time.Millisecond)
	if got := speakCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 cue TtsSpeak, got %d", got)
	}

	// 2) Fast answer cancels timer before SlowCueDelay with 0 cues.
	speakCount.Store(0)
	p2ctx, p2cancel := context.WithCancel(t.Context())
	defer p2cancel()
	p2 := &nativeRequest{id: "early-2", requestID: "app-e2", ctx: p2ctx, cancel: p2cancel}
	n.mu.Lock()
	n.requests[p2.id] = p2
	n.listenTurn = p2
	n.mu.Unlock()
	stop2 := n.startEarlyCueTimer(p2, "Расскажи про луну")
	p2.firstDeltaSeen.Store(true)
	stop2()
	time.Sleep(150 * time.Millisecond)
	if got := speakCount.Load(); got != 0 {
		t.Fatalf("fast turn unexpectedly emitted %d cue(s)", got)
	}
}

func TestTurnMomentNoteAwareOfMusicAndPauseWithoutPollutingHistory(t *testing.T) {
	now := time.Now()
	note := formatTurnMomentNote(turnMoment{
		MusicPlaying: true,
		TrackTitle:   "Chihuahua",
		TrackArtist:  "Mambo King",
	}, now.Add(-12*time.Minute), now)
	if !strings.Contains(note, "12 мин") || !strings.Contains(note, "Chihuahua") || !strings.Contains(note, "Mambo King") {
		t.Fatalf("unexpected moment note: %q", note)
	}
	if empty := formatTurnMomentNote(turnMoment{}, now.Add(-30*time.Second), now); empty != "" {
		t.Fatalf("short gap without music should produce empty note, got %q", empty)
	}

	var gotUserPrompt string
	e := &Engine{LLM: completionFunc(func(_ context.Context, msgs []llm.Message, _ bool) (string, error) {
		gotUserPrompt = msgs[len(msgs)-1].Content
		return "Отличный трек!", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	ctx := withTurnMoment(t.Context(), turnMoment{MusicPlaying: true, TrackTitle: "Chihuahua", TrackArtist: "Mambo King"})
	res, err := e.Resolve(ctx, "Вот это лучше")
	if err != nil || res.Answer != "Отличный трек!" {
		t.Fatalf("Resolve failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(gotUserPrompt, "Chihuahua") || !strings.HasSuffix(gotUserPrompt, "\nВот это лучше") {
		t.Fatalf("LLM did not receive ambient music note: %q", gotUserPrompt)
	}
	// Dialogue history must store clean user text, never the transient [Фон: ...] wrapper.
	hist := e.dialogue().View(ctx).Messages
	if len(hist) != 2 || hist[0].Content != "Вот это лучше" {
		t.Fatalf("moment note leaked into stored dialogue history: %+v", hist)
	}
}

func TestAudioClockStartPreventsKeepaliveOverestimateAfterProgressWait(t *testing.T) {
	now := time.Now()
	p := &nativeRequest{
		audioOpenedAt: now.Add(-3900 * time.Millisecond),
		firstTTSAt:    now.Add(-400 * time.Millisecond),
	}
	if got := p.audioClockStart(); !got.Equal(p.audioOpenedAt) {
		t.Fatalf("audioClockStart() = %v, want audioOpenedAt %v", got, p.audioOpenedAt)
	}
	// Total stream has 3.5s progress silence + 1.0s sentence 1 = 4.5s encoded,
	// with 3.9s elapsed since stream open => only 600ms buffered in speaker.
	// Delay must reserve 250ms and fire around ~350ms, never saturate at 1000ms.
	delay := keepaliveDelay(4500*time.Millisecond, p.audioClockStart(), 1000*time.Millisecond)
	if delay > 450*time.Millisecond || delay < 200*time.Millisecond {
		t.Fatalf("keepaliveDelay after progress wait = %v, want ~350ms (not saturated)", delay)
	}

	// Legacy fallback when audioOpenedAt is unset.
	pLegacy := &nativeRequest{firstTTSAt: now.Add(-200 * time.Millisecond)}
	if got := pLegacy.audioClockStart(); !got.Equal(pLegacy.firstTTSAt) {
		t.Fatalf("legacy audioClockStart() = %v, want firstTTSAt %v", got, pLegacy.firstTTSAt)
	}
}

func TestWebSearchCueRotatesAndSynthesizesLiveWhenProgressStreamAlreadyOpen(t *testing.T) {
	var sentTexts []string
	var mu sync.Mutex
	sentCh := make(chan struct{}, 2)
	up := func(_ context.Context, _ websocket.MessageType, data []byte) error {
		f := wire.Decode(data, wire.ClientToServer)
		if f.Client == nil {
			return nil
		}
		if tts := f.Client.GetEvent().GetTtsGenerate(); tts != nil {
			mu.Lock()
			sentTexts = append(sentTexts, tts.GetText())
			mu.Unlock()
			select {
			case sentCh <- struct{}{}:
			default:
			}
		}
		return nil
	}
	down := func(_ context.Context, _ websocket.MessageType, _ []byte) error { return nil }

	n := NewNative(t.Context(), up, down, nil)
	defer n.Close()
	n.SearchCues = true
	n.webCues = newWebCueCache()
	// Pre-populate only phrase 0 in cache, then simulate two turns where progress
	// priming already opened the stream (p.streaming=true, p.audioStarted=true).
	n.webCues.put(webSearchCueTexts[0], &server.TServerMessage{}, [][]byte{speechFixture(10)}, 500)
	// First turn picks phrase 0 (cached).
	p1ctx, p1cancel := context.WithCancel(t.Context())
	defer p1cancel()
	ready1 := make(chan struct{})
	close(ready1)
	p1 := &nativeRequest{
		id: "req-1", requestID: "r1", ctx: p1ctx, cancel: p1cancel,
		streaming: true, audioStarted: true, audioStream: 0x40000002,
		streamReady: ready1, header: &header.TEventHeader{},
	}
	n.triggerWebSearchCue(p1)
	// Second turn MUST advance to phrase 1 and synthesize it live instead of sticking on phrase 0.
	p2ctx, p2cancel := context.WithCancel(t.Context())
	defer p2cancel()
	ready2 := make(chan struct{})
	close(ready2)
	p2 := &nativeRequest{
		id: "req-2", requestID: "r2", ctx: p2ctx, cancel: p2cancel,
		streaming: true, audioStarted: true, audioStream: 0x40000004,
		streamReady: ready2, header: &header.TEventHeader{},
	}
	n.triggerWebSearchCue(p2)

	select {
	case <-sentCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live TtsGenerate of rotated phrase on open progress stream")
	}
	p1cancel()
	p2cancel()

	mu.Lock()
	defer mu.Unlock()
	if len(sentTexts) != 1 || sentTexts[0] != webSearchCueTexts[1] {
		t.Fatalf("expected live TTS synthesis for rotated phrase %q on open progress stream, got %v", webSearchCueTexts[1], sentTexts)
	}
}

func TestSearchCuesDisabledByDefaultAndControlledByTuning(t *testing.T) {
	var emitted atomic.Int32
	n := NewNative(t.Context(),
		func(context.Context, websocket.MessageType, []byte) error { emitted.Add(1); return nil },
		func(context.Context, websocket.MessageType, []byte) error { emitted.Add(1); return nil },
		nil,
	)
	defer n.Close()
	n.EarlyCueDelay = 10 * time.Millisecond
	n.SlowCueDelay = 20 * time.Millisecond
	n.Tuning = &RuntimeTuning{} // SearchCues zero-value == false

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{id: "off-1", requestID: "r-off", ctx: pctx, cancel: cancel}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	stop := n.startEarlyCueTimer(p, "Какой курс доллара сегодня?")
	n.triggerWebSearchCue(p)
	time.Sleep(50 * time.Millisecond)
	stop()

	if got := emitted.Load(); got != 0 {
		t.Fatalf("search cues must stay completely silent by default, got %d emitted frames", got)
	}
}
