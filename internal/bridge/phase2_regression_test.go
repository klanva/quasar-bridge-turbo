package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/sound"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

func TestHomeDevices_NonHomeTemperature(t *testing.T) {
	p := getBuiltInRouting()

	// Non-home temperature/humidity questions must NOT be hijacked by home_devices.
	for _, q := range []string{
		"Какая температура на солнце?",
		"Температура кипения воды",
		"Какая нормальная температура тела человека?",
		"Какая влажность в пустыне Сахара?",
		"Какая температура на улице?",
	} {
		if d := p.Preview(q, ""); d.Route == "home" || d.Rule == "home_devices" {
			t.Errorf("non-home query %q wrongly matched home_devices: %+v", q, d)
		}
	}

	// Genuine home device / indoor climate commands must still match home_devices.
	for _, q := range []string{
		"Установи температуру 22 градуса",
		"Проверь температуру",
		"Какая температура дома?",
		"Какая влажность в спальне?",
		"Прибавь температуру",
		"Выключи свет в гостиной",
	} {
		if d := p.Preview(q, ""); d.Route != "home" || d.Rule != "home_devices" {
			t.Errorf("home query %q failed to match home_devices: %+v", q, d)
		}
	}
}

func TestFastPathRunsBeforeNgramClassifier(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Classifier.Local = "builtin"
	cfg.Classifier.LocalFallback = "on_error"
	cfg.Classifier.OnError = "yandex"

	e := &Engine{
		Timezone: "Europe/Moscow",
		Tuning:   &RuntimeTuning{},
		LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
			t.Fatal("fastpath query must not invoke LLM or classifier")
			return "", nil
		}),
	}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{
		"привет как дела",
		"сколько будет 15 умножить на 17",
	} {
		if prev := e.PreviewRoute(t.Context(), q); prev.Route != "fastpath" || prev.Source != "fastpath" {
			t.Errorf("PreviewRoute(%q) = %+v, want fastpath", q, prev)
		}
		d := e.Decide(t.Context(), q)
		if d.Route != "fastpath" || d.Source != "fastpath" || !d.hasFastPath {
			t.Fatalf("Decide(%q) = %+v, want fastpath before n-gram", q, d)
		}
		res, err := e.ResolveDecision(t.Context(), q, d)
		if err != nil || !res.fastPath || res.Answer == "" {
			t.Fatalf("ResolveDecision(%q) = (%+v, %v)", q, res, err)
		}
	}
	if res, err := e.Resolve(t.Context(), "сколько будет 15 умножить на 17"); err != nil || res.Answer != "Будет 255." {
		t.Fatalf("math fastpath answer = (%q, %v), want Будет 255.", res.Answer, err)
	}

	// Per-request TTS markup must still route to LLM instead of fastpath.
	if d := e.Decide(t.Context(), "Ответь голосом Захара привет"); d.Route != "llm" || d.Rule != "tts_markup" {
		t.Fatalf("tts_markup query wrongly hit fastpath: %+v", d)
	}

	// Explicit user rule still takes priority over fastpath.
	cfg.Rules = append([]RoutingRule{{Name: "custom_hello", Route: "yandex", Match: RoutingMatch{ContainsAny: []string{"привет"}}}}, cfg.Rules...)
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	if d := e.Decide(t.Context(), "привет как дела"); d.Route != "yandex" || d.Rule != "custom_hello" {
		t.Fatalf("explicit user rule overridden by fastpath: %+v", d)
	}
}

