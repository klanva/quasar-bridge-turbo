# Разработка и карта изменений Quasar Bridge Turbo

Документ для разработчиков и мейнтейнеров, которые хотят посмотреть код, понять отличия от оригинального **[skrashevich/quasar-bridge](https://github.com/skrashevich/quasar-bridge)** или перенести отдельные оптимизации в свой проект.

Изменения разнесены по изолированным пакетам и не ломают совместимость с базовой веткой `main` оригинала. Вся сборка статическая (`CGO_ENABLED=0`, Go `1.27+`), C-компилятор не нужен.

---

## 1. Сеть, туннель Trojan-TLS и ChatGPT OAuth

Цель этого слоя: убрать зависания на `15-45 с` на домашнем NAT, пустить через прокси только трафик OpenAI/ChatGPT (а трафик Яндекса оставить прямым) и стабилизировать кэширование префикса в длинном диалоге.

- **[`internal/netproxy/trojan.go`](internal/netproxy/trojan.go)**
  Нативный клиент Trojan-over-TLS без сторонних процессов. Внутри: кэш DNS на 5 минут с перебором до 4 IPv4-адресов при сбое, кэш TLS-сессий, отправка заголовка Trojan вместе с `ClientHello`, пул HTTP/2 (`IdleConnTimeout=10m`, `PING` раз в `20 с` с таймаутом `2 с`), фоновый прогрев `WarmOnWake` и принудительный сброс оборвавшегося без закрытия сокета NAT за `550 мс` с повтором запроса.
- **[`internal/llm/stream.go`](internal/llm/stream.go), [`internal/llm/client.go`](internal/llm/client.go), [`internal/llm/responses.go`](internal/llm/responses.go)**
  Потоковый разбор OpenAI Responses API и ChatGPT на переиспользуемом безрефлексионном `jsontext.Decoder` (снижение с `71.4 мкс / 56.8 КБ / 1137 allocs` до `43.5 мкс / 10.0 КБ / 214 allocs` на 60 токенах). Отключено буферизующее сжатие (`Accept-Encoding: identity`), добавлены коллбэки `WithTextDelta`, `WithTextDone`, `WithWebSearchStart` (по `response.output_item.added`), `WithResponseTelemetry`, сторож простоя SSE (`12 с / 20 с` с повтором до первого токена), детерминированная сериализация JSON (`json.Deterministic(true)`) и раздельные ключи `PromptCacheKey` (`-ws` / `-fast`).
- **[`internal/chatgpt/store.go`](internal/chatgpt/store.go)**
  Неблокирующий `WarmToken(ctx)` при подключении колонки и старте `VoiceInput`. Обновляет OAuth-токен в фоне за 2 минуты до истечения, переживает скачки часов NTP и сохраняет проверки прав `0600` на файле учётных данных.

---

## 2. Голосовой тракт, Ogg Opus и потоковый TTS

Цель: убрать обрыв первых слогов на ARM после пробуждения ЦАП или долгого веб-поиска и склеивать предложения в один аудиопоток без пауз.

- **[`internal/bridge/progress.go`](internal/bridge/progress.go), [`internal/bridge/ogg.go`](internal/bridge/ogg.go)**
  В начало каждого живого, предсинтезированного и кэшированного Ogg Opus потока добавляется `80 мс` тишины (`4×20 мс`) под пробуждение ЦАП `ES8156`. Стартовый буфер прогресса поднят с `20 мс` до `220 мс` (`>160 мс` буфера `dmix_spk`). Подкачка тишины в `waitAudioAfter` и расчёт задержки в `keepaliveDelay` привязаны к реальным часам (`audioClockStart`) с постоянным упреждением `+260 мс`, чтобы джиттер ARM-таймера не отбрасывал первые слоги ответа в `alsasink`. Подсчёт Ogg CRC переведён на табличный slice-by-4.
- **[`internal/bridge/stream_tts.go`](internal/bridge/stream_tts.go), [`internal/bridge/native.go`](internal/bridge/native.go)**
  Первая фраза режется после `24` (по знаку препинания) или `65` символов с защитой от разрыва чисел, времени и скобок. Следующее предложение синтезируется заранее в `nextTTSID` и вклеивается с `0 мс` зазора (включая защиту от гонки при раннем переключении на `nextTTSID` и отмену обоих синтезов при перебивании). Добавлен сторож `2.5 с` на зависший `TtsGenerate`. Опережающий запуск ASR (`PreviewRoute`) сравнивает гипотезы канонически (числа словами и цифрами, дефисы, слова-паразиты) и отсекает короткие незавершённые зачины.
- **[`internal/bridge/web_cue.go`](internal/bridge/web_cue.go)**
  22 короткие русские фразы ожидания с ротацией и кэшированием Ogg-страниц в ОЗУ (включая синтез и кэширование поверх уже открытого прогресс-потока). Вынесены за атомарный флаг `search_cues` (по умолчанию выключен), включаются через веб-панель или `QUASAR_SEARCH_CUES=1`.
- **[`internal/bridge/whisper_audio.go`](internal/bridge/whisper_audio.go), [`internal/bridge/speech_text.go`](internal/bridge/speech_text.go)**
  Однопроходное декодирование 16 кГц и фоновая классификация шёпота во время записи микрофона (`71-86 мс` на ARM64, на `35-50%` меньше CPU, без блокировки сокета и копирования 192 КБ буфера). В `speech_text.go` вынесена очистка Markdown/ссылок и русская нормализация валют, единиц и брендов.

---

## 3. Память диалога, локальные ответы и маршрутизация

- **[`internal/dialogue/`](internal/dialogue), [`internal/journal/`](internal/journal), [`internal/bridge/playback.go`](internal/bridge/playback.go), [`internal/bridge/engine.go`](internal/bridge/engine.go)**
  Лимит в настройках расширен до `100` пар, профиль Turbo использует `3600 с / 40 пар / 16 384 символа`. При старте `hydrateDialogueFromJournal` один раз читает хвост (`<= 256 КБ`) уже существующего журнала диалогов (ноль лишних записей на SLC NAND). Команды плеера, громкости, AirPlay и локальные ответы больше не очищают контекст LLM. В `playback.go` собирается короткая несохраняемая заметка `turnMoment` (текущий трек из `device_state.audio_player.currently_playing` и пауза `>= 3 мин`).
- **[`internal/bridge/fastpath.go`](internal/bridge/fastpath.go), [`internal/bridge/answer_cache.go`](internal/bridge/answer_cache.go), [`cmd/qb-fastpath/`](cmd/qb-fastpath)**
  `<1 мс` локальные ответы (время, дата, арифметика, единицы, статус, голое обращение «Алиса», приветствия) и ограниченный 64-записями RAM TTL-кэш. Отдельно собран автономный бинарник `qb-fastpath` (`~2.2 МБ`) под протокол внешних команд `router-command-action` в оригинальном `quasar-bridge` (контракт описан в [`docs/fastpath-command.md`](docs/fastpath-command.md)).

---

## 4. Кадрирование, локальный Quasar IPC и рантайм

- **[`internal/bridge/proxy.go`](internal/bridge/proxy.go), [`internal/wire/wire.go`](internal/wire/wire.go)**
  Быстрый байтовый фильтр отсекает бинарные аудиокадры до `proto.Unmarshal` (`0` холостых разборов на речи), однопроходное декодирование с кэшем `Kind()`, одноаллокационный `MarshalAppend`, кэш TLS-сессий и отключение Happy Eyeballs на WebSocket к UniProxy.
- **[`internal/device/ipc.go`](internal/device/ipc.go), [`internal/bridge/metrics.go`](internal/bridge/metrics.go), [`cmd/quasar-bridge/diagnostics_api.go`](cmd/quasar-bridge/diagnostics_api.go)**
  Прямой локальный Quasar IPC (`say`, бесшумный `volume` с кэшированным `jsontext`-поиском портов, совместное управление RGB-кольцом `led` на Мини 2), ring-буфер метрик последних 20 реплик и атомарные `RuntimeTuning`-переключатели (`streaming_tts`, `smart_web_search`, `speculative_asr`, `skip_listen_on_music`, `auto_whisper`, `search_cues`).
- **[`cmd/quasar-bridge/main.go`](cmd/quasar-bridge/main.go), [`packaging/speaker/start.sh`](packaging/speaker/start.sh), [`packaging/speaker/control.sh`](packaging/speaker/control.sh)**
  Ленивая инициализация ~110 регулярок с фоновым `WarmHotPath()` после открытия `:8443`, тюнинг GC и приоритета (`GOMEMLIMIT=48MiB`, `GOGC=400`, `nice -n -5`), обработка `(deleted)` в `control.sh` при горячей подмене бинарника.

---

## 5. Тюнинг ОС Мини 2, сборка и тесты

- **[`cmd/quasar-bridge/tune.go`](cmd/quasar-bridge/tune.go), [`cmd/fast-ntp/`](cmd/fast-ntp), [`tune-mini2.sh`](tune-mini2.sh)**
  Атомарный JSON-патчер `quasar.cfg`, `launch.json` и `config.json`, параллельный NTP-клиент `<10 мс` и скрипт настройки с резервной копией и откатом (подробности в [`docs/mini2-boot-tuning.md`](docs/mini2-boot-tuning.md)).

### Проверка и тесты

```sh
python3 scripts/check-public-tree.py
go test -race ./... -count=1
go vet ./...
go vet -tags "noairplay,nomcp" ./...
```

### Цели сборки (`Makefile`)

| Цель | Команда | Назначение |
| :--- | :--- | :--- |
| **Станции ARM64** | `make build-arm64` | Полная сборка (AirPlay + MCP) |
| **Станции ARM64 Slim** | `make build-slim-arm64` | Без AirPlay и MCP (`-tags "noairplay,nomcp"`) |
| **Станции ARMv7** | `make build-armv7` / `make build-slim-armv7` | 32-битные Станции |
| **Быстрый NTP** | `make fast-ntp` | Бинарник `<10 мс` NTP |
| **Внешняя команда fastpath** | `make qb-fastpath` | Автономный `qb-fastpath` для апстрима |
| **Хост / разработка** | `make build-amd64` / `build-darwin` / `build-windows` | Linux, macOS, Windows |
| **Все 5 платформ** | `make build-all` | Полный набор бинарников в `dist/` |

### Быстрая заливка собранного бинарника на колонку

```sh
make build-slim-arm64
ssh -p 2222 root@SPEAKER_IP 'cat > /data/opt/quasar-bridge/app/bin/quasar-bridge.new && chmod 755 /data/opt/quasar-bridge/app/bin/quasar-bridge.new && mv -f /data/opt/quasar-bridge/app/bin/quasar-bridge.new /data/opt/quasar-bridge/app/bin/quasar-bridge && sh /data/opt/quasar-bridge/app/control.sh restart' < dist/quasar-bridge-slim-linux-arm64
```

*(Через `ssh ... 'cat > ...'` работает и на прошивках с BusyBox/Dropbear без `scp`.)*

### Синхронизация с оригиналом

```sh
git remote add upstream https://github.com/skrashevich/quasar-bridge.git
git fetch upstream --tags
git diff --stat upstream/main...HEAD
```
