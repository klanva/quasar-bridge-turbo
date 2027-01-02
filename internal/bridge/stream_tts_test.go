package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	device "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/common/device_state"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

func TestSentenceSplitterRussian(t *testing.T) {
	var s sentenceSplitter
	var got []string
	deltas := []string{
		"Сегодня 27 декабря, в РФ отмечают День спасателя.",
		" Этот праздник учредили в 1995 г. указом президента.",
		" А ещё это отличное время для отдыха!",
		" Финал.",
	}
	for _, d := range deltas {
		got = append(got, s.Feed(d)...)
	}
	rem, emitted, aborted := s.Flush()
	if aborted {
		t.Fatal("unexpected abort")
	}
	if emitted != 3 {
		t.Fatalf("emitted = %d, want 3 (got=%q)", emitted, got)
	}
	want := []string{
		"Сегодня 27 декабря, в РФ отмечают День спасателя.",
		"Этот праздник учредили в 1995 г. указом президента.",
		"А ещё это отличное время для отдыха!",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("chunks mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if rem != "Финал." {
		t.Fatalf("rem = %q, want %q", rem, "Финал.")
	}
}

func TestSentenceSplitterFirstTokenImmediateAndWordFallback(t *testing.T) {
	var s1 sentenceSplitter
	if got := s1.Feed("Привет!"); !slices.Equal(got, []string{"Привет!"}) {
		t.Fatalf("expected immediate ! emit without trailing space, got %q", got)
	}

	var s2 sentenceSplitter
	// Short two-word openings must NOT be chopped mid-phrase (causes TTS stutter).
	if got := s2.Feed("Калитки делают из ржаного теста"); len(got) != 0 {
		t.Fatalf("short opening without punctuation should wait for natural boundary, got %q", got)
	}
	longNoPunct := " и обычно подают тёплыми с картофельной или творожной начинкой на завтрак"
	got := s2.Feed(longNoPunct)
	if len(got) != 1 {
		t.Fatalf("expected 1 word-boundary fallback chunk for >42-rune run-on, got %q", got)
	}
	if len([]rune(got[0])) < 40 {
		t.Fatalf("fallback chunk too short (would chop prosody): %q", got[0])
	}
}

func TestSpeculativeIdleTimerAndPreTTSZeroWaitDelivery(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	var llmCalls atomic.Int32
	engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
		llmCalls.Add(1)
		if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
			onDelta("Луна — спутник Земли.")
		}
		if onDone := llm.TextDoneForTest(ctx); onDone != nil {
			onDone()
		}
		return "Луна — спутник Земли.", nil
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

	// Send VoiceInput.
	voiceIn := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "spec-pre-req"},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-spec-pre")},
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

	// Send ONE non-final AsrResult (no AggregatedRecognition) -> 15ms idle timer must trigger LLM + Pre-TTS!
	partial := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-1", RefMessageId: "spec-pre-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("расскажи про луну")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial)); err != nil {
		t.Fatal(err)
	}
	<-down // partial AsrResult forwarded

	// Wait for speculative pre-TTS TtsGenerate BEFORE EndOfUtt!
	var preTTSID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" || f.Client.GetEvent().GetTtsGenerate().GetText() != "Луна — спутник Земли." {
			t.Fatalf("expected pre-TTS TtsGenerate, got %s %q", f.Kind(), f.Client.GetEvent().GetTtsGenerate().GetText())
		}
		preTTSID = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("speculative pre-TTS was not launched before EndOfUtt")
	}

	// Feed complete Yandex TTS response BEFORE EndOfUtt -> must buffer silently (0 downstream frames)!
	feedSpeech(t, n, preTTSID, 91, false)
	if len(down) != 0 {
		t.Fatalf("speculative pre-TTS leaked %d frames downstream before EndOfUtt", len(down))
	}

	// Now send EndOfUtt matching the speculation!
	finalASR := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-2", RefMessageId: "spec-pre-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(true),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Расскажи про Луну")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(finalASR)); err != nil {
		t.Fatal(err)
	}

	// Speaker must receive TtsSpeak + buffered audio + StreamControl(Close) with ZERO second TtsGenerate!
	var sawSpeak, sawAudio, sawClose bool
	deadline := time.After(2 * time.Second)
	for !(sawSpeak && sawAudio && sawClose) {
		select {
		case f := <-down:
			if f.Server == nil && len(f.Raw) > 4 && binary.BigEndian.Uint32(f.Raw[:4]) == 91 {
				sawAudio = true
			} else if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				sawSpeak = true
			} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for promoted pre-TTS: speak=%v audio=%v close=%v", sawSpeak, sawAudio, sawClose)
		}
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected 1 LLM call (spec hit), got %d", llmCalls.Load())
	}
	for len(up) > 0 {
		f := <-up
		if f.Kind() == "TtsGenerate" {
			t.Fatalf("duplicate TtsGenerate sent after pre-TTS promotion: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	}
}

func TestSentenceSplitterAbortsOnMarkup(t *testing.T) {
	var s sentenceSplitter
	if got := s.Feed("Привет! <speaker effect=\"megaphone\">Внимание!"); len(got) != 0 {
		t.Fatalf("expected abort without emitting, got %q", got)
	}
	_, emitted, aborted := s.Flush()
	if !aborted || emitted != 0 {
		t.Fatalf("aborted=%v emitted=%d, want true, 0", aborted, emitted)
	}
}

func TestSentenceSplitterAllowsBareAngleAndPipe(t *testing.T) {
	var s sentenceSplitter
	var got []string
	got = append(got, s.Feed("Если x < 5 и A | B верно, то ответ равен десяти. ")...)
	got = append(got, s.Feed("Продолжение следует.")...)
	rem, emitted, aborted := s.Flush()
	if aborted {
		t.Fatal("bare < or | should not abort streaming")
	}
	if emitted != 1 || rem != "Продолжение следует." {
		t.Fatalf("got=%q rem=%q emitted=%d", got, rem, emitted)
	}
}

func TestSentenceSplitterMidStreamAbortPreservesSuffix(t *testing.T) {
	var s sentenceSplitter
	got := s.Feed("Первое предложение полностью готово к синтезу. ")
	if len(got) != 1 {
		t.Fatalf("expected 1 emitted chunk, got %q", got)
	}
	if extra := s.Feed("А дальше <speaker effect=\"megaphone\">важное сообщение "); len(extra) != 0 {
		t.Fatalf("expected no early chunks after abort, got %q", extra)
	}
	if extra := s.Feed("до самого конца."); len(extra) != 0 {
		t.Fatalf("expected no early chunks after abort, got %q", extra)
	}
	rem, emitted, aborted := s.Flush()
	if !aborted || emitted != 1 {
		t.Fatalf("aborted=%v emitted=%d", aborted, emitted)
	}
	wantRem := "А дальше <speaker effect=\"megaphone\">важное сообщение до самого конца."
	if rem != wantRem {
		t.Fatalf("lost suffix after mid-stream abort:\ngot:  %q\nwant: %q", rem, wantRem)
	}
}

func TestSentenceSplitterClauseFallback(t *testing.T) {
	var s sentenceSplitter
	long := "Голубой свет имеет более короткую длину волны и рассеивается молекулами воздуха сильнее, чем красный и жёлтый спектр"
	got := s.Feed(long)
	if len(got) != 1 {
		t.Fatalf("expected 1 early clause chunk, got %d (%q)", len(got), got)
	}
	if got[0] != "Голубой свет имеет более короткую длину волны и рассеивается молекулами воздуха сильнее," {
		t.Fatalf("unexpected clause chunk: %q", got[0])
	}
}

func TestNeedsWebSearch(t *testing.T) {
	nowYear := time.Now().Year()
	shouldSearch := []string{
		"Какой сегодня праздник?",
		"Сколько сейчас стоит доллар?",
		"Почём сегодня биткоин?",
		"Что нового в мире?",
		"Кто президент Франции?",
		"Кто мэр Москвы?",
		"Где ближайший банкомат?",
		"Какие фильмы вышли в этом году?",
		"Какие праздники в этом месяце?",
		"Именно research сделай вот типа gemini neon есть такая модель",
		"А где можно купить самца канарейки?",
		"А где можно посмотреть эти поздравления?",
		"До скольки работает перекресток?",
		"Свежие новости за неделю",
		fmt.Sprintf("Главные события %d года", nowYear),
	}
	for _, q := range shouldSearch {
		if !needsWebSearch(q) {
			t.Errorf("expected web search for %q", q)
		}
	}

	shouldNotSearch := []string{
		"Почему небо голубое?",
		"Как переводится come easy?",
		"Сколько процентов составляет 30 от 200?",
		"Оцени это стихотворение",
		"Что такое оценка риска?",
		"Где находится центр круга?",
		"Как происходит химическая реакция?",
		"Что такое транзакция в базе данных?",
		"За счёт чего летает самолёт?",
		"Найди корень из 144",
		"Найди синоним к слову быстрый",
		"Как летает самолёт?",
		"Дата рождения Пушкина",
		"Кто был последним императором Рима?",
		"При скольких градусах кипит вода?",
		"Как запечь стейки форели свежемороженной в духовке?",
		"Когда проходил самый лучший день?",
		"Кто такая Bottega Veneta?",
		"Что такое импичата?",
	}
	for _, q := range shouldNotSearch {
		if needsWebSearch(q) {
			t.Errorf("did not expect web search for static query %q", q)
		}
	}
}

func TestFinishEarlyStreamEmitsOggEOSWhenPendingFlushed(t *testing.T) {
	down := make(chan wire.Frame, 32)
	up := make(chan wire.Frame, 16)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
		up <- wire.Decode(b, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, nil)
	defer n.Close()

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id:        "eos-req",
		requestID: "app-eos",
		ctx:       pctx,
		cancel:    cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	n.enqueueStreamSpeech(p, "Первое предложение полностью готово к синтезу.")
	var ttsID string
	for {
		f := <-up
		if f.Kind() == "TtsGenerate" {
			ttsID = f.Client.GetEvent().GetHeader().GetMessageId()
			break
		}
	}
	// Feed complete first sentence audio + StreamControl(Close) while LLM is still running.
	feedSpeech(t, n, ttsID, 72, false)

	// Verify old ttsID was cleaned from n.tts map (Bug #4 fix).
	n.mu.Lock()
	_, leaked := n.tts[ttsID]
	n.mu.Unlock()
	if leaked {
		t.Fatal("finished earlyStream ttsID leaked in n.tts map")
	}

	// Drain earlier frames before finalization.
	for len(down) > 0 {
		<-down
	}

	// Now finalize with empty tail: must emit non-empty Ogg page with EOS flag (0x04)!
	if err := n.finishEarlyStream(p, "Первое предложение полностью готово к синтезу.", "Первое предложение полностью готово к синтезу.", ""); err != nil {
		t.Fatal(err)
	}
	gotEOS := false
	gotClose := false
	for len(down) > 0 {
		f := <-down
		if f.Kind() == "opaque" && len(f.Raw) > 4 {
			ogg := f.Raw[4:]
			if len(ogg) >= 27 && string(ogg[:4]) == "OggS" && ogg[5]&4 != 0 {
				gotEOS = true
			}
		}
		if f.Kind() == "StreamControl" && f.Server.GetStreamControl().GetClose() != nil {
			gotClose = true
		}
	}
	if !gotEOS || !gotClose {
		t.Fatalf("expected Ogg EOS page + StreamControl Close, gotEOS=%v gotClose=%v", gotEOS, gotClose)
	}
}

func TestEarlyStreamFinalChunkEmitsOggEOS(t *testing.T) {
	down := make(chan wire.Frame, 32)
	up := make(chan wire.Frame, 16)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
		up <- wire.Decode(b, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, nil)
	defer n.Close()

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id:        "eos-final-chunk",
		requestID: "app-eos-final",
		ctx:       pctx,
		cancel:    cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	// Enqueue first sentence; LLM finishes BEFORE TTS StreamControl(Close) arrives.
	n.enqueueStreamSpeech(p, "Первое предложение полностью готово к синтезу.")
	var ttsID string
	for {
		f := <-up
		if f.Kind() == "TtsGenerate" {
			ttsID = f.Client.GetEvent().GetHeader().GetMessageId()
			break
		}
	}
	if err := n.finishEarlyStream(p, "Первое предложение полностью готово к синтезу.", "Первое предложение полностью готово к синтезу.", ""); err != nil {
		t.Fatal(err)
	}
	for len(down) > 0 {
		<-down
	}

	// Now TTS audio + StreamControl(Close) arrives while llmFinished==true && len(ttsQueue)==0.
	feedSpeech(t, n, ttsID, 72, false)

	gotEOS := false
	gotClose := false
	for len(down) > 0 {
		f := <-down
		if f.Kind() == "opaque" && len(f.Raw) > 4 {
			ogg := f.Raw[4:]
			if len(ogg) >= 27 && string(ogg[:4]) == "OggS" && ogg[5]&4 != 0 {
				gotEOS = true
			}
		}
		if f.Kind() == "StreamControl" && f.Server.GetStreamControl().GetClose() != nil {
			gotClose = true
		}
	}
	if !gotEOS || !gotClose {
		t.Fatalf("final earlyStream chunk missing Ogg EOS or Close: gotEOS=%v gotClose=%v", gotEOS, gotClose)
	}
}

func TestNativeMusicPlayingAllSources(t *testing.T) {
	now := time.Unix(1700000100, 0)
	cases := []struct {
		name  string
		state *device.TDeviceState
		want  bool
	}{
		{
			name:  "audio_playing",
			state: &device.TDeviceState{AudioPlayer: &device.TDeviceState_TAudioPlayer{PlayerState: device.TDeviceState_TAudioPlayer_Playing.Enum()}},
			want:  true,
		},
		{
			name:  "audio_buffering",
			state: &device.TDeviceState{AudioPlayer: &device.TDeviceState_TAudioPlayer{PlayerState: device.TDeviceState_TAudioPlayer_Buffering.Enum()}},
			want:  true,
		},
		{
			name: "audio_paused_recently_ducked",
			state: &device.TDeviceState{AudioPlayer: &device.TDeviceState_TAudioPlayer{
				PlayerState:       device.TDeviceState_TAudioPlayer_Paused.Enum(),
				LastPlayTimestamp: new(float64(now.Add(-2 * time.Second).UnixMilli())),
				LastStopTimestamp: new(float64(now.Add(-60 * time.Second).UnixMilli())),
			}},
			want: true,
		},
		{
			name: "audio_paused_stale",
			state: &device.TDeviceState{AudioPlayer: &device.TDeviceState_TAudioPlayer{
				PlayerState:       device.TDeviceState_TAudioPlayer_Paused.Enum(),
				LastPlayTimestamp: new(float64(now.Add(-30 * time.Second).UnixMilli())),
			}},
			want: false,
		},
		{
			name: "legacy_music_playing",
			state: &device.TDeviceState{Music: &device.TDeviceState_TMusic{
				CurrentlyPlaying: &device.TDeviceState_TMusic_TCurrentlyPlaying{TrackId: new("t1")},
				Player:           &device.TDeviceState_TMusic_TPlayer{Pause: new(false)},
			}},
			want: true,
		},
		{
			name: "legacy_music_paused",
			state: &device.TDeviceState{Music: &device.TDeviceState_TMusic{
				CurrentlyPlaying: &device.TDeviceState_TMusic_TCurrentlyPlaying{TrackId: new("t1")},
				Player:           &device.TDeviceState_TMusic_TPlayer{Pause: new(true)},
			}},
			want: false,
		},
		{
			name: "bluetooth_playing",
			state: &device.TDeviceState{Bluetooth: &device.TDeviceState_TBluetooth{
				CurrentlyPlaying: &device.TDeviceState_TBluetooth_TCurrentlyPlaying{TrackId: new("bt1")},
			}},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{
				DeviceStateType: &request.TAliceRequestProto_TRequest_DeviceState{DeviceState: tc.state},
			}}
			if got := nativeMusicPlayingAt(req, now); got != tc.want {
				t.Fatalf("nativeMusicPlayingAt = %v, want %v", got, tc.want)
			}
		})
	}
}

