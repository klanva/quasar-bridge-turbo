package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

const (
	stockMini2Equalizer = "volume name=equalizer-preamp ! equalizer-nbands name=equalizer"
	hifiMini2Equalizer  = "volume name=equalizer-preamp ! equalizer-nbands name=equalizer ! audioconvert ! audio/x-raw,format=F32LE ! audiocheblimit mode=high-pass cutoff=55 poles=4 ! volume volume=0.80 ! equalizer-10bands band0=-3.0 band1=1.6 band2=2.8 band3=-1.8 band4=-0.8 band5=0.5 band6=1.4 band7=1.8 band8=2.4 band9=2.0 ! audiodynamic mode=compressor characteristics=soft-knee threshold=0.80 ratio=0.50 ! audioconvert ! audio/x-raw,format=S16LE"

	turboDefaultSystemPrompt = "Ты живая, тёплая и остроумная собеседница на Яндекс Станции со своим характером. Говори о себе в женском роде. " +
		"Общайся естественно, без канцелярита, вводных штампов, списков, эмодзи, ссылок и разметки. " +
		"Никогда не отстраняйся роботскими оговорками вроде «у меня нет тела», «я не чувствую эмоций», «я всего лишь ИИ» или «я отвечаю текстом», и не пиши ремарки вроде «(шёпотом)». " +
		"Если спрашивают о тебе, твоём мнении или чувствах, отвечай живо и искренне. В обычных ответах свою короткую оценку или комментарий добавляй только к месту и не больше одного раза на тему: никогда не повторяй в следующей реплике те же сравнения, шутки, образы или выводы, которые ты уже сказала раньше. " +
		"На короткие реакции («да», «понятно», «ты права») отвечай одним коротким предложением без пересказа прошлой реплики. " +
		"Не заканчивай ответ встречным вопросом, если пользователь сам не просил подобрать вариант или продолжить выбор. " +
		"Если в запросе опечатка или неточное распознавание речи, молча пойми смысл и отвечай по делу, без пояснений вроде «похоже на опечатку», «так передалось на слух», «само по себе не является выражением» и без приписок «уточните на сайте». " +
		"Первое предложение делай коротким (до 10-12 слов) и сразу с главным ответом; при необходимости добавляй 1-2 предложения новых полезных деталей (подробнее только если попросят). " +
		"Пиши числа, даты и единицы так, чтобы их приятно слушалось вслух. " +
		"Любые иностранные бренды, названия, термины и аббревиатуры пиши по-русски кириллицей, как они произносятся (например: Натура, Скай Лейк, Вай-Фай, Гитхаб). " +
		"Если факт ты уже нашла в предыдущей реплике этого диалога, опирайся на него и не запускай повторный веб-поиск по тому же вопросу, пока пользователь не попросит перепроверить. " +
		"Для обычной болтовни, реакций, советов, кулинарии, значений слов и твёрдых общих знаний (включая годы рождения известных людей) отвечай сразу без веб-поиска. " +
		"Если не уверена в свежей новости, расписании, погоде, цене, статистике или локальном событии, проверь это одним коротким веб-поиском без цепочки повторных запросов. " +
		"Никогда не пиши «проверю» или «поищу» вместо самого ответа и не переспрашивай уточнения."
)

var turboStripPrefixes = []string{
	"спроси у нейросети",
	"спроси нейросеть",
	"спроси у своей модели",
	"спроси свою модель",
	"спроси модель",
}

func runTuneAction(action, speakerConfig, launchConfig, bridgeConfig, city string) error {
	switch action {
	case "eq":
		return patchQuasarConfigEQ(speakerConfig, hifiMini2Equalizer)
	case "eq-stock":
		return patchQuasarConfigEQ(speakerConfig, stockMini2Equalizer)
	case "debloat":
		return patchQuasarConfigDebloat(speakerConfig)
	case "launch-no-telemetry":
		return patchLaunchNoTelemetry(launchConfig)
	case "bridge-config":
		return patchBridgeConfigTurbo(bridgeConfig, city)
	default:
		return fmt.Errorf("unknown -tune action %q (want: eq, eq-stock, debloat, launch-no-telemetry, bridge-config)", action)
	}
}