func TestAutoReasoningSkippedWhenHostedWebSearchActive(t *testing.T) {
	var mu sync.Mutex
	var lastReq map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		lastReq = payload
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Готово."}]}]}`)
	}))
	defer srv.Close()

	client := &llm.Client{
		API:         "responses",
		BaseURL:     srv.URL,
		Model:       "gpt-5.4-mini",
		APIKey:      "test-key",
		HostedTools: []string{"web_search"},
		Efforts:     llm.LoadEffortCache(""),
	}

	// Case 1: smart_web_search=false -> web_search is attached, so AutoReasoning
	// must NOT attach reasoning.effort="none" (prevents API rejection & EffortCache poisoning).
	e := &Engine{
		LLM:            client,
		AutoReasoning:  true,
		SmartWebSearch: false,
	}
	if _, err := e.Fallback(t.Context(), "Сочини стих про космос"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	reqNoSmart := lastReq
	mu.Unlock()
	if reqNoSmart["tools"] == nil {
		t.Fatalf("expected hosted web_search tool when smart_web_search=false: %+v", reqNoSmart)
	}
	if reasoning, _ := reqNoSmart["reasoning"].(map[string]any); reasoning["effort"] != "low" {
		t.Fatalf("expected proactive reasoning effort=low alongside active web_search (never none/medium), got %+v", reqNoSmart["reasoning"])
	}

	// Case 2: smart_web_search=true on static simple prompt -> web_search stripped,
	// so AutoReasoning SHOULD attach fast reasoning.effort="none".
	e2 := &Engine{
		LLM:            client,
		AutoReasoning:  true,
		SmartWebSearch: true,
	}
	if _, err := e2.Fallback(t.Context(), "Сочини стих про космос"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	reqSmartStatic := lastReq
	mu.Unlock()
	if reqSmartStatic["tools"] != nil {
		t.Fatalf("expected web_search stripped on static prompt: %+v", reqSmartStatic)
	}
	reasoning, _ := reqSmartStatic["reasoning"].(map[string]any)
	if reasoning["effort"] != "none" {
		t.Fatalf("expected fast reasoning effort=none on static simple prompt, got %+v", reqSmartStatic["reasoning"])
	}
}

func TestStreamTTS_NoDoubleSpeakAndWebCitationsAndBold(t *testing.T) {
	t.Run("splitter_handles_citations_and_bold_without_aborting", func(t *testing.T) {
		var s sentenceSplitter
		var chunks []string
		for _, delta := range []string{
			"Курс доллара сегодня ",
			"**90 рублей** ",
			"[1]. ",
			"Подробнее на [РБК](https://rbc.ru). ",
			"Евро стоит 98 рублей.",
		} {
			chunks = append(chunks, s.Feed(delta)...)
		}
		rem, emitted, aborted := s.Flush()
		if aborted {
			t.Fatal("citations or bold markdown unexpectedly aborted streaming")
		}
		if emitted != 2 {
			t.Fatalf("emitted=%d want 2; chunks=%q rem=%q", emitted, chunks, rem)
		}
		wantChunks := []string{
			"Курс доллара сегодня **90 рублей** [1].",
			"Подробнее на [РБК](https://rbc.ru).",
		}
		if !slices.Equal(chunks, wantChunks) {
			t.Fatalf("chunks = %q, want %q", chunks, wantChunks)
		}
		if got := speechText(chunks[0]); got != "Курс доллара сегодня 90 рублей." {
			t.Fatalf("cleaned chunk 0 = %q", got)
		}
		if got := speechText(chunks[1]); got != "Подробнее на РБК." {
			t.Fatalf("cleaned chunk 1 = %q", got)
		}
		if rem != "Евро стоит 98 рублей." {
			t.Fatalf("rem = %q", rem)
		}
	})

	t.Run("cutSpokenPrefix_prevents_double_speak_on_normalized_prefix", func(t *testing.T) {
		up := make(chan wire.Frame, 16)
		down := make(chan wire.Frame, 16)
		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
			up <- wire.Decode(b, wire.ClientToServer)
			return nil
		}, func(_ context.Context, _ websocket.MessageType, b []byte) error {
			down <- decodeServerFrame(websocket.MessageBinary, b)
			return nil
		}, nil)
		defer n.Close()

		pctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		doneCh := make(chan struct{})
		close(doneCh)
		p := &nativeRequest{
			id:                "nodup-req",
			requestID:         "app-nodup",
			ctx:               pctx,
			cancel:            cancel,
			streaming:         true,
			progressAudioDone: doneCh,
			spokenPrefix:      "Это **важный** ответ [1].",
		}
		n.mu.Lock()
		n.requests[p.id] = p
		n.listenTurn = p
		n.mu.Unlock()

		// Final validated answer has stripped markdown/citation compared to spokenPrefix.
		res := Resolution{Route: "llm", Answer: "Это важный ответ. Второе предложение."}
		if err := n.reply(p, res); err != nil {
			t.Fatal(err)
		}
		var ttsText string
		for len(up) > 0 {
			f := <-up
			if f.Kind() == "TtsGenerate" {
				ttsText = f.Client.GetEvent().GetTtsGenerate().GetText()
			}
		}
		if ttsText != "Второе предложение." {
			t.Fatalf("double-speak or wrong remainder: TtsGenerate=%q, want %q", ttsText, "Второе предложение.")
		}
	})
}

