package main

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/journal"
)

func TestTuneQuasarConfigEQAndDebloat(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "quasar.cfg")
	stock := `{
  "aliced": {
    "uniProxyUrl": "ws://127.0.0.1:8443/uni.ws",
    "voiceDialogSettings": {
      "onlineSpotterValidationDisabledTypes": ["noise-detection", "vad"]
    },
    "spotterModels": {
      "activation/alisa": {"crc": "deadbeef"}
    },
    "fallbackModels": {
      "spotter": {
        "activation/alisa": {"crc": "00000000"}
      }
    }
  },
  "audioclient": {
    "controller": {
      "playbackParams": {
        "common": {
          "gstProperties": {
            "VOLUME_EQUALIZER": "volume name=equalizer-preamp ! equalizer-nbands name=equalizer"
          }
        }
      }
    }
  },
  "patterns": {"LOGS": "${DATA}/daemons_logs"},
  "maind": {"Logging": {"level": "info"}, "Minidump": {"enabled": true}},
  "bio_capability": {"enabled": true},
  "smart_volume": {"enabled": true},
  "audiod": {"brokenMicDetector": {"enabled": true}},
  "audiosender": {"dumpingChannels": ["raw_mic_0", "vqe_0"]},
  "iot": {"providers": {"Matter": true, "WiFi": true}},
  "matter": {"ota": {"enabled": true}},
  "teleme3d": {"persistentBatcher": {"enabled": true}},
  "fluent-bitd": {"enabled": true},
  "monitord": {"enabled": true},
  "traffic_monitor": {"enabled": true},
  "leds": {"oknix": {"volumeAnimation": {"useGradientPattern": false}}},
  "custom_firmware_flag": 42
}`
	if err := os.WriteFile(cfgPath, []byte(stock), 0644); err != nil {
		t.Fatal(err)
	}

	if err := runTuneAction("eq", cfgPath, "", "", ""); err != nil {
		t.Fatalf("eq patch failed: %v", err)
	}
	raw, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), "equalizer-10bands") || !strings.Contains(string(raw), `"custom_firmware_flag": 42`) {
		t.Fatalf("unexpected eq output: %s", raw)
	}

	if err := runTuneAction("debloat", cfgPath, "", "", ""); err != nil {
		t.Fatalf("debloat patch failed: %v", err)
	}
	var parsed map[string]any
	raw, _ = os.ReadFile(cfgPath)
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid json after debloat: %v", err)
	}
	if !strings.Contains(string(raw), `"${TMP}/daemons_logs"`) ||
		!strings.Contains(string(raw), `"level": "warn"`) ||
		!strings.Contains(string(raw), `"activation"`) ||
		!strings.Contains(string(raw), `"useGradientPattern": true`) ||
		!strings.Contains(string(raw), `"vinsRequestTimeout": 60000`) ||
		!strings.Contains(string(raw), `"uniProxyUrl": "ws://127.0.0.1:8443/uni.ws"`) ||
		strings.Contains(string(raw), `"00000000"`) {
		t.Fatalf("debloat missing expected fields: %s", raw)
	}
	for _, daemon := range []string{"fluent-bitd", "monitord", "traffic_monitor"} {
		sec, _ := parsed[daemon].(map[string]any)
		if sec["enabled"] != false {
			t.Fatalf("%s not disabled: %v", daemon, sec)
		}
	}

	if err := runTuneAction("eq-stock", cfgPath, "", "", ""); err != nil {
		t.Fatalf("eq-stock rollback failed: %v", err)
	}
	raw, _ = os.ReadFile(cfgPath)
	if strings.Contains(string(raw), "equalizer-10bands") || !strings.Contains(string(raw), stockMini2Equalizer) {
		t.Fatalf("eq-stock did not restore stock pipeline: %s", raw)
	}
}