type mockSpecResolver struct {
	calls   atomic.Int32
	started chan string
	release chan struct{}
}

func (m *mockSpecResolver) Resolve(ctx context.Context, text string) (Resolution, error) {
	return m.ResolveDecision(ctx, text, m.Decide(ctx, text))
}
func (m *mockSpecResolver) Decide(context.Context, string) RouteDecision {
	return RouteDecision{Route: "llm", Source: "default"}
}
func (m *mockSpecResolver) PreviewRoute(context.Context, string) RouteDecision {
	return RouteDecision{Route: "llm", Source: "default"}
}
func (m *mockSpecResolver) AllowsSpeculative() bool { return true }
func (m *mockSpecResolver) ResolveDecision(ctx context.Context, text string, _ RouteDecision) (Resolution, error) {
	m.calls.Add(1)
	select {
	case m.started <- text:
	default:
	}
	select {
	case <-ctx.Done():
		return Resolution{Route: "llm"}, ctx.Err()
	case <-m.release:
	}
	if onDelta := llm.WithTextDelta; onDelta != nil {
		// Just verify normal resolution path completes cleanly.
	}
	return Resolution{Route: "llm", Answer: "Спекулятивный ответ готов."}, nil
}

func TestSpeculativeASRPrelaunchHitAndMiss(t *testing.T) {
	t.Run("hit_avoids_double_call", func(t *testing.T) {
		res := &mockSpecResolver{started: make(chan string, 4), release: make(chan struct{})}
		down := make(chan wire.Frame, 32)
		n := NewNative(t.Context(), func(context.Context, websocket.MessageType, []byte) error { return nil }, func(_ context.Context, _ websocket.MessageType, b []byte) error {
			down <- wire.Decode(b, wire.ServerToClient)
			return nil
		}, res)
		defer n.Close()
		n.SpeculativeASR = true
		n.Metrics = NewMetricsStore(10)

		voice := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
			Header: &header.TEventHeader{MessageId: "spec-hit"},
			Event:  &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}},
		}}}
		if err := n.Client(t.Context(), websocket.MessageBinary, aa(voice)); err != nil {
			t.Fatal(err)
		}
		// Partial with AggregatedRecognition.IsFinal triggers immediate speculative pre-launch.
		partial := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{RefMessageId: "spec-hit"},
			Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
				EndOfUtt:     new(false),
				ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
				Recognition:  []*recognition.TAsrRecognition{{Normalized: new("почему небо голубое")}},
				AggregatedRecognition: &recognition.TAggregatedRecognition{
					RecognizedText: new("почему небо голубое"),
					IsFinal:        new(true),
				},
			}},
		}}}
		if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial)); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-res.started:
			if got != "почему небо голубое" {
				t.Fatalf("unexpected spec text: %q", got)
			}
		case <-time.After(time.Second):
			t.Fatal("speculative pre-launch did not fire")
		}
		// Final EndOfUtt matches after punctuation/case normalization!
		final := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{RefMessageId: "spec-hit"},
			Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
				EndOfUtt:     new(true),
				ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
				Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Почему небо голубое?")}},
			}},
		}}}
		if err := n.Server(t.Context(), websocket.MessageBinary, aa(final)); err != nil {
			t.Fatal(err)
		}
		close(res.release)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			snap := n.Metrics.Snapshot()
			if snap["total_turns"].(uint64) >= 1 {
				if snap["speculative_hits"].(int) != 1 {
					t.Fatalf("expected speculative_hits=1, got %v", snap)
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if res.calls.Load() != 1 {
			t.Fatalf("expected exactly 1 LLM call on speculative hit, got %d", res.calls.Load())
		}
	})

	t.Run("metrics_percentiles", func(t *testing.T) {
		ms := NewMetricsStore(3)
		for _, v := range []int64{100, 200, 300, 400} {
			ms.Record(TurnMetric{Route: "llm", TotalMS: v, LLMTTFTMS: v / 2})
		}
		snap := ms.Snapshot()
		if snap["total_turns"].(uint64) != 4 {
			t.Fatalf("total_turns=%v", snap["total_turns"])
		}
		if snap["p50_total_ms"].(int64) != 300 || snap["p95_total_ms"].(int64) != 400 {
			t.Fatalf("unexpected percentiles: %v", snap)
		}
	})
}

