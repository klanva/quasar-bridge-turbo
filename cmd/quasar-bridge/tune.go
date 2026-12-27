package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	stockMini2Equalizer = "volume name=equalizer-preamp ! equalizer-nbands name=equalizer"
	hifiMini2Equalizer  = "volume name=equalizer-preamp ! equalizer-nbands name=equalizer ! audioconvert ! audio/x-raw,format=F32LE ! audiocheblimit mode=high-pass cutoff=55 poles=4 ! volume volume=0.80 ! equalizer-10bands band0=-3.0 band1=1.6 band2=2.8 band3=-1.8 band4=-0.8 band5=0.5 band6=1.4 band7=1.8 band8=2.4 band9=2.0 ! audiodynamic mode=compressor characteristics=soft-knee threshold=0.80 ratio=0.50 ! audioconvert ! audio/x-raw,format=S16LE"

	turboDefaultSystemPrompt = "Ты молниеносный и живой голосовой собеседник на Яндекс Станции. " +
		"Отвечай сразу по делу, естественным разговорным русским языком — без вводных фраз, канцелярита, списков и разметки. " +
		"Первое предложение делай коротким (до 10–12 слов) и сразу с главным ответом; по умолчанию укладывайся в 1–2 предложения (подробнее только если явно попросят). " +
		"Пиши числа, даты и единицы так, чтобы их приятно слушалось вслух. " +
		"Английские термины и аббревиатуры, которые синтезатор может исказить, пиши по-русски как произносятся (например: Вай-Фай, Эй-Пи-Ай, Гитхаб). " +
		"Для базовых знаний, объяснений и логики отвечай сразу без поиска. " +
		"Если спрашивают про свежие события, курсы, цены, незнакомые модели, версии, программы или факты, в которых ты не уверен, — сразу используй веб-поиск и дай готовый ответ. " +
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
	_ = patchNestedIfPresent(doc, []string{"leds", "oknix", "volumeAnimation", "useGradientPattern"}, true)

	// Ensure "activation" is included in onlineSpotterValidationDisabledTypes.
	if rawAlice, ok := doc["aliced"]; ok {
		var alice map[string]jsontext.Value
		if json.Unmarshal(rawAlice, &alice) == nil && alice != nil {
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
					doc["aliced"], _ = json.Marshal(alice)
				}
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
	_ = setNestedJSON(doc, []string{"llm_tts_markup"}, false)
	_ = setNestedJSON(doc, []string{"llm_strip_prefixes"}, turboStripPrefixes)
	_ = setNestedJSON(doc, []string{"llm_system_prompt"}, prompt)
	_ = setNestedJSON(doc, []string{"dialogue_context"}, map[string]any{
		"enabled":     true,
		"ttl_seconds": 120,
		"max_turns":   3,
		"max_chars":   2000,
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
				"regex": `^\s*(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:хватит|стоп|пауза|отбой|тихо|помолчи|молчи|заткнись|останови(?:те)?|продолжай(?:те)?|продолжи(?:те)?|без\s+звука|выключи(?:те)?\s+звук|убери(?:те)?\s+звук|верни(?:те)?\s+звук|(?:останови(?:те)?|выключи(?:те)?|прекрати(?:те)?)\s+(?:музыку|воспроизведение|песню|песни|трек|радио|подкаст)|поставь(?:те)?\s+на\s+паузу|(?:продолжи(?:те)?|возобнови(?:те)?)\s+(?:музыку|воспроизведение|песню|трек|подкаст)|(?:следующий|предыдущий)\s+(?:трек|выпуск)|следующая\s+песня|предыдущая\s+песня|дальше|назад|с\s+начала|в\s+начало|перемешай|перемешать|на\s+повтор|отключи\s+повтор|выключи\s+повтор|поставь\s+лайк|мне\s+нравится|не\s+нравится|дизлайк|добавь\s+в\s+избранное|убери\s+из\s+избранного)[,\s]*(?:пожалуйста)?[.!?]*\s*$`,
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
				),
			},
		},
		{
			"name":  "yandex_actions",
			"route": "yandex",
			"match": map[string]any{
				"regex": `^\s*(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:включи|вруби|поставь|запусти|сыграй|выключи|отключи|убавь|прибавь|приглуши|засеки|разбуди|подключи(?:\s+телефон|\s+колонку|\s+блютуз|\s+bluetooth|сь\s+к)?|отключи(?:\s+телефон|\s+колонку|\s+блютуз|\s+bluetooth|сь\s+от)?|сделай(?:\s+звук|\s+музыку|\s+громкость|\s+яркость)?\s+(?:по)?(?:тише|громче|на\s+\d+|ярче|темнее)|добавь\s+в\s+список|удали\s+из\s+списка|перемотай|переключи|пропусти|позвони|набери|позови\s+всех|подбрось\s+монет|брось\s+кубик|ор[её]л\s+или\s+решка|случайное\s+число|давай\s+поиграем|поиграем\s+в|сыграем\s+в|расскажи\s+(?:анекдот|шутку|сказку)|переведи\s+\S+(?:\s+\S+){0,3}\s+на\s+(?:английск|русск|немецк|французск|испанск)|доброе\s+утро|спокойной\s+ночи)(?:\s|$|[,.!?])`,
				"contains_none": append(append([]string(nil), turboStripPrefixes...),
					"как включить", "как выключить", "почему не включается", "сайт", "http",
				),
			},
		},
		{
			"name":  "yandex_now_playing",
			"route": "yandex",
			"match": map[string]any{
				"regex":         `(?:что|какая|какой|кто)(?:\s+(?:это|сейчас|тут|здесь|же|только\s+что|у\s+нас))*\s+(?:за\s+)?(?:песн[яюи]|трек|музык[ау]|мелоди[яю]|композици[яю]|исполнител[ья]|групп[ау]|играет|играла|звучит|звучала|по[её]т|пел[аи]?)(?:$|\s|[,.!?])|как\s+называется(?:\s+(?:эта|этот|та|сейчас))*\s+(?:песн[яю]|трек|музык[ау]|мелоди[яю]|композици[яю]|групп[ау])|(?:узнай|распознай)(?:\s+что)?(?:\s+за)?\s+(?:песн[яю]|трек|музык[ау]|мелоди[яю]|играет)`,
				"contains_none": turboStripPrefixes,
			},
		},
		{
			"name":  "yandex_weather_and_utils",
			"route": "yandex",
			"match": map[string]any{
				"regex":         `(?:будет\s+ли|ид[её]т\s+ли|пойд[её]т\s+ли)\s+(?:дожд|снег|град)|сколько\s+градусов(?:\s+(?:на\s+улице|сегодня|завтра|сейчас|в\s+\p{L}+))?|(?:холодно|тепло|жарко)\s+(?:ли\s+)?на\s+улице|прогноз\s+(?:погоды|на\s+(?:сегодня|завтра|неделю))|сколько\s+осталось(?:\s+(?:до\s+таймера|на\s+таймере|времени\s+на\s+таймере))?(?:$|[,.!?])|сколько\s+(?:сантиметров|миллиметров|метров|километров|граммов|килограммов|литров|миль|футов|дюймов|фунтов)\s+в\s+|курс\s+(?:доллара|евро|юаня|рубля)|утреннее\s+шоу`,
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
				"contains_none": turboStripPrefixes,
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
