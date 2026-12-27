package main

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTuneQuasarConfigEQAndDebloat(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "quasar.cfg")
	stock := `{
  "aliced": {
    "uniProxyUrl": "ws://127.0.0.1:8443/uni.ws",
    "voiceDialogSettings": {
      "onlineSpotterValidationDisabledTypes": ["noise-detection", "vad"]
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
		!strings.Contains(string(raw), `"uniProxyUrl": "ws://127.0.0.1:8443/uni.ws"`) {
		t.Fatalf("debloat missing expected fields: %s", raw)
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
	if cfg.DialogueContext.TTLSeconds != 120 || len(cfg.Routing.Rules) != 7 || !strings.Contains(cfg.LLMSystemPrompt, "Город по умолчанию — Москва.") {
		t.Fatalf("turbo defaults not applied: ttl=%d rules=%d prompt=%q", cfg.DialogueContext.TTLSeconds, len(cfg.Routing.Rules), cfg.LLMSystemPrompt)
	}
}
