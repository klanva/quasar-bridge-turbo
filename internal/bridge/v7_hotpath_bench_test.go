package bridge

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"
	application "github.com/skrashevich/quasar-go-genproto/proto/alice/library/client/protos"
	subscription "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common/subscription_state"
	device "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/common/device_state"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/skrashevich/quasar-bridge/internal/wire"
)

func BenchmarkSpeechTextPlainRussian(b *testing.B) {
	const sample = "Сегодня в Москве переменная облачность, без существенных осадков. Температура днём поднимется до комфортных значений."
	b.ReportAllocs()
	for b.Loop() {
		if out := speechText(sample); out == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkSpeechTextWithUnitsAndAbbrevs(b *testing.B) {
	const sample = "**Процессор** работает на частоте 2400 МГц, т.е. быстрее, а цена 1500 ₽ и батарея 5000 мАч и т.д. (Wi-Fi и Bluetooth)."
	b.ReportAllocs()
	for b.Loop() {
		if out := speechText(sample); out == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkTryFastPathMiss(b *testing.B) {
	now := time.Date(2026, 12, 27, 22, 30, 0, 0, time.UTC)
	const query = "Объясни пожалуйста простыми словами почему небо кажется синим днём"
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := tryFastPathAt(query, "Europe/Moscow", now, nil); ok {
			b.Fatal("unexpected match")
		}
	}
}

func BenchmarkShouldUsePerRequestTTSMarkupMiss(b *testing.B) {
	const query = "Объясни пожалуйста простыми словами почему небо кажется синим днём"
	b.ReportAllocs()
	for b.Loop() {
		if ShouldUsePerRequestTTSMarkup(query) {
			b.Fatal("unexpected match")
		}
	}
}

func BenchmarkRoutingPolicyMatchMiss(b *testing.B) {
	const query = "Объясни пожалуйста простыми словами почему небо кажется синим днём"
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := getBuiltInRouting().match(query, ""); ok {
			b.Fatal("unexpected match")
		}
	}
}

func BenchmarkTurboRoutingPolicyMatchMiss(b *testing.B) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = []RoutingRule{
		{Name: "speaker_playback", Route: "yandex", Match: RoutingMatch{Regex: TurboSpeakerPlaybackPattern}},
		{Name: "tts_whisper", Route: "yandex", Match: RoutingMatch{Regex: ttsNativeWhisperPattern}},
		{Name: "yandex_actions", Route: "yandex", Match: RoutingMatch{Regex: TurboYandexActionsPattern}},
		{Name: "yandex_now_playing", Route: "yandex", Match: RoutingMatch{Regex: TurboYandexNowPlayingPattern}},
		{Name: "yandex_weather_and_utils", Route: "yandex", Match: RoutingMatch{Regex: TurboYandexWeatherUtilsPattern}},
	}
	policy, err := CompileRouting(cfg)
	if err != nil {
		b.Fatal(err)
	}
	const query = "Объясни пожалуйста простыми словами почему небо кажется синим днём"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, ok := policy.match(query, ""); ok {
			b.Fatal("unexpected match")
		}
	}
}

func TestTurboRoutingPreFilterMatchesPositiveCases(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = []RoutingRule{
		{Name: "speaker_playback", Route: "yandex", Match: RoutingMatch{Regex: TurboSpeakerPlaybackPattern}},
		{Name: "yandex_actions", Route: "yandex", Match: RoutingMatch{Regex: TurboYandexActionsPattern}},
		{Name: "yandex_now_playing", Route: "yandex", Match: RoutingMatch{Regex: TurboYandexNowPlayingPattern}},
		{Name: "yandex_weather_and_utils", Route: "yandex", Match: RoutingMatch{Regex: TurboYandexWeatherUtilsPattern}},
	}
	policy, err := CompileRouting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		query string
		rule  string
	}{
		{"Алиса, поставь на паузу", "speaker_playback"},
		{"следующий трек", "speaker_playback"},
		{"помолчи", "speaker_playback"},
		{"включи свет", "yandex_actions"},
		{"орёл или решка", "yandex_actions"},
		{"орел или решка", "yandex_actions"},
		{"что сейчас играет", "yandex_now_playing"},
		{"кто поёт эту песню", "yandex_now_playing"},
		{"будет ли дождь сегодня", "yandex_weather_and_utils"},
		{"сколько градусов на улице", "yandex_weather_and_utils"},
		{"сколько сантиметров в дюйме", "yandex_weather_and_utils"},
		{"курс доллара", "yandex_weather_and_utils"},
	}
	for _, tc := range cases {
		d, ok := policy.match(tc.query, "")
		if !ok || d.Rule != tc.rule {
			t.Errorf("query %q: got (%+v, %v), want rule %q", tc.query, d, ok, tc.rule)
		}
	}
	if _, ok := policy.match("Объясни почему небо синее", ""); ok {
		t.Fatal("ordinary LLM query unexpectedly matched a Turbo Yandex rule")
	}
}

func BenchmarkNeedsWebSearchMiss(b *testing.B) {
	const query = "Объясни пожалуйста простыми словами почему небо кажется синим днём"
	b.ReportAllocs()
	for b.Loop() {
		if needsWebSearch(query) {
			b.Fatal("unexpected match")
		}
	}
}