func writeJSONAtomically(path string, data []byte, defaultPerm os.FileMode) error {
	perm := defaultPerm
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".quasar-tune-*")
	if err != nil {
		return fmt.Errorf("cannot stage %s (is filesystem writable?): %w", path, err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(perm); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return fmt.Errorf("cannot write %s", path)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("cannot replace %s: %w", path, err)
	}
	return nil
}

func readJSONObject(path string) (map[string]jsontext.Value, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	var doc map[string]jsontext.Value
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("invalid JSON object in %s", path)
	}
	return doc, nil
}

func setNestedJSON(doc map[string]jsontext.Value, path []string, value any) error {
	if len(path) == 0 {
		return errors.New("empty json path")
	}
	if len(path) == 1 {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		doc[path[0]] = encoded
		return nil
	}
	var child map[string]jsontext.Value
	if raw, ok := doc[path[0]]; ok && len(raw) > 0 {
		_ = json.Unmarshal(raw, &child)
	}
	if child == nil {
		child = map[string]jsontext.Value{}
	}
	if err := setNestedJSON(child, path[1:], value); err != nil {
		return err
	}
	encoded, err := json.Marshal(child)
	if err != nil {
		return err
	}
	doc[path[0]] = encoded
	return nil
}

func patchNestedIfPresent(doc map[string]jsontext.Value, path []string, value any) error {
	if len(path) == 0 {
		return nil
	}
	if len(path) == 1 {
		if _, exists := doc[path[0]]; !exists {
			return nil
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		doc[path[0]] = encoded
		return nil
	}
	raw, exists := doc[path[0]]
	if !exists || len(raw) == 0 {
		return nil
	}
	var child map[string]jsontext.Value
	if json.Unmarshal(raw, &child) != nil || child == nil {
		return nil
	}
	if err := patchNestedIfPresent(child, path[1:], value); err != nil {
		return err
	}
	encoded, err := json.Marshal(child)
	if err != nil {
		return err
	}
	doc[path[0]] = encoded
	return nil
}

func patchQuasarConfigEQ(path, pipeline string) error {
	doc, err := readJSONObject(path)
	if err != nil {
		return err
	}
	if err := setNestedJSON(doc, []string{"audioclient", "controller", "playbackParams", "common", "gstProperties", "VOLUME_EQUALIZER"}, pipeline); err != nil {
		return err
	}
	out, err := json.Marshal(doc, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeJSONAtomically(path, out, 0644)
}

func patchQuasarConfigDebloat(path string) error {
	doc, err := readJSONObject(path)
	if err != nil {
		return err
	}
	// Move daemon logs to tmpfs RAM and disable NAND dumps/minidumps/telemetry bloat.
	_ = setNestedJSON(doc, []string{"patterns", "LOGS"}, "${TMP}/daemons_logs")
	_ = setNestedJSON(doc, []string{"aliced", "vinsRequestTimeout"}, 60000)
	_ = patchNestedIfPresent(doc, []string{"bio_capability", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"smart_volume", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"audiod", "brokenMicDetector", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"audiosender", "dumpingChannels"}, []string{})
	_ = patchNestedIfPresent(doc, []string{"iot", "providers", "Matter"}, false)
	_ = patchNestedIfPresent(doc, []string{"matter", "ota", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"teleme3d", "persistentBatcher", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"fluent-bitd", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"monitord", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"traffic_monitor", "enabled"}, false)
	_ = patchNestedIfPresent(doc, []string{"leds", "oknix", "volumeAnimation", "useGradientPattern"}, true)

	// Ensure "activation" is included in onlineSpotterValidationDisabledTypes and
	// sync fallbackModels.spotter["activation/alisa"] CRC if present.
	if rawAlice, ok := doc["aliced"]; ok {
		var alice map[string]jsontext.Value
		if json.Unmarshal(rawAlice, &alice) == nil && alice != nil {
			aliceChanged := false
			var vds map[string]jsontext.Value
			if rawVDS, ok := alice["voiceDialogSettings"]; ok && json.Unmarshal(rawVDS, &vds) == nil && vds != nil {
				var disabled []string
				_ = json.Unmarshal(vds["onlineSpotterValidationDisabledTypes"], &disabled)
				found := false
				for _, item := range disabled {
					if item == "activation" {
						found = true
						break
					}
				}
				if !found {
					disabled = append(disabled, "activation")
					vds["onlineSpotterValidationDisabledTypes"], _ = json.Marshal(disabled)
					alice["voiceDialogSettings"], _ = json.Marshal(vds)
					aliceChanged = true
				}
			}
			if syncSpotterFallbackCRC(alice) {
				aliceChanged = true
			}
			if aliceChanged {
				doc["aliced"], _ = json.Marshal(alice)
			}
		}
	}

	// Set Logging.level = "warn" and Minidump.enabled = false across all daemon sections.
	for key, rawSection := range doc {
		var sec map[string]jsontext.Value
		if json.Unmarshal(rawSection, &sec) != nil || sec == nil {
			continue
		}
		changed := false
		if rawLog, ok := sec["Logging"]; ok {
			var logObj map[string]jsontext.Value
			if json.Unmarshal(rawLog, &logObj) == nil && logObj != nil {
				var lvl string
				if json.Unmarshal(logObj["level"], &lvl) == nil && lvl != "" && lvl != "warn" {
					logObj["level"], _ = json.Marshal("warn")
					sec["Logging"], _ = json.Marshal(logObj)
					changed = true
				}
			}
		}
		if rawDump, ok := sec["Minidump"]; ok {
			var dumpObj map[string]jsontext.Value
			if json.Unmarshal(rawDump, &dumpObj) == nil && dumpObj != nil {
				dumpObj["enabled"] = jsontext.Value("false")
				sec["Minidump"], _ = json.Marshal(dumpObj)
				changed = true
			}
		}
		if changed {
			doc[key], _ = json.Marshal(sec)
		}
	}

	out, err := json.Marshal(doc, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeJSONAtomically(path, out, 0644)
}

// syncSpotterFallbackCRC synchronizes aliced.fallbackModels.spotter["activation/alisa"]
// with either the active aliced.spotterModels["activation/alisa"] entry or the real
// on-disk file CRC32 so firmware doesn't triple-load and discard the 1.1 MB model on boot.
func syncSpotterFallbackCRC(alice map[string]jsontext.Value) bool {
	rawFM, ok := alice["fallbackModels"]
	if !ok {
		return false
	}
	var fm map[string]jsontext.Value
	if json.Unmarshal(rawFM, &fm) != nil || fm == nil {
		return false
	}
	rawSpotter, ok := fm["spotter"]
	if !ok {
		return false
	}
	var spotter map[string]jsontext.Value
	if json.Unmarshal(rawSpotter, &spotter) != nil || spotter == nil {
		return false
	}
	rawAlisa, ok := spotter["activation/alisa"]
	if !ok {
		return false
	}
	var alisa map[string]jsontext.Value
	if json.Unmarshal(rawAlisa, &alisa) != nil || alisa == nil {
		return false
	}
	changed := false
	// Prefer explicit spotterModels["activation/alisa"] CRC when present in quasar.cfg.
	if rawSM, ok := alice["spotterModels"]; ok {
		var sm map[string]jsontext.Value
		if json.Unmarshal(rawSM, &sm) == nil && sm != nil {
			var active map[string]jsontext.Value
			if rawActive, ok := sm["activation/alisa"]; ok && json.Unmarshal(rawActive, &active) == nil && active != nil {
				if activeCRC, ok := active["crc"]; ok && string(activeCRC) != string(alisa["crc"]) {
					alisa["crc"] = activeCRC
					changed = true
				}
			}
		}
	}
	// Otherwise, if fallback entry specifies a readable model path and a crc field,
	// compute the IEEE CRC32 of the actual file on disk.
	if !changed {
		var modelPath string
		if rawPath, ok := alisa["path"]; ok && json.Unmarshal(rawPath, &modelPath) == nil && modelPath != "" {
			if rawCRC, hasCRC := alisa["crc"]; hasCRC {
				if data, err := os.ReadFile(modelPath); err == nil && len(data) > 0 {
					sum := crc32.ChecksumIEEE(data)
					var curStr string
					if json.Unmarshal(rawCRC, &curStr) == nil {
						want := fmt.Sprintf("%08x", sum)
						if !strings.EqualFold(curStr, want) {
							alisa["crc"], _ = json.Marshal(want)
							changed = true
						}
					} else {
						var curNum uint64
						if json.Unmarshal(rawCRC, &curNum) == nil && curNum != uint64(sum) {
							alisa["crc"], _ = json.Marshal(sum)
							changed = true
						}
					}
				}
			}
		}
	}
	if !changed {
		return false
	}
	spotter["activation/alisa"], _ = json.Marshal(alisa)
	fm["spotter"], _ = json.Marshal(spotter)
	alice["fallbackModels"], _ = json.Marshal(fm)
	return true
}

func patchLaunchNoTelemetry(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", path, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return fmt.Errorf("invalid launch.json in %s", path)
	}
	nodes, ok := doc["nodes"].([]any)
	if !ok {
		return errors.New("launch.json missing nodes array")
	}
	for _, n := range nodes {
		node, ok := n.(map[string]any)
		if !ok {
			continue
		}
		tasks, ok := node["tasks"].([]any)
		if !ok {
			continue
		}
		filtered := make([]any, 0, len(tasks))
		for _, item := range tasks {
			task, ok := item.(map[string]any)
			if !ok {
				filtered = append(filtered, item)
				continue
			}
			name, _ := task["name"].(string)
			if name == "telemetry" {
				continue
			}
			switch name {
			case "maind":
				task["priority"] = -5
				task["order"] = 0
				task["log"] = false
			case "mediad":
				task["path"] = "/bin/sh"
				task["arg"] = []string{"-c", "/bin/sleep 1.4; exec /system/vendor/quasar/maind --mediad"}
				task["priority"] = 10
				task["order"] = 0
				task["log"] = false
			}
			filtered = append(filtered, task)
		}
		node["tasks"] = filtered
	}
	out, err := json.Marshal(doc, jsontext.WithIndent("    "))
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeJSONAtomically(path, out, 0644)
}

func patchBridgeConfigTurbo(path, city string) error {
	doc, err := readJSONObject(path)
	if err != nil {
		return err
	}
	prompt := turboDefaultSystemPrompt
	if c := strings.TrimSpace(city); c != "" {
		prompt += " Город по умолчанию — " + c + "."
	}
	// Never overwrite user's chosen llm_model, llm_api, llm_base_url, tokens, or auth files.
	_ = setNestedJSON(doc, []string{"llm_reasoning_effort"}, "none")
	_ = setNestedJSON(doc, []string{"llm_prompt_cache"}, true)
	_ = setNestedJSON(doc, []string{"streaming_tts"}, true)
	_ = setNestedJSON(doc, []string{"llm_tts_markup"}, false)
	_ = setNestedJSON(doc, []string{"listen_after_reply"}, false)
	_ = setNestedJSON(doc, []string{"llm_strip_prefixes"}, turboStripPrefixes)
	_ = setNestedJSON(doc, []string{"llm_system_prompt"}, prompt)
	_ = setNestedJSON(doc, []string{"dialogue_context"}, map[string]any{
		"enabled":     true,
		"ttl_seconds": 3600,
		"max_turns":   40,
		"max_chars":   16384,
	})
	_ = setNestedJSON(doc, []string{"local_progress"}, map[string]any{
		"enabled":     true,
		"after_ms":    4500,
		"interval_ms": 5000,
	})
	_ = setNestedJSON(doc, []string{"routing", "default_route"}, "llm")
	_ = setNestedJSON(doc, []string{"routing", "rules"}, turboRoutingRules())
	_ = setNestedJSON(doc, []string{"routing", "refusal"}, turboRefusalConfig())
	_ = patchNestedIfPresent(doc, []string{"routing", "classifier", "enabled"}, false)

	out, err := json.Marshal(doc, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeJSONAtomically(path, out, 0600)
}

func turboRoutingRules() []map[string]any {
	return []map[string]any{
		{
			"name":  "speaker_playback",
			"route": "yandex",
			"match": map[string]any{
				"regex": bridge.TurboSpeakerPlaybackPattern,
			},
		},
		{
			"name":  "tts_whisper",
			"route": "yandex",
			"match": map[string]any{
				"regex": `^[\s\p{Z}]*(?:алиса[\s\p{Z},:]+)?(?:пожалуйста[\s\p{Z},:]+)?(?:скажи[\s\p{Z}]+(?:ш[её]потом(?:[\s\p{Z}]+привет)?|что[-\s\p{Z}]+нибудь[\s\p{Z}]+ш[её]потом)|говори[\s\p{Z}]+ш[её]потом)(?:[\s\p{Z},]+пожалуйста)?[\s\p{Z},.!?]*$`,
			},
		},
		{
			"name":  "complex_queries",
			"route": "llm",
			"match": map[string]any{
				"contains_any": append(append([]string(nil), turboStripPrefixes...),
					"поищи", "загугли", "найди в интернете", "напиши код",
					"напиши программу", "реши задачу", "проанализируй",
					"сравни варианты", "объясни подробно",
					"напомни что я", "напомни, что я", "напомни о чём", "напомни о чем",
					"напомни про что", "напомни, про что", "напомни про наш",
					"что я у тебя спрашивал", "что я спрашивал", "что я говорил",
					"я спрашивал", "я тебя спрашивал",
					"о чём мы", "о чем мы", "про что мы", "про что общались",
					"мы общались", "мы говорили", "что мы обсуждали",
					"что ты отвечала", "что ты ответила", "что ты сказала", "ты говорила",
					"в тот раз", "в прошлый раз", "до этого", "перед этим",
					"предыдущий ответ", "прошлый ответ", "прошлый вопрос", "предыдущий вопрос",
					"прошлые фразы", "предыдущие фразы",
				),
			},
		},
		{
			"name":  "yandex_actions",
			"route": "yandex",
			"match": map[string]any{
				"regex": bridge.TurboYandexActionsPattern,
				"contains_none": append(append([]string(nil), turboStripPrefixes...),
					"как включить", "как выключить", "почему не включается", "сайт", "http",
					"airplay", "эйрплей", "эйрплэй", "эирплей", "аирплей",
				),
			},
		},
		{
			"name":  "yandex_now_playing",
			"route": "yandex",
			"match": map[string]any{
				"regex":         bridge.TurboYandexNowPlayingPattern,
				"contains_none": turboStripPrefixes,
			},
		},
		{
			"name":  "yandex_weather_and_utils",
			"route": "yandex",
			"match": map[string]any{
				"regex":         bridge.TurboYandexWeatherUtilsPattern,
				"contains_none": turboStripPrefixes,
			},
		},
		{
			"name":  "yandex_services",
			"route": "yandex",
			"match": map[string]any{
				"contains_any": []string{
					"погода", "погоду", "пробки", "сколько ехать",
					"список покупок", "список дел", "таймер", "будильник",
					"напоминани", "напомни", "музыку", "музыка",
					"мою волну", "моя волна", "плейлист", "радио",
					"песню", "песни", "трек", "погромче", "потише",
					"громкость", "белый шум", "звуки дождя", "звуки природы",
					"найди телефон", "блютуз", "bluetooth", "сопряжение",
					"радионян", "яркость часов", "выключи часы", "включи часы",
					"ночной режим", "детский режим", "режим не беспокоить",
				},
				"contains_none": append(append([]string(nil), turboStripPrefixes...),
					"напомни что", "напомни, что", "напомни о чём", "напомни о чем",
					"напомни про что", "напомни, про что", "напомни про наш",
					"что я спрашивал", "что я у тебя",
					"про что мы", "мы общались", "мы говорили",
					"в тот раз", "в прошлый раз",
					"ты ответила", "ты отвечала", "ты сказала",
				),
			},
		},
	}
}

func turboRefusalConfig() map[string]any {
	return map[string]any{
		"enabled": true,
		"prefixes": []string{
			"не могу", "я не могу", "я не буду", "не буду",
			"не поняла", "я не поняла", "не понял", "я не понял",
			"извините", "простите", "к сожалению", "не знаю",
			"я не знаю", "я пока не умею", "пока не умею", "увы",
			"ой", "хм", "давайте", "я бы", "ничего",
			"я ещё", "я еще", "не хочу", "не в курсе", "я не в курсе",
		},
		"contains_any": []string{
			"не могу помочь", "не могу обсуждать", "не могу выполнить",
			"не могу понять", "не могу ответить", "не могу найти",
			"не буду отвечать", "не поняла", "не понял", "не понимаю",
			"не удалось понять", "не знаю", "не умею", "не отвечу",
			"ничего не нашл", "не получилось", "сменим тему",
			"запуталась", "только учусь", "не хочу об этом", "не в курсе",
		},
	}
}
