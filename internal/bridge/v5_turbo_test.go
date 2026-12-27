package bridge

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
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
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_generate"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

func TestAnswerCacheHitTTLAndBypass(t *testing.T) {
	now := time.Date(2026, 12, 27, 22, 0, 0, 0, time.UTC)
	cache := NewAnswerCache(2)
	cache.nowFn = func() time.Time { return now }

	cache.Put("Что такое квантовая запутанность?", "Это взаимосвязь состояний частиц.")
	if got, ok := cache.Get("Алиса, что такое квантовая запутанность"); !ok || got != "Это взаимосвязь состояний частиц." {
		t.Fatalf("expected normalized cache hit, got (%q, %v)", got, ok)
	}

	// Creative/refresh queries must bypass cache.
	cache.Put("Расскажи анекдот", "Шутка")
	if _, ok := cache.Get("Расскажи анекдот"); ok {
		t.Fatal("creative query should bypass cache")
	}
	if _, ok := cache.Get("Обнови что такое квантовая запутанность"); ok {
		t.Fatal("refresh query should bypass cache")
	}

	// Live query gets 3m TTL; static query gets 60m TTL.
	cache.Put("Какая погода сегодня в Питере?", "Около нуля градусов.")
	now = now.Add(4 * time.Minute)
	if _, ok := cache.Get("Какая погода сегодня в Питере?"); ok {
		t.Fatal("live query should expire after 3 minutes")
	}
	if _, ok := cache.Get("что такое квантовая запутанность"); !ok {
		t.Fatal("static query should still be valid after 4 minutes")
	}

	// LRU capacity eviction.
	cache.Put("Вопрос 2", "Ответ 2")
	cache.Put("Вопрос 3", "Ответ 3")
	if _, ok := cache.Get("Вопрос 3"); !ok {
		t.Fatal("newest entry missing")
	}

	// Engine.Fallback uses AnswerCache on standalone queries and skips it when dialogue history exists.
	var calls atomic.Int32
	eng := &Engine{
		AnswerCache: NewAnswerCache(16),
		LLM: completionFunc(func(_ context.Context, _ []llm.Message, _ bool) (string, error) {
			calls.Add(1)
			return "Ответ от модели.", nil
		}),
	}
	if _, err := eng.Fallback(t.Context(), "Столица Франции"); err != nil {
		t.Fatal(err)
	}
	// Use fresh speaker scope to guarantee empty dialogue history -> must hit cache (0 extra LLM calls).
	eng2 := &Engine{
		AnswerCache: eng.AnswerCache,
		LLM:         eng.LLM,
	}
	res, err := eng2.Fallback(t.Context(), "столица франции?")
	if err != nil || res.Answer != "Ответ от модели." {
		t.Fatalf("cache fallback failed: res=%+v err=%v", res, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 LLM call with cache hit, got %d", calls.Load())
	}
}

func TestFastPathV5GoodbyesRandomUnitsAndYear(t *testing.T) {
	msk := time.FixedZone("MSK", 3*3600)
	now := time.Date(2026, time.December, 27, 22, 30, 0, 0, msk)

	if got, ok := tryFastPathAt("Спокойной ночи!", "Europe/Moscow", now, nil); !ok || !containsString(fastRepliesGoodnight, got) {
		t.Fatalf("goodnight => (%q, %v)", got, ok)
	}
	if got, ok := tryFastPathAt("До свидания", "Europe/Moscow", now, nil); !ok || !containsString(fastRepliesBye, got) {
		t.Fatalf("bye => (%q, %v)", got, ok)
	}
	if got, ok := tryFastPathAt("Подбрось монетку", "Europe/Moscow", now, nil); !ok || (got != "Выпал орёл." && got != "Выпала решка.") {
		t.Fatalf("coin => (%q, %v)", got, ok)
	}
	if got, ok := tryFastPathAt("Брось кубик", "Europe/Moscow", now, nil); !ok || !strings.HasPrefix(got, "Выпало ") {
		t.Fatalf("dice => (%q, %v)", got, ok)
	}
	if got, ok := tryFastPathAt("Случайное число от 5 до 5", "Europe/Moscow", now, nil); !ok || got != "Выпало число 5." {
		t.Fatalf("rand range => (%q, %v)", got, ok)
	}
	if got, ok := tryFastPathAt("Какой сейчас год?", "Europe/Moscow", now, nil); !ok || got != "Сейчас 2026 год." {
		t.Fatalf("year => (%q, %v)", got, ok)
	}
	if got, ok := tryFastPathAt("Сколько дней до Нового года?", "Europe/Moscow", now, nil); !ok || got != "До Нового года 5 дней." {
		t.Fatalf("days to NY => (%q, %v)", got, ok)
	}
	for _, tc := range []struct{ q, want string }{
		{"100 фаренгейт в цельсия", "Это примерно 37,78 градуса Цельсия."},
		{"0 цельсия в фаренгейты", "Это 32 градуса Фаренгейта."},
		{"10 дюймов в сантиметры", "Это примерно 25,4 сантиметра."},
		{"10 миль в километры", "Это примерно 16,09 километра."},
		{"2 килограмма в фунты", "Это примерно 4,41 фунта."},
	} {
		got, ok := tryFastPathAt(tc.q, "Europe/Moscow", now, nil)
		if !ok || got != tc.want {
			t.Errorf("%q => (%q, %v), want %q", tc.q, got, ok, tc.want)
		}
	}
}

func TestSpeculativeFastPathPreTTSZeroWaitDelivery(t *testing.T) {
	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	engine := &Engine{Timezone: "Europe/Moscow"}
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
		Header: &header.TEventHeader{MessageId: "spec-fp-req"},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-spec-fp")},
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

	partial := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-fp-1", RefMessageId: "spec-fp-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("который час")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial)); err != nil {
		t.Fatal(err)
	}
	<-down

	var preTTSID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" || !strings.HasPrefix(f.Client.GetEvent().GetTtsGenerate().GetText(), "Сейчас ") {
			t.Fatalf("expected fastpath pre-TTS TtsGenerate, got %s %q", f.Kind(), f.Client.GetEvent().GetTtsGenerate().GetText())
		}
		preTTSID = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("fastpath speculative pre-TTS did not launch before EndOfUtt")
	}

	feedSpeech(t, n, preTTSID, 92, false)
	if len(down) != 0 {
		t.Fatalf("fastpath pre-TTS leaked %d frames before EndOfUtt", len(down))
	}

	finalASR := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-fp-2", RefMessageId: "spec-fp-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(true),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Который час?")}},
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
			if f.Server == nil && len(f.Raw) > 4 && binary.BigEndian.Uint32(f.Raw[:4]) == 92 {
				sawAudio = true
			} else if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				sawSpeak = true
			} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for fastpath pre-TTS delivery: speak=%v audio=%v close=%v", sawSpeak, sawAudio, sawClose)
		}
	}
}