func BenchmarkFormatPromptDateLine(b *testing.B) {
	now := time.Date(2026, 12, 27, 22, 30, 0, 0, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		if s := formatPromptDateLine("Europe/Moscow", now); s == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkNativeClientFrameVoiceInput(b *testing.B) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(prev)

	// Build a realistic ~16 KB VoiceInput with DeviceStateRaw + MegamindCookies padding.
	ds := &device.TDeviceState{
		DeviceId:                new("station-mini-2-bench"),
		DeviceSubscriptionState: &subscription.TSubscriptionState{Subscription: subscription.TSubscriptionState_yandex_subscription},
		AudioPlayer: &device.TDeviceState_TAudioPlayer{
			PlayerState: new(device.TDeviceState_TAudioPlayer_Idle),
			OffsetMs:    new(int32(0)),
		},
	}
	// Pad unknown field inside DeviceStateRaw to simulate realistic ~8 KB DeviceState.
	ds.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 999, protowire.BytesType), make([]byte, 8192)))
	dsRaw, err := proto.Marshal(ds)
	if err != nil {
		b.Fatal(err)
	}
	padding := string(make([]byte, 8192))
	req := &request.TAliceRequestProto{
		Header:      &request.TAliceRequestProto_THeader{RequestId: new("req-bench-1"), DialogId: new("dlg-1"), SequenceNumber: new(uint32(1))},
		Application: &application.TClientInfoProto{DeviceId: new("station-mini-2-bench"), DeviceModel: new("yandexmini_2")},
		Request: &request.TAliceRequestProto_TRequest{
			DeviceStateType: &request.TAliceRequestProto_TRequest_DeviceStateRaw{DeviceStateRaw: dsRaw},
			MegamindCookies: new(padding),
		},
	}
	msg := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "msg-0", StreamId: new(int64(1))},
		Event:  &client.TClientMessage_TEvent_VoiceInput{VoiceInput: req},
	}}}
	raw, err := (wire.Frame{Client: msg, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		b.Fatal(err)
	}
	decoded := wire.Decode(raw, wire.ClientToServer)

	noop := func(context.Context, websocket.MessageType, []byte) error { return nil }
	var subs SubscriptionMonitor
	ctx := b.Context()
	n := NewNative(ctx, noop, noop, nil)
	defer n.Close()
	sess := subs.NewSession(noop, noop, n).(frameSession)

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		id := "msg-" + strconv.Itoa(i)
		i++
		decoded.Client.GetEvent().GetHeader().MessageId = id
		if err := sess.ClientFrame(ctx, websocket.MessageBinary, raw, decoded); err != nil {
			b.Fatal(err)
		}
		// Prevent hitting the 128 pending-request cap while keeping realistic active map size.
		n.mu.Lock()
		if p := n.requests[id]; p != nil {
			if p.expires != nil {
				p.expires.Stop()
			}
			p.cancel()
			delete(n.requests, id)
			if p.requestID != "" && n.requestsByReqID[p.requestID] == p {
				delete(n.requestsByReqID, p.requestID)
			}
			if p.header != nil && p.header.StreamId != nil && n.micStreams[p.header.GetStreamId()] == p {
				delete(n.micStreams, p.header.GetStreamId())
			}
		}
		n.mu.Unlock()
	}
}

func BenchmarkNativeServerFrameOggAudio(b *testing.B) {
	var gen oggSpeech
	gen.serial = 42
	head := gen.page(append([]byte("OpusHead"), make([]byte, 11)...), 2, 0)
	tags := gen.page(append([]byte("OpusTags"), make([]byte, 16)...), 0, 0)
	opusPkt := make([]byte, 64)
	opusPkt[0] = 0xf8 // 20ms CELT, 1 frame
	page := gen.page(opusPkt, 0, 960)

	const streamID = uint32(4)
	inFrame := make([]byte, 4+len(page))
	binary.BigEndian.PutUint32(inFrame[:4], streamID)
	copy(inFrame[4:], page)

	noop := func(context.Context, websocket.MessageType, []byte) error { return nil }
	ctx := b.Context()
	n := NewNative(ctx, noop, noop, nil)
	defer n.Close()

	p := &nativeRequest{
		id:          "req-audio",
		ctx:         ctx,
		cancel:      func() {},
		streaming:   true,
		audioStream: streamID,
	}
	p.audio.next()
	if _, err := p.audio.feed(append(append([]byte{}, head...), tags...)); err != nil {
		b.Fatal(err)
	}
	n.streams[streamID] = p

	f := wire.Frame{Raw: inFrame}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := n.ServerFrame(ctx, websocket.MessageBinary, inFrame, f); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCollectWhisperAudio(b *testing.B) {
	noop := func(context.Context, websocket.MessageType, []byte) error { return nil }
	ctx := b.Context()
	n := NewNative(ctx, noop, noop, nil)
	defer n.Close()
	tuning := &RuntimeTuning{}
	tuning.AutoWhisper.Store(true)
	n.Tuning = tuning

	// Populate 15 completed/recent requests + 1 active mic request.
	for i := range 15 {
		id := "old-" + strconv.Itoa(i)
		n.requests[id] = &nativeRequest{
			id:             id,
			ctx:            ctx,
			cancel:         func() {},
			header:         &header.TEventHeader{StreamId: new(int64(i + 100))},
			audioInputDone: true,
		}
	}
	active := &nativeRequest{
		id:     "active-mic",
		ctx:    ctx,
		cancel: func() {},
		header: &header.TEventHeader{StreamId: new(int64(7))},
	}
	n.requests[active.id] = active
	n.micStreams[7] = active

	micFrame := make([]byte, 4+64)
	binary.BigEndian.PutUint32(micFrame[:4], 7)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		active.audioInput = active.audioInput[:0]
		active.audioInputBytes = 0
		active.whisperDone = nil
		n.collectWhisperAudio(micFrame)
	}
}