func TestTurnCancelKeepsSharedWebsocketAlive(t *testing.T) {
	connCtx, connCancel := context.WithCancel(t.Context())
	defer connCancel()

	var mu sync.Mutex
	var downCount int
	var n *Native
	n = NewNative(connCtx, func(ctx context.Context, _ websocket.MessageType, _ []byte) error {
		if ctx != n.ctx {
			t.Errorf("n.up received non-connection context %p (want %p)", ctx, n.ctx)
		}
		return nil
	}, func(ctx context.Context, _ websocket.MessageType, _ []byte) error {
		if ctx != n.ctx {
			t.Errorf("n.down received non-connection context %p (want %p)", ctx, n.ctx)
		}
		mu.Lock()
		downCount++
		mu.Unlock()
		return nil
	}, nil)
	defer n.Close()

	// 1. voiceMessage with active per-turn ctx must write using connection ctx, not turn ctx.
	turnCtx, turnCancel := context.WithCancel(connCtx)
	ev := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "m1"},
	}}}
	if err := n.voiceMessage(turnCtx, ev); err != nil {
		t.Fatalf("voiceMessage active turn failed: %v", err)
	}

	// 2. pushSound with active per-turn ctx must write using connection ctx.
	if err := n.pushSound(turnCtx, sound.Request{URL: "https://example.org/a.mp3", StreamID: "s1"}); err != nil {
		t.Fatalf("pushSound active turn failed: %v", err)
	}

	// 3. pluginSpeech with active per-turn ctx must write using connection ctx.
	audioBytes := speechFixture(77)
	p := &nativeRequest{id: "ps-1", requestID: "app-ps-1", ctx: turnCtx, cancel: turnCancel, ttsID: "tts-ps-1"}
	n.mu.Lock()
	n.requests[p.id] = p
	n.tts[p.ttsID] = p
	n.listenTurn = p
	n.mu.Unlock()
	if sent, err := n.pluginSpeech(p, audioBytes); !sent || err != nil {
		t.Fatalf("pluginSpeech failed: sent=%v err=%v", sent, err)
	}

	// 4. Cancel turnCtx -> subsequent sends must fail with context.Canceled WITHOUT calling down/up or canceling connCtx!
	turnCancel()
	mu.Lock()
	before := downCount
	mu.Unlock()
	if err := n.voiceMessage(turnCtx, ev); !errors.Is(err, context.Canceled) {
		t.Fatalf("voiceMessage on canceled turn = %v, want context.Canceled", err)
	}
	if err := n.pushSound(turnCtx, sound.Request{URL: "https://example.org/a.mp3", StreamID: "s2"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pushSound on canceled turn = %v, want context.Canceled", err)
	}
	mu.Lock()
	after := downCount
	mu.Unlock()
	if after != before {
		t.Fatalf("canceled turn wrote %d frames to shared websocket", after-before)
	}
	if connCtx.Err() != nil {
		t.Fatal("turn cancellation closed shared connection context")
	}

	// 5. Next turn on the same Native connection succeeds cleanly.
	turn2Ctx, turn2Cancel := context.WithCancel(connCtx)
	defer turn2Cancel()
	if err := n.voiceMessage(turn2Ctx, ev); err != nil {
		t.Fatalf("next turn on shared websocket failed: %v", err)
	}
}