func TestSpeculativeASRv3AdaptiveDebounceAndTailGuard(t *testing.T) {
	t.Run("skips_dangling_tail_and_fires_on_first_complete_partial", func(t *testing.T) {
		res := &mockSpecResolver{started: make(chan string, 4), release: make(chan struct{})}
		n := NewNative(t.Context(), func(context.Context, websocket.MessageType, []byte) error { return nil }, func(context.Context, websocket.MessageType, []byte) error { return nil }, res)
		defer n.Close()
		n.SpeculativeASR = true
		n.Metrics = NewMetricsStore(10)

		voice := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
			Header: &header.TEventHeader{MessageId: "spec-v3"},
			Event:  &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}},
		}}}
		if err := n.Client(t.Context(), websocket.MessageBinary, aa(voice)); err != nil {
			t.Fatal(err)
		}
		// Partial ending on dangling preposition "по" must NOT launch speculation.
		dangling := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{RefMessageId: "spec-v3"},
			Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
				EndOfUtt:     new(false),
				ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
				Recognition:  []*recognition.TAsrRecognition{{Normalized: new("сделай ресерч по")}},
			}},
		}}}
		if err := n.Server(t.Context(), websocket.MessageBinary, aa(dangling)); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-res.started:
			t.Fatalf("dangling tail should not trigger speculative launch, got %q", got)
		case <-time.After(350 * time.Millisecond):
		}

		// Single complete partial with AggregatedRecognition.IsFinal=true and wakeword prefix must launch immediately!
		complete := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{RefMessageId: "spec-v3"},
			Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
				EndOfUtt:     new(false),
				ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
				Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Слушай Алиса почему небо голубое")}},
				AggregatedRecognition: &recognition.TAggregatedRecognition{
					RecognizedText: new("Слушай Алиса почему небо голубое"),
					IsFinal:        new(true),
				},
			}},
		}}}
		if err := n.Server(t.Context(), websocket.MessageBinary, aa(complete)); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-res.started:
			if got != "Слушай Алиса почему небо голубое" {
				t.Fatalf("unexpected spec text: %q", got)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("confirmed aggregated final did not trigger immediate speculative launch")
		}

		// Final without wakeword must still HIT!
		final := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{RefMessageId: "spec-v3"},
			Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
				EndOfUtt:     new(true),
				ResponseCode: recognition.EAsrResponseCode_OK.Enum(),
				Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Почему небо голубое?")}},
			}},
		}}}
		close(res.release)
		time.Sleep(20 * time.Millisecond) // Let spec finish before EndOfUtt -> tests pre-completed fast path too!
		if err := n.Server(t.Context(), websocket.MessageBinary, aa(final)); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			snap := n.Metrics.Snapshot()
			if snap["total_turns"].(uint64) >= 1 {
				if snap["speculative_hits"].(int) != 1 {
					t.Fatalf("expected speculative_hits=1, got %v", snap)
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if res.calls.Load() != 1 {
			t.Fatalf("expected 1 LLM call, got %d", res.calls.Load())
		}
	})

	t.Run("miss_never_pollutes_dialogue_history", func(t *testing.T) {
		var seenMsgs [][]llm.Message
		var mu atomic.Int32
		comp := completerFunc(func(_ context.Context, msgs []llm.Message, _ bool) (string, error) {
			mu.Add(1)
			seenMsgs = append(seenMsgs, slices.Clone(msgs))
			return "Ответ " + fmt.Sprint(mu.Load()), nil
		})
		eng := &Engine{
			LLM:      comp,
			Dialogue: dialogue.New(dialogue.Config{Enabled: true, TTLSeconds: 120, MaxTurns: 3, MaxChars: 2000}),
		}
		ctx := dialogue.WithSpeaker(t.Context(), "device:spec-test")
		ctx = eng.Prepare(ctx)
		// Simulate a speculative run completing BEFORE EndOfUtt, then missing.
		specRes, err := eng.ResolveDecision(withSpeculativeRun(ctx), "почему небо", RouteDecision{Route: "llm"})
		if err != nil || specRes.Answer == "" {
			t.Fatalf("spec resolve failed: %+v %v", specRes, err)
		}
		// Now the real final query arrives for the same turn — dialogue history must be EMPTY!
		realRes, err := eng.ResolveDecision(ctx, "почему небо голубое", RouteDecision{Route: "llm"})
		if err != nil || realRes.Answer == "" {
			t.Fatalf("real resolve failed: %+v %v", realRes, err)
		}
		if len(seenMsgs) != 2 {
			t.Fatalf("expected 2 calls, got %d", len(seenMsgs))
		}
		// Second call must have only [system, user], NOT the aborted speculative Q&A!
		if len(seenMsgs[1]) != 2 {
			t.Fatalf("aborted speculative run polluted dialogue history: %+v", seenMsgs[1])
		}
	})
}