func TestTuneLaunchNoTelemetry(t *testing.T) {
	dir := t.TempDir()
	launchPath := filepath.Join(dir, "launch.json")
	stock := `{"nodes":[{"name":"main","tasks":[{"name":"telemetry","path":"/system/vendor/quasar/maind","arg":["--telemetry"]},{"name":"mediad","path":"/system/vendor/quasar/maind","arg":["--mediad"]},{"name":"maind","path":"/system/vendor/quasar/maind","arg":["--platformd"]}]}]}`
	if err := os.WriteFile(launchPath, []byte(stock), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runTuneAction("launch-no-telemetry", "", launchPath, "", ""); err != nil {
		t.Fatalf("launch patch failed: %v", err)
	}
	raw, _ := os.ReadFile(launchPath)
	if strings.Contains(string(raw), `"telemetry"`) || !strings.Contains(string(raw), `/bin/sleep 1.4`) || !strings.Contains(string(raw), `"priority": -5`) {
		t.Fatalf("unexpected launch.json: %s", raw)
	}
}

func TestTuneBridgeConfigPreservesUserModelAndCredentials(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	stock := `{
  "listen": "127.0.0.1:8443",
  "mode": "hybrid",
  "llm_api": "chatgpt",
  "llm_model": "gpt-5-mini",
  "llm_chatgpt_auth_file": "/data/opt/quasar-bridge/chatgpt-auth.json",
  "allowed_ips": ["127.0.0.1", "::1"]
}`
	if err := os.WriteFile(cfgPath, []byte(stock), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runTuneAction("bridge-config", "", "", cfgPath, "Москва"); err != nil {
		t.Fatalf("bridge-config patch failed: %v", err)
	}
	cfg, err := readConfig(cfgPath)
	if err != nil {
		t.Fatalf("patched bridge config rejected by readConfig: %v", err)
	}
	if cfg.LLMModel != "gpt-5-mini" {
		t.Fatalf("user model overwritten: got %q, want gpt-5-mini", cfg.LLMModel)
	}
	if !cfg.DialogueContext.Enabled ||
		cfg.DialogueContext.TTLSeconds != 3600 ||
		cfg.DialogueContext.MaxTurns != 40 ||
		cfg.DialogueContext.MaxChars != 16384 ||
		!cfg.LLMPromptCache ||
		!cfg.StreamingTTS ||
		cfg.ListenAfterReply ||
		len(cfg.Routing.Rules) != 7 ||
		!strings.Contains(cfg.LLMSystemPrompt, "Город по умолчанию — Москва.") {
		t.Fatalf("turbo defaults not applied: enabled=%v ttl=%d max_turns=%d max_chars=%d prompt_cache=%v streaming_tts=%v listen_after_reply=%v rules=%d prompt=%q",
			cfg.DialogueContext.Enabled, cfg.DialogueContext.TTLSeconds, cfg.DialogueContext.MaxTurns, cfg.DialogueContext.MaxChars, cfg.LLMPromptCache, cfg.StreamingTTS, cfg.ListenAfterReply, len(cfg.Routing.Rules), cfg.LLMSystemPrompt)
	}
}

func TestHydrateDialogueFromJournal(t *testing.T) {
	ctx := context.Background()
	speaker1Ctx := dialogue.WithSpeaker(ctx, "device:speaker-1")
	speaker1Key := dialogue.SpeakerKey(speaker1Ctx)

	now := time.Now().UTC()
	freshTaggedAt := now.Add(-2 * time.Minute)
	freshLegacyAt := now.Add(-1 * time.Minute)
	expiredAt := now.Add(-2 * time.Hour)

	events := []journal.Event{
		// Expired turn (older than TTLSeconds=3600)
		{Time: expiredAt, Request: "req-expired", Event: "request", Speaker: speaker1Key, Text: "старый вопрос"},
		{Time: expiredAt, Request: "req-expired", Event: "route", Route: "llm", Speaker: speaker1Key},
		{Time: expiredAt, Request: "req-expired", Event: "response", Route: "llm", Speaker: speaker1Key, Text: "старый ответ", Delivered: true},

		// Fresh tagged turn
		{Time: freshTaggedAt, Request: "req-tagged", Event: "request", Speaker: speaker1Key, Text: "какая столица Японии"},
		{Time: freshTaggedAt, Request: "req-tagged", Event: "route", Route: "llm", Speaker: speaker1Key},
		{Time: freshTaggedAt, Request: "req-tagged", Event: "response", Route: "llm", Speaker: speaker1Key, Text: "Токио.", Delivered: true},

		// Fresh legacy untagged turn (speaker == "")
		{Time: freshLegacyAt, Request: "req-legacy", Event: "request", Text: "напомни рецепт блинов"},
		{Time: freshLegacyAt, Request: "req-legacy", Event: "route", Route: "llm"},
		{Time: freshLegacyAt, Request: "req-legacy", Event: "response", Route: "llm", Text: "Молоко, яйца и мука.", Delivered: true},
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "conversations.jsonl")
	var b strings.Builder
	for _, ev := range events {
		line, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(logPath, []byte(b.String()), 0600); err != nil {
		t.Fatalf("write journal: %v", err)
	}

	dlgCfg := dialogue.Config{Enabled: true, TTLSeconds: 3600, MaxTurns: 40, MaxChars: 16384}
	logCfg := journal.Config{Enabled: true, Path: logPath, MaxSizeMB: 10, MaxBackups: 3, MaxTextChars: 16000}
	store := dialogue.New(dlgCfg)

	got := hydrateDialogueFromJournal(store, logCfg, dlgCfg)
	if got != 2 {
		t.Fatalf("hydrateDialogueFromJournal returned %d, want 2", got)
	}

	v1 := store.View(speaker1Ctx)
	if len(v1.Messages) != 2 || v1.Messages[0].Content != "какая столица Японии" || v1.Messages[1].Content != "Токио." {
		t.Fatalf("speaker-1 view = %+v, want tagged turn", v1.Messages)
	}

	vLegacy := store.View(dialogue.WithSpeaker(ctx, "device:legacy-speaker"))
	if len(vLegacy.Messages) != 2 || vLegacy.Messages[0].Content != "напомни рецепт блинов" || vLegacy.Messages[1].Content != "Молоко, яйца и мука." {
		t.Fatalf("legacy-speaker view = %+v, want legacy turn", vLegacy.Messages)
	}

	vOther := store.View(dialogue.WithSpeaker(ctx, "device:other"))
	if len(vOther.Messages) != 0 {
		t.Fatalf("other speaker view = %+v, want empty", vOther.Messages)
	}

	// Guard conditions: nil store, disabled dialogue/log, unreadable path must return 0 safely.
	if n := hydrateDialogueFromJournal(nil, logCfg, dlgCfg); n != 0 {
		t.Fatalf("nil store returned %d, want 0", n)
	}
	if n := hydrateDialogueFromJournal(dialogue.New(dlgCfg), journal.Config{Enabled: false, Path: logPath}, dlgCfg); n != 0 {
		t.Fatalf("disabled log returned %d, want 0", n)
	}
	if n := hydrateDialogueFromJournal(dialogue.New(dlgCfg), logCfg, dialogue.Config{Enabled: false, TTLSeconds: 3600, MaxTurns: 40, MaxChars: 16384}); n != 0 {
		t.Fatalf("disabled dialogue returned %d, want 0", n)
	}
	if n := hydrateDialogueFromJournal(dialogue.New(dlgCfg), journal.Config{Enabled: true, Path: dir}, dlgCfg); n != 0 {
		t.Fatalf("directory path returned %d, want 0", n)
	}
}

func TestTuneTurboRoutingDialogueRecall(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	stock := `{
  "listen": "127.0.0.1:8443",
  "mode": "hybrid",
  "llm_api": "chatgpt",
  "llm_model": "gpt-5-mini",
  "llm_chatgpt_auth_file": "/data/opt/quasar-bridge/chatgpt-auth.json",
  "allowed_ips": ["127.0.0.1", "::1"]
}`
	if err := os.WriteFile(cfgPath, []byte(stock), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runTuneAction("bridge-config", "", "", cfgPath, "Москва"); err != nil {
		t.Fatalf("bridge-config patch failed: %v", err)
	}
	cfg, err := readConfig(cfgPath)
	if err != nil {
		t.Fatalf("readConfig failed: %v", err)
	}
	eng := &bridge.Engine{}
	if err := eng.SetRouting(cfg.Routing); err != nil {
		t.Fatalf("SetRouting failed: %v", err)
	}

	cases := []struct {
		query string
		want  string
	}{
		{"Алиса напомни что я у тебя спрашивал", "llm"},
		{"Напомни о чём мы говорили", "llm"},
		{"Про что мы общались", "llm"},
		{"Что ты ответила в тот раз", "llm"},
		{"Напомни про что мы общались", "llm"},
		{"Что я спрашивал в прошлый раз", "llm"},
		{"Напомни купить хлеб в 7 вечера", "yandex"},
	}
	for _, tc := range cases {
		dec := eng.Decide(context.Background(), tc.query)
		if dec.Route != tc.want {
			t.Errorf("Decide(%q) = route %q (rule=%q source=%q), want %q", tc.query, dec.Route, dec.Rule, dec.Source, tc.want)
		}
	}
}