func TestLocalSpeechNoSpeechFlushesExpiredPreRollAndDecodesOutsideMu(t *testing.T) {
	audio, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}

	// Expired waitUntil (client never sent SpotterEnd, >750ms elapsed with speech buffered in preRoll):
	// NO_SPEECH must flush preRoll instead of losing the utterance.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &localSpeech{pcm: make(chan []byte, 4), cancel: cancel, waitUntil: time.Now().Add(time.Minute)}
	n := &Native{voiceStreams: map[uint32]*localSpeech{1: s}}
	// Feed audio while inside preRoll window.
	s.push(audio, false)
	if len(s.pcm) != 0 || len(s.preRoll) == 0 {
		t.Fatalf("expected audio held in preRoll before waitUntil: pcm=%d preRoll=%d", len(s.pcm), len(s.preRoll))
	}
	// Simulate waitUntil having elapsed before NO_SPEECH arrives (no further audio packets arrived).
	s.mu.Lock()
	s.waitUntil = time.Now().Add(-time.Second)
	s.mu.Unlock()

	sc := &stream.TStreamControl{StreamId: 1, Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{Reason: stream.TStreamControl_TActionClose_NO_SPEECH}}}
	f := wire.Frame{Client: &client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: sc}}}
	if handled, err := n.voiceControl(ctx, f); !handled || err != nil {
		t.Fatalf("voiceControl close failed: handled=%v err=%v", handled, err)
	}
	if ctx.Err() != nil {
		t.Fatalf("expired preRoll on NO_SPEECH was wrongly aborted: problem=%q", s.problem)
	}
	if len(s.pcm) == 0 {
		t.Fatal("expired preRoll audio was not flushed on NO_SPEECH")
	}

	// Verify inputBytes decodes Opus without blocking Native.mu (concurrent Native.mu access).
	s2 := &localSpeech{pcm: make(chan []byte, 8), cancel: func() {}}
	n2 := &Native{voiceStreams: map[uint32]*localSpeech{2: s2}}
	pkt := frameAudio(2, audio)
	known, cloud := n2.inputBytes(pkt)
	if !known || cloud || len(s2.pcm) == 0 {
		t.Fatalf("inputBytes decode failed: known=%v cloud=%v pcm=%d", known, cloud, len(s2.pcm))
	}
}

func TestClassifierKeyYoFoldingAndZeroAllocLRU(t *testing.T) {
	if classifierKey("m", "Ёлка и ёжик!") != classifierKey("m", "  елка   и ежик... ") {
		t.Fatal("classifierKey did not normalize ё->е, case, whitespace, and trailing punctuation")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = classifierKey("gpt-5.4-mini", "  Какая сегодня погода в Москве?! ")
	}); allocs != 0 {
		t.Errorf("classifierKey allocs/op = %.1f, want 0", allocs)
	}

	c := newRouteCache(&ClassifierCacheConfig{Enabled: true, MaxEntries: 4, TTLSeconds: 10})
	now := time.Now()
	keys := make([]routeKey, 6)
	for i := range keys {
		keys[i] = classifierKey("m", string(rune('а'+i))+" вопрос")
	}
	for i := range 4 {
		c.put(keys[i], "llm", 0.9, now)
	}
	// Steady-state evicting put and get must not allocate.
	if allocs := testing.AllocsPerRun(100, func() {
		c.put(keys[4], "yandex", 0.95, now)
		_ = c.get(keys[4], now)
		c.put(keys[5], "llm", 0.91, now)
	}); allocs != 0 {
		t.Errorf("routeCache put/evict/get allocs/op = %.1f, want 0", allocs)
	}

	// Expired tail entries are swept before evicting live entries.
	c2 := newRouteCache(&ClassifierCacheConfig{Enabled: true, MaxEntries: 2, TTLSeconds: 10})
	c2.put(keys[0], "llm", 0, now)
	c2.put(keys[1], "yandex", 0, now.Add(5*time.Second))
	c2.put(keys[2], "llm", 0, now.Add(11*time.Second)) // keys[0] expired, keys[1] still live
	if c2.get(keys[1], now.Add(11*time.Second)).route != "yandex" {
		t.Fatal("live entry evicted instead of expired tail")
	}
	if c2.get(keys[2], now.Add(11*time.Second)).route != "llm" {
		t.Fatal("new entry missing after sweeping expired tail")
	}
}