type completerFunc func(context.Context, []llm.Message, bool) (string, error)

func (f completerFunc) Complete(ctx context.Context, msgs []llm.Message, structured bool) (string, error) {
	return f(ctx, msgs, structured)
}

func TestEarlyStreamCoalescesQueuedSentences(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
		up <- wire.Decode(b, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, nil)
	defer n.Close()

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id:      "coalesce-req",
		requestID: "app-coalesce",
		ctx:     pctx,
		cancel:  cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	// Enqueue 3 sentences rapidly while sentence 1 is still in flight.
	n.enqueueStreamSpeech(p, "Первое предложение.")
	n.enqueueStreamSpeech(p, "Второе предложение.")
	n.enqueueStreamSpeech(p, "Третье предложение.")

	var firstID string
	for {
		f := <-up
		if f.Kind() == "TtsGenerate" {
			firstID = f.Client.GetEvent().GetHeader().GetMessageId()
			if got := f.Client.GetEvent().GetTtsGenerate().GetText(); got != "Первое предложение." {
				t.Fatalf("first TTS = %q", got)
			}
			break
		}
	}

	// Complete first sentence TTS -> queued sentences 2+3 must coalesce into ONE TtsGenerate!
	feedSpeech(t, n, firstID, 77, false)
	for {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" {
				if got := f.Client.GetEvent().GetTtsGenerate().GetText(); got != "Второе предложение. Третье предложение." {
					t.Fatalf("coalesced TTS = %q, want %q", got, "Второе предложение. Третье предложение.")
				}
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatal("coalesced TtsGenerate not sent")
		}
	}
}

