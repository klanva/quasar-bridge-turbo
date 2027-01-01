# Разработка и архитектура Quasar Bridge Turbo (`0.9.0`)

Техническая карта ветки `beta-0.9` (`v0.9.0-rc1.1`), собранной поверх ветки `community-plugins` оригинала **[skrashevich/quasar-bridge](https://github.com/skrashevich/quasar-bridge)** (коммит `376be4a`). Вся сборка статическая (`CGO_ENABLED=0`, `Go 1.27+`), C-компилятор не нужен.

---

## 1. N-gram классификатор, маршрутизация и каскады

Задача слоя: выбирать маршрут за микросекунды на слабом ARM-ядре с минимальным давлением на GC и без ложных срабатываний на общих вопросах.

- **[`internal/ngram/model.go`](internal/ngram/model.go), [`internal/ngram/model_test.go`](internal/ngram/model_test.go)**
  Однопроходный UTF-8 сканер со стековым буфером `[64]rune` и открытой хеш-таблицей на стеке (`ngramCounter`, выход в кучу только при `>768` разных n-граммах). Разреженные матрицы `weights.i8` и `effort.i8` при первом обращении пакуются в плотные битовые таблицы (`compactWeights3` ~15.7 КиБ, `compactWeights2` ~10.5 КиБ), помещающиеся в L1D. `Simple()` считает число слов, стоп-слова и оценку сложности за один проход. Итог на `i5-12450H`: `10.62×..13.29×` ускорение `Predict` и `0 B / 0 allocs`.
- **[`internal/bridge/routing.go`](internal/bridge/routing.go), [`config.example.json`](config.example.json)**
  Исправлено правило `home_devices`: из второй группы убраны `температур` и `влажност` и добавлены комнатные основы (`дома`, `комнат`, `спальн`, `кухн` и т. д.), чтобы запросы вроде *«какая температура на солнце»* не уходили в Home Assistant. Проверка `musicFromSite` вынесена после `groups`, восстановлен литеральный `preFilter` перед регулярными выражениями, алиасы правил компилируются заранее.
- **[`internal/bridge/engine.go`](internal/bridge/engine.go), [`internal/bridge/classifier.go`](internal/bridge/classifier.go), [`internal/bridge/service.go`](internal/bridge/service.go), [`internal/bridge/voice_policy.go`](internal/bridge/voice_policy.go)**
  Локальный `TryFastPath` запускается раньше каскада `e.classify()` (после явных правил и при отсутствии запроса на TTS-разметку). `llm.WithSimpleRequest` не выставляется при активном `web_search`. При нуле медиаплагинов lock-free флаги `HasMedia()` / `HasProviders()` пропускают блокировки и регулярки. Кэш классификатора работает при `context_messages == 0`, складывает `ё -> е` без аллокаций и использует кольцевой slice-LRU вместо `container/list`. `VoicePolicy.Prepare()` предвычисляет флаги приватности и UUID слов активации.

---

## 2. Локальный fastpath и `qb-fastpath`

- **[`internal/fastpath/fastpath.go`](internal/fastpath/fastpath.go), [`internal/bridge/fastpath.go`](internal/bridge/fastpath.go), [`internal/bridge/answer_cache.go`](internal/bridge/answer_cache.go)**
  Локальные ответы за `1.66-4.80 мкс` (`88-286 Б`, `1-8` аллокаций): время, дата, день недели, год, дни до Нового года, арифметика, проценты, корни, конвертер единиц, монетка, кубик, статус моста, голое обращение «Алиса» и составные приветствия (`reGreeting`). Для повторяющихся самостоятельных вопросов работает RAM TTL-кэш на 64 записи.
- **[`cmd/qb-fastpath/`](cmd/qb-fastpath)**
  Отдельный бинарник (`~2.2 МБ`) для протокола внешних команд `router-command-action` в оригинальном `quasar-bridge` (контракт описан в [`docs/fastpath-command.md`](docs/fastpath-command.md)).

---

## 3. Голосовой тракт, Ogg Opus, стриминг TTS и `audioClockStart`

- **[`internal/bridge/progress.go`](internal/bridge/progress.go), [`internal/bridge/ogg.go`](internal/bridge/ogg.go), [`internal/bridge/web_cue.go`](internal/bridge/web_cue.go)**
  На старте Ogg Opus добавляется `80 мс` тишины (`4×20 мс`) под пробуждение ЦАП, стартовый буфер прогресса равен `220 мс`, подкачка тишины `waitAudioAfter` привязана к реальным часам (`audioClockStart`) с упреждением `+260 мс` и шагом `80 мс`. Запись Ogg использует `feedWithPrefix` без лишнего копирования (`-68%` байт) и slice-by-4 CRC. 22 фразы ожидания в `web_cue.go` закрыты атомарным тумблером `search_cues` (по умолчанию `false`).
- **[`internal/bridge/stream_tts.go`](internal/bridge/stream_tts.go), [`internal/bridge/native.go`](internal/bridge/native.go), [`internal/bridge/native_stt.go`](internal/bridge/native_stt.go), [`internal/bridge/plugin_speech.go`](internal/bridge/plugin_speech.go), [`internal/bridge/plugin_playback.go`](internal/bridge/plugin_playback.go)**
  Все мутации `p.audio` и `n.down` идут под `n.serverMu` без удержания `n.mu` на сетевом I/O. Запись в общий WebSocket идёт через connection-scoped `n.writeCtx()` / `downForTurn`, так что отмена одного хода не рвёт соединение. Границы предложений в `stream_tts.go` чистят `**bold**` и ссылки `[1]` / `[title](url)` без остановки потокового синтеза, а `cutSpokenPrefix` исключает двойную озвучку. Декодирование Opus и AGC в `native_stt.go` вынесены из-под `n.mu` под `localSpeech.mu`; просроченный `preRoll` сбрасывается на `NO_SPEECH`.
- **[`internal/bridge/whisper_audio.go`](internal/bridge/whisper_audio.go), [`internal/bridge/speech_text.go`](internal/bridge/speech_text.go), [`internal/bridge/proxy.go`](internal/bridge/proxy.go)**
  Потоковый `whisperStream` работает поверх декодера `pkg/platform/audio` и передаёт `speechTiming` через `FinishWithTiming` (`0` аллокаций на акустике 2 с речи). `proxy.go` фильтрует бинарные аудиокадры до `proto.Unmarshal` (при отключённом приватном вводе) и поддерживает `FrameObserver` с однократным `wire.Decode`.

---

## 4. LLM, кэш промпта, усилия, Trojan-TLS и ChatGPT OAuth

- **[`internal/llm/client.go`](internal/llm/client.go), [`internal/llm/responses.go`](internal/llm/responses.go), [`internal/llm/stream.go`](internal/llm/stream.go), [`internal/llm/models.go`](internal/llm/models.go), [`internal/llm/effort.go`](internal/llm/effort.go), [`internal/llm/latency.go`](internal/llm/latency.go)**
  Запросы Responses всегда сериализуются с `json.Deterministic(true)` и стабильной сортировкой инструментов. `PromptCacheKey` в [`cmd/quasar-bridge/chatgpt.go`](cmd/quasar-bridge/chatgpt.go) задаётся только при `cfg.LLMPromptCache == true`. Потоковый парсер использует пул буферов `sseStreamPool`, 3-уровневый сторож простоя SSE (`12 с / 20 с / 10 с`), повтор до первого токена, фильтр `phase == "commentary"` и триггер `web_search_call` (`-73%` байт и `-64%` аллокаций на 80 дельтах). В `models.go` скрытые модели (`Visibility != "list"`, например `gpt-6-luna`) попадают в каталог усилий до фильтрации списка. `latency.go` распознаёт `invalid_value`, а `responses.go` не отравляет `EffortCache` при отказе на запросе с `web_search`. `EffortCache.Save` делает `f.Sync()` перед атомарным `os.Rename`.
- **[`internal/netproxy/trojan.go`](internal/netproxy/trojan.go), [`cmd/quasar-bridge/chatgpt_http_linux.go`](cmd/quasar-bridge/chatgpt_http_linux.go), [`cmd/quasar-bridge/chatgpt_warmup.go`](cmd/quasar-bridge/chatgpt_warmup.go), [`cmd/quasar-bridge/classifier.go`](cmd/quasar-bridge/classifier.go)**
  Нативный Trojan-TLS с кэшем DNS (до 4 IPv4), TLS-сессий и HTTP/2 `ReadIdleTimeout` PING. Опциональный `QUASAR_CHATGPT_TCP_MSS` накладывается поверх настроенного HTTP/2 клиента с безопасным логированием ошибки на старых ядрах Linux. Внешние классификаторы и `panelChatGPT` переиспользуют этот же транспорт.
- **[`internal/chatgpt/store.go`](internal/chatgpt/store.go), [`internal/chatgpt/lock_unix.go`](internal/chatgpt/lock_unix.go)**
  Устранено окно рассинхронизации `2м/1м`, убран лишний `f.Chmod(0600)` при неизменных правах, сохранён кэш `statPrivate` (5 с TTL) и семафор `lockInProc`. При конкурентном обновлении на `401` `RefreshRejected` возвращает уже обновлённый токен того же аккаунта.
- **[`internal/dialogue/dialogue.go`](internal/dialogue/dialogue.go), [`internal/journal/hydrate.go`](internal/journal/hydrate.go), [`internal/assistant/agent.go`](internal/assistant/agent.go), [`internal/assistant/history.go`](internal/assistant/history.go)**
  Восстановление до 40 пар диалога из хвоста журнала запускается асинхронно в горутине (не задерживает `net.Listen`), перед `json.Unmarshal` стоит байтовый фильтр. Правило бюджета инструментов в `agent.go` статично в `messages[0]` и не сбрасывает префиксный кэш между раундами.

---

## 5. Плагины сообщества и Platform API

- **[`internal/plugins/`](internal/plugins), [`internal/platform/session.go`](internal/platform/session.go), [`pkg/platform/audio/opus.go`](pkg/platform/audio/opus.go), [`pkg/platform/v1/protocol.go`](pkg/platform/v1/protocol.go)**
  Платформенные сисколлы (`Statfs`, `Socketpair`, `Setpgid`, `Kill`) разнесены в [`sys_unix.go`](internal/plugins/sys_unix.go) и [`sys_other.go`](internal/plugins/sys_other.go) для кросс-сборки на Windows. Статические поля `CurrentDevice()` кэшируются через `sync.OnceValue`, загрузка встроенного каталога отложена при `0` установленных плагинах, добавлены атомарные `HasMedia()` / `HasProviders()`, кэш `Definitions()` и статуса медиа, закрыта утечка дескрипторов при ошибке `cmd.Start()`. В `platform/session.go` постоянный 250 мс тикер заменён на таймер по требованию; `pkg/platform/audio/opus.go` и `v1/protocol.go` сокращают число аллокаций на аудиокадрах и JSON.
- **[`internal/playback/command.go`](internal/playback/command.go), [`internal/configvoice/requests.go`](internal/configvoice/requests.go)**
  Ленивые регулярки через `sync.OnceValue`, быстрый префильтр `hasPlaybackHint` и ранний выход при пустой истории.

---

## 6. Веб-панель, метрики кэша и Quasar IPC

- **[`internal/bridge/metrics.go`](internal/bridge/metrics.go), [`cmd/quasar-bridge/diagnostics_api.go`](cmd/quasar-bridge/diagnostics_api.go), [`cmd/quasar-bridge/diagnostics.go`](cmd/quasar-bridge/diagnostics.go)**
  В `TurnMetric` и `MetricsStore.Snapshot()` проброшены `input_tokens`, `cached_tokens`, `cache_write_tokens`, суммарные счётчики и доля кэша в токенах `cache_hit_pct`. В `diagnostics.go` работают кольцевой буфер `1 МиБ`, `ETag`/304 на статике и быстрый путь `checkIdle` на опросе `/logs`.
- **[`cmd/quasar-bridge/diagnostics.html`](cmd/quasar-bridge/diagnostics.html), [`diagnostics.css`](cmd/quasar-bridge/diagnostics.css), [`diagnostics.js`](cmd/quasar-bridge/diagnostics.js), [`diagnostics_plugins.js`](cmd/quasar-bridge/diagnostics_plugins.js)**
  Единый набор SVG-иконок навигации (`18×18`, `stroke-width="1.5"`), системный шрифт с `tabular-nums`, шаг отступов `4px`, `min-height: 44px` на переключателях, выровненные карточки каталога плагинов, мягкие границы в тёмной теме (`rgba(229, 239, 241, .14)`), полная русская локализация (включая `translateAPIError`, режимы рассуждения и языки STT). Все `#id`, ARIA-роли и контракты тестов сохранены.
- **[`cmd/quasar-bridge/config.go`](cmd/quasar-bridge/config.go), [`reload.go`](cmd/quasar-bridge/reload.go), [`effort.go`](cmd/quasar-bridge/effort.go), [`diagnostics_chatgpt.go`](cmd/quasar-bridge/diagnostics_chatgpt.go), [`main.go`](cmd/quasar-bridge/main.go)**
  Устранена повторная компиляция правил при `reload` (`readConfigCompiled`), панель ChatGPT делит `lc.Efforts` с основным клиентом, `/models` повторяет попытку на старте с экспоненциальной задержкой, а `compareReasoning` пропускает 12 прогонов классификатора, если он выключен.

---

## 7. Тюнинг ОС Мини 2, сборка, проверки и пререлизный CI

- **[`cmd/quasar-bridge/tune.go`](cmd/quasar-bridge/tune.go), [`tune_test.go`](cmd/quasar-bridge/tune_test.go), [`cmd/fast-ntp/`](cmd/fast-ntp), [`tune-mini2.sh`](tune-mini2.sh)**
  Атомарный JSON-патчер (`quasar.cfg`, `launch.json`, `config.json`), параллельный NTP `<10 мс` и скрипт настройки с откатом ([docs/mini2-boot-tuning.md](docs/mini2-boot-tuning.md)). `-tune bridge-config` выставляет `llm_prompt_cache: true`, `listen_after_reply: false` и актуальный системный промпт, не трогая модель и ключи пользователя.
- **[`.github/workflows/ci.yml`](.github/workflows/ci.yml), [`.github/workflows/release.yml`](.github/workflows/release.yml), [`scripts/build-source-package.py`](scripts/build-source-package.py), [`scripts/build-speaker-package.py`](scripts/build-speaker-package.py)**
  Теги пререлизов вида `v0.9.0-beta1`, `v0.9.0-rc1`, `v0.9.0-rc1.1` проходят валидацию и публикуются с `--prerelease --latest=false`, чтобы стабильный `Latest` не сдвигался. В `build-speaker-package.py` пути `docs/licenses/*.txt` нормализованы через `.as_posix()`, а скрипт `S96quasar-bridge` получает права `0o755`.

### Команды проверки и бенчмарков

```sh
python3 scripts/check-public-tree.py
go test -race -count=1 ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go vet ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go vet -tags "noairplay,nomcp" ./...
go test -run=^$ -bench=. -benchmem -count=5 ./internal/ngram ./internal/fastpath ./internal/dialogue ./internal/llm ./internal/bridge
```

### Цели `Makefile`

| Цель | Команда | Назначение |
| :--- | :--- | :--- |
| **Станции ARM64** | `make build-arm64` | Полная сборка |
| **Станции ARM64 Slim** | `make build-slim-arm64` | Без AirPlay и MCP (`-tags "noairplay,nomcp"`) |
| **Станции ARMv7** | `make build-armv7` / `make build-slim-armv7` | 32-битные Станции |
| **Быстрый NTP / Fastpath** | `make fast-ntp` / `make qb-fastpath` | Утилиты `<10 мс` NTP и внешней команды |
| **Все 5 платформ** | `make build-all` | `linux/{arm64,arm,amd64}`, `darwin/arm64`, `windows/amd64` |

### Синхронизация с оригиналом

```sh
git remote add upstream https://github.com/skrashevich/quasar-bridge.git
git fetch upstream --tags
git diff --stat upstream/cdx/community-plugins...HEAD
```