func TestProxyCustomHTTPClientAndVoicePolicyPrepare(t *testing.T) {
	custom := &http.Client{Timeout: 12 * time.Second}
	p := &Proxy{HTTPClient: custom}
	if p.upstreamHTTPClient() != custom {
		t.Fatal("Proxy.upstreamHTTPClient did not return custom HTTPClient")
	}

	vp := (VoicePolicy{
		Mode:     VoiceCloud,
		Language: "ru",
		Rules:    []VoiceRule{{Word: "lab", Mode: VoiceText, Language: "ru"}},
	}).Prepare()
	if !vp.privateInput() || vp.Offline() {
		t.Fatalf("prepared VoicePolicy flags mismatch: private=%v offline=%v", vp.privateInput(), vp.Offline())
	}
	if got := vp.selectInput(stationWakewordTag("lab"), ""); got.Mode != VoiceText {
		t.Fatalf("prepared selectInput missed precomputed tag: %+v", got)
	}
	// Caller mutating Mode after Prepare must not read stale cached flag.
	vp.Mode = VoiceOffline
	if vp.Offline() {
		// Rules still contain VoiceText, so Offline() must be false.
		t.Fatal("mutated VoicePolicy returned stale Offline=true")
	}
	vp.Rules = nil
	if !vp.Offline() {
		t.Fatal("mutated VoicePolicy with empty Rules returned stale Offline=false")
	}
}

func TestMediaVolumeHintZeroAlloc(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() {
		if got := mediaVolumeAction("Какая сегодня погода в Москве?"); got != "" {
			t.Fatalf("unexpected volume action: %q", got)
		}
	}); allocs != 0 {
		t.Errorf("mediaVolumeAction non-volume allocs/op = %.1f, want 0", allocs)
	}
	for phrase, want := range map[string]string{
		"Громче":             "volume_up",
		"Алиса, сделай тише": "volume_down",
		"Громкость на 50%":   "volume:50",
		"Поставь громкость 7": "volume:70",
	} {
		if got := mediaVolumeAction(phrase); got != want {
			t.Errorf("mediaVolumeAction(%q) = %q, want %q", phrase, got, want)
		}
	}
}

func TestMetricsStorePromptCacheTotals(t *testing.T) {
	ms := NewMetricsStore(10)
	ms.Record(TurnMetric{Route: "llm", InputTokens: 1000, CachedTokens: 800, CacheWriteTokens: 200, TotalMS: 400})
	ms.Record(TurnMetric{Route: "llm", InputTokens: 500, CachedTokens: 100, CacheWriteTokens: 50, TotalMS: 300})
	ms.Record(TurnMetric{Route: "yandex", TotalMS: 100})

	snap := ms.Snapshot()
	if got := snap["input_tokens_total"].(int); got != 1500 {
		t.Fatalf("input_tokens_total = %d, want 1500", got)
	}
	if got := snap["cached_tokens_total"].(int); got != 900 {
		t.Fatalf("cached_tokens_total = %d, want 900", got)
	}
	if got := snap["cache_write_tokens_total"].(int); got != 250 {
		t.Fatalf("cache_write_tokens_total = %d, want 250", got)
	}
	if got := snap["cache_hit_pct"].(int); got != 60 {
		t.Fatalf("cache_hit_pct = %d, want 60", got)
	}

	// Verify recordTurnMetric plumbs InputTokens and CacheWriteTokens from ResponseTelemetry.
	n := NewNative(t.Context(), nil, nil, nil)
	defer n.Close()
	n.Metrics = NewMetricsStore(4)
	p := &nativeRequest{}
	p.setTelemetry(llm.ResponseTelemetry{InputTokens: 640, CachedTokens: 480, CacheWriteTokens: 160})
	n.recordTurnMetric(p, "llm", "тест", true, false, 5, time.Now().Add(-100*time.Millisecond), time.Now(), time.Now())
	nsnap := n.Metrics.Snapshot()
	if nsnap["input_tokens_total"].(int) != 640 || nsnap["cached_tokens_total"].(int) != 480 || nsnap["cache_write_tokens_total"].(int) != 160 || nsnap["cache_hit_pct"].(int) != 75 {
		t.Fatalf("recordTurnMetric telemetry mismatch: %+v", nsnap)
	}

	// Nil MetricsStore returns zero totals safely.
	var nilStore *MetricsStore
	zeroSnap := nilStore.Snapshot()
	if zeroSnap["cache_hit_pct"].(int) != 0 || zeroSnap["input_tokens_total"].(int) != 0 {
		t.Fatalf("nil MetricsStore snapshot = %+v", zeroSnap)
	}
}