func TestSendNextTTSAfterFirstSendsWhenPromotedBeforeWake(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
		up <- wire.Decode(b, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, nil)
	defer n.Close()

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstSent := make(chan struct{})
	p := &nativeRequest{
		id:          "promote-race-req",
		requestID:   "app-promote-race",
		ctx:         pctx,
		cancel:      cancel,
		local:       true,
		streaming:   true,
		earlyStream: true,
		ttsID:       "tts-first",
		ttsInFlight: true,
		nextTTSID:   "tts-next",
		nextTTSText: "Второе предложение. Третье предложение.",
		firstTTSSent: firstSent,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.tts[p.ttsID] = p
	n.tts[p.nextTTSID] = p
	n.mu.Unlock()

	// Start sendNextTTSAfterFirst blocked on firstSent.
	n.wg.Go(func() {
		n.sendNextTTSAfterFirst(p, firstSent, "tts-next", "Второе предложение. Третье предложение.")
	})

	// Sentence 1 finishes BEFORE sendNextTTSAfterFirst wakes up, promoting nextTTSID -> ttsID.
	feedSpeech(t, n, "tts-first", 78, false)
	n.mu.Lock()
	gotActive, gotNext := p.ttsID, p.nextTTSID
	n.mu.Unlock()
	if gotActive != "tts-next" || gotNext != "" {
		t.Fatalf("expected promotion ttsID=tts-next nextTTSID=\"\", got ttsID=%q nextTTSID=%q", gotActive, gotNext)
	}

	// Now unblock sendNextTTSAfterFirst; it MUST still send TtsGenerate for the promoted ID.
	close(firstSent)
	for {
		select {
		case f := <-up:
			if f.Kind() == "TtsGenerate" {
				if id := f.Client.GetEvent().GetHeader().GetMessageId(); id != "tts-next" {
					t.Fatalf("TtsGenerate id = %q, want tts-next", id)
				}
				if got := f.Client.GetEvent().GetTtsGenerate().GetText(); got != "Второе предложение. Третье предложение." {
					t.Fatalf("TtsGenerate text = %q", got)
				}
				return
			}
		case <-time.After(1 * time.Second):
			t.Fatal("promoted lookahead TtsGenerate was dropped by sendNextTTSAfterFirst")
		}
	}
}

func TestSpeechTextRussianUnitDeclension(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"Цена 1 ₽", "Цена 1 рубль"},
		{"Цена 22 ₽", "Цена 22 рубля"},
		{"Цена 105 ₽", "Цена 105 рублей"},
		{"Температура 21 °C", "Температура 21 градус"},
		{"Температура 24 °C", "Температура 24 градуса"},
		{"Батарея 5000 мач", "Батарея 5000 миллиампер часов"},
		{"Частота 120 гц", "Частота 120 герц"},
	} {
		if got := speechText(tc.in); got != tc.want {
			t.Fatalf("speechText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOggChecksumLUTMatchesBinary(t *testing.T) {
	// Ensure LUT matches known RFC 3533 Ogg page checksum via speechFixture.
	page := speechFixture(42)
	end := 27 + int(page[26])
	for _, n := range page[27 : 27+int(page[26])] {
		end += int(n)
	}
	first := page[:end]
	if got, want := oggChecksum(first), binary.LittleEndian.Uint32(first[22:26]); got != want {
		t.Fatalf("oggChecksum=%08x, want %08x", got, want)
	}
}

func TestEarlyStreamLookaheadSplicesZeroGap(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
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
		id:      "lookahead-req",
		requestID: "app-lookahead",
		ctx:     pctx,
		cancel:  cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	// Start sentence 1.
	n.enqueueStreamSpeech(p, "Первое предложение.")
	var firstID string
	for {
		f := <-up
		if f.Kind() == "TtsGenerate" {
			firstID = f.Client.GetEvent().GetHeader().GetMessageId()
			break
		}
	}

	// Open sentence 1 TtsSpeak (stream 77) and feed its audio WITHOUT closing it yet.
	speak1 := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "s1", RefMessageId: firstID, StreamId: new(int64(77))},
		Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(speak1)); err != nil {
		t.Fatal(err)
	}
	audio1 := append(binary.BigEndian.AppendUint32(nil, 77), speechFixture(77)...)
	if err := n.Server(t.Context(), websocket.MessageBinary, audio1); err != nil {
		t.Fatal(err)
	}

	// While sentence 1 is STILL open, enqueue sentence 2 -> must launch parallel lookahead TtsGenerate immediately!
	n.enqueueStreamSpeech(p, "Второе предложение.")
	var secondID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" || f.Client.GetEvent().GetTtsGenerate().GetText() != "Второе предложение." {
			t.Fatalf("expected lookahead TtsGenerate for sentence 2, got %s %q", f.Kind(), f.Client.GetEvent().GetTtsGenerate().GetText())
		}
		secondID = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("lookahead TtsGenerate for sentence 2 was not dispatched while sentence 1 was in flight")
	}

	// Sentence 2 arrives completely while sentence 1 is still open (buffered in memory).
	feedSpeech(t, n, secondID, 78, false)
	if err := n.finishEarlyStream(p, "Первое предложение. Второе предложение.", "Первое предложение. Второе предложение.", ""); err != nil {
		t.Fatal(err)
	}

	// Now close sentence 1 -> lookahead sentence 2 must splice and close the single downstream stream 77 cleanly!
	close1 := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
		MessageId: firstID, StreamId: 77, Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(close1)); err != nil {
		t.Fatal(err)
	}

	var sawClose bool
	var audioFrames int
	for len(down) > 0 {
		f := <-down
		if f.Server == nil && len(f.Raw) > 4 && binary.BigEndian.Uint32(f.Raw[:4]) == 77 {
			audioFrames++
		}
		if f.Server != nil && f.Server.GetStreamControl() != nil && f.Server.GetStreamControl().GetClose() != nil {
			if f.Server.GetStreamControl().GetStreamId() != 77 {
				t.Fatalf("closed unexpected stream %d, want 77", f.Server.GetStreamControl().GetStreamId())
			}
			sawClose = true
		}
	}
	if !sawClose || audioFrames < 2 {
		t.Fatalf("expected spliced audio (>=2 frames) and clean close on stream 77, got audioFrames=%d sawClose=%v", audioFrames, sawClose)
	}
}