func TestProxyUpstreamClientTLSResumptionAndOnConnect(t *testing.T) {
	var connected atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, _, _ = c.Read(r.Context())
	}))
	defer upstream.Close()
	p := &Proxy{
		Upstream:  "ws" + strings.TrimPrefix(upstream.URL, "http") + "/uni.ws",
		OnConnect: func(context.Context) { connected.Add(1) },
	}
	hc := p.upstreamHTTPClient()
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.ClientSessionCache == nil || tr.ForceAttemptHTTP2 {
		t.Fatalf("upstream HTTP client missing TLS resumption or HTTP/1.1 tuning: %+v", tr)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()
	c, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/uni.ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.CloseNow()
	if connected.Load() != 1 {
		t.Fatalf("expected OnConnect called once, got %d", connected.Load())
	}
}

func BenchmarkWireFrameMarshal(b *testing.B) {
	msg := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "01234567-89ab-cdef-0123-456789abcdef"},
		Event: &client.TClientMessage_TEvent_TtsGenerate{TtsGenerate: &tts.TTtsGenerate{
			Text: new("Привет! Работаю на полной скорости."), Lang: new("ru-RU"), Format: new("audio/opus"),
		}},
	}}}
	frame := wire.Frame{Client: msg, Prefix: []byte("AAPI")}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := frame.Marshal(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOggFeedAndChecksum(b *testing.B) {
	var gen oggSpeech
	gen.serial = 42
	head := gen.page(append([]byte("OpusHead"), make([]byte, 11)...), 2, 0)
	tags := gen.page(append([]byte("OpusTags"), make([]byte, 16)...), 0, 0)
	frame := make([]byte, 64)
	frame[0] = 0xf8 // 20ms CELT, 1 frame
	var stream []byte
	stream = append(stream, head...)
	stream = append(stream, tags...)
	for i := range 20 {
		flags := byte(0)
		if i == 19 {
			flags = 4
		}
		stream = append(stream, gen.page(frame, flags, uint64((i+1)*960))...)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var o oggSpeech
		if _, err := o.feed(stream); err != nil {
			b.Fatal(err)
		}
		_ = o.finish()
	}
}

func BenchmarkTryFastPath(b *testing.B) {
	now := time.Date(2026, 12, 27, 22, 30, 0, 0, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := tryFastPathAt("Сколько будет 15 умножить на 24?", "Europe/Moscow", now, nil); !ok {
			b.Fatal("expected match")
		}
	}
}

func BenchmarkAnswerCacheGet(b *testing.B) {
	c := NewAnswerCache(64)
	c.Put("Что такое квантовая запутанность?", "Это взаимосвязь состояний частиц.")
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := c.Get("Алиса, что такое квантовая запутанность?"); !ok {
			b.Fatal("expected hit")
		}
	}
}