func TestSkipListenOnMusicRespectsQuestion(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"Привет! Чем помочь?", true},
		{"Рассказать подробнее? ", true},
		{"«Чем помочь?»", true},
		{"(Повторить?)", true},
		{"Небо голубое.", false},
		{"Готово!", false},
		{"", false},
	} {
		if got := endsWithQuestion(tc.text); got != tc.want {
			t.Fatalf("endsWithQuestion(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name       string
		answer     string
		wantListen bool
	}{
		{"statement_over_music", "Небо голубое из-за рассеяния света.", false},
		{"question_over_music", "Привет! Чем помочь?", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			down := make(chan wire.Frame, 16)
			n := NewNative(t.Context(), func(context.Context, websocket.MessageType, []byte) error { return nil }, func(_ context.Context, _ websocket.MessageType, b []byte) error {
				down <- wire.Decode(b, wire.ServerToClient)
				return nil
			}, nil)
			defer n.Close()
			n.ShouldListen = true
			n.SkipListenOnMusic = true

			pctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &nativeRequest{
				id:           "music-" + tc.name,
				requestID: "app-" + tc.name,
				ctx:          pctx,
				cancel:       cancel,
				musicPlaying: true,
				ttsID:        newID(),
			}
			if err := n.reply(p, Resolution{Route: "llm", Answer: tc.answer}); err != nil {
				t.Fatal(err)
			}
			for len(down) > 0 {
				f := <-down
				if r := f.Server.GetEvent().GetAliceResponse(); r != nil {
					if got := r.GetVoiceResponse().GetShouldListen(); got != tc.wantListen {
						t.Fatalf("%s: ShouldListen=%v, want %v", tc.name, got, tc.wantListen)
					}
					return
				}
			}
			t.Fatal("missing AliceResponse")
		})
	}
}

func TestEarlySpeech(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%v", cancel), func(t *testing.T) {
			const first = "Жил на свете маленький робот."
			const middle = "Однажды он решил полететь на далёкую планету."
			const last = "И у него получилось."
			const all = first + " " + middle + " " + last
			complete := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"commentary\"}}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Это служебный текст. Пропустить.\"}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"final_answer\"}}\n\n")
				fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", first+" Однажды ")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", "он решил полететь на далёкую планету. И ")
				w.(http.Flusher).Flush()
				select {
				case <-complete:
				case <-r.Context().Done():
					return
				}
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"у него получилось.\"}\n\n")
				fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q}]}]}}\n\n", all)
			}))
			t.Cleanup(srv.Close)
			e := &Engine{LLM: &llm.Client{API: "responses", BaseURL: srv.URL, Model: "test"}}
			cfg := DefaultRoutingConfig()
			cfg.Rules = nil
			cfg.DefaultRoute = "llm"
			if err := e.SetRouting(cfg); err != nil {
				t.Fatal(err)
			}
			n, up, down := soundSession(t, e)
			n.StreamingTTS = true
			if err := n.Client(t.Context(), websocket.MessageBinary, soundInput("story")); err != nil {
				t.Fatal(err)
			}
			synth := func(want string) string {
				t.Helper()
				f := nextSoundFrame(t, up)
				if got := f.Client.GetEvent().GetTtsGenerate().GetText(); got != want {
					t.Fatalf("%s got %q want %q", f.Kind(), got, want)
				}
				return f.Client.GetEvent().GetHeader().GetMessageId()
			}
			id := synth(first)
			n.mu.Lock()
			ctx := n.listenTurn.ctx
			n.mu.Unlock()
			if cancel {
				n.Close()
				close(release)
				if len(up) > 0 || len(e.dialogue().View(ctx).Messages) > 0 {
					t.Fatal("continued cancelled request")
				}
				return
			}
			packet := []byte{0xf8, 0x12, 0x34, 0x56}
			feedSpeech(t, n, id, 76, false, packet)
			audio, starts, final, closed := 0, 0, 0, 0
			drain := func() {
				for len(down) > 0 {
					f := <-down
					switch f.Kind() {
					case "TtsSpeak":
						starts++
					case "opaque":
						if bytes.Contains(f.Raw, packet) {
							audio++
						}
					case "StreamControl":
						closed++
					}
					if r := f.Server.GetEvent().GetDeferredAliceResponse(); r.GetIsLast() {
						final++
						if r.GetBaseResponse().GetText() != all {
							t.Fatalf("final text %q", r.GetBaseResponse().GetText())
						}
					}
				}
			}
			drain()
			if starts != 1 || audio != 1 || final != 0 || closed != 0 {
				t.Fatalf("early audio %d starts %d final %d closes %d", audio, starts, final, closed)
			}
			close(release)
			feedSpeech(t, n, synth(middle), 90, true, packet)
			drain()
			if starts != 1 || audio != 2 || final != 0 || closed != 0 {
				t.Fatalf("second audio %d starts %d final %d closes %d", audio, starts, final, closed)
			}
			close(complete)
			feedSpeech(t, n, synth(last), 91, true, packet)
			deadline := time.After(2 * time.Second)
			for final == 0 || closed == 0 {
				drain()
				if final > 0 && closed > 0 {
					break
				}
				select {
				case f := <-down:
					switch f.Kind() {
					case "TtsSpeak":
						starts++
					case "opaque":
						if bytes.Contains(f.Raw, packet) {
							audio++
						}
					case "StreamControl":
						closed++
					}
					if r := f.Server.GetEvent().GetDeferredAliceResponse(); r.GetIsLast() {
						final++
						if r.GetBaseResponse().GetText() != all {
							t.Fatalf("final text %q", r.GetBaseResponse().GetText())
						}
					}
				case <-deadline:
					t.Fatalf("timed out waiting for final+close: audio %d starts %d final %d closes %d", audio, starts, final, closed)
				}
			}
			drain()
			if starts != 1 || audio != 3 || final != 1 || closed != 1 {
				t.Fatalf("audio %d starts %d final %d closes %d", audio, starts, final, closed)
			}
			if h := e.dialogue().View(ctx).Messages; len(h) != 2 || h[1].Content != all {
				t.Fatalf("history=%+v", h)
			}
		})
	}
}
