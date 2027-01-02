# Разработка и архитектура Quasar Bridge Turbo (`0.9.0`)

Техническая карта ветки `beta-0.9` (`v0.9.0-rc1.2`), собранной поверх ветки `community-plugins` оригинала **[skrashevich/quasar-bridge](https://github.com/skrashevich/quasar-bridge)** (коммит `376be4a`). Вся сборка статическая (`CGO_ENABLED=0`, `Go 1.27+`), C-компилятор не нужен.

---

## 1. Маршрутизация, приоритет плагинов и локальные ответы

- **[`internal/ngram/model.go`](internal/ngram/model.go)**
  Однопроходный UTF-8 сканер со стековым буфером `[64]rune` и компактными битовыми таблицами весов в кэше L1D (`0` аллокаций на классификации).
- **[`internal/bridge/routing.go`](internal/bridge/routing.go), [`internal/plugins/plan.go`](internal/plugins/plan.go), [`cmd/quasar-bridge/tune.go`](cmd/quasar-bridge/tune.go)**
  В `plugins.Store.Compose` голосовые команды установленных плагинов (`named` и `literalRules`) вставляются перед широким правилом `yandex_actions` (`^(включи|выключи|отключи...)`), чтобы плагины вроде AirPlay не перехватывались Яндексом. Для `home_devices` исправлена вторая группа слов (общие вопросы про температуру больше не уходят в умный дом).
- **[`internal/fastpath/fastpath.go`](internal/fastpath/fastpath.go), [`internal/bridge/fastpath.go`](internal/bridge/fastpath.go), [`internal/bridge/answer_cache.go`](internal/bridge/answer_cache.go), [`cmd/qb-fastpath/`](cmd/qb-fastpath)**
  Локальные ответы до классификатора и облака: время, дата, день недели, дни до Нового года, расчёты, конвертер единиц, монетка, кубик, приветствия и составные благодарности. RAM TTL-кэш на `64` самостоятельных ответа работает поверх фоновой музыки (отключается только при упоминании трека или плеера).

---

## 2. Голосовой тракт, Ogg Opus и потоковая озвучка

- **[`internal/bridge/stream_tts.go`](internal/bridge/stream_tts.go), [`internal/bridge/ogg.go`](internal/bridge/ogg.go), [`internal/bridge/progress.go`](internal/bridge/progress.go), [`internal/bridge/web_cue.go`](internal/bridge/web_cue.go)**
  Трёхступенчатая нарезка потоковой озвучки (`18` рун первый фрагмент, `38/70` второй фрагмент, `90/140` дальше) убирает паузу между первым и вторым предложением. На старте Ogg Opus добавляется `80 мс` тишины на холодном ЦАП и `40 мс` на разогретом (при активной музыке); стартовый буфер прогресса составляет `220 мс` / `140 мс`, пакеты подкачки тишины по `40 мс` с упреждением `140 мс`. Кэш `fastAudio` (`64` записи) обслуживает ранние локальные ответы из RAM и исключает динамическое время и дату. Тумблер фраз ожидания `search_cues` выключен по умолчанию.
- **[`internal/bridge/whisper_audio.go`](internal/bridge/whisper_audio.go), [`internal/bridge/native.go`](internal/bridge/native.go), [`internal/bridge/proxy.go`](internal/bridge/proxy.go)**
  Инкрементальный потоковый детектор шёпота считает метрики по мере прихода аудиокадров (`0` аллокаций на `Finish`), при раннем предсинтезе сверяет дельту активных речевых кадров. Новое событие `VoiceInput` отменяет незавершённый прошлый ход и его синтез (защита перебивания). Исходящий WebSocket к Яндексу держит TCP keepalive `15 с / 3 с × 3` (`24 с` обнаружения обрыва NAT).

---

## 3. LLM, умный веб-поиск, Trojan-TLS и ChatGPT OAuth

- **[`internal/llm/responses.go`](internal/llm/responses.go), [`internal/llm/client.go`](internal/llm/client.go), [`internal/llm/stream.go`](internal/llm/stream.go), [`internal/llm/latency.go`](internal/llm/latency.go), [`internal/llm/effort.go`](internal/llm/effort.go)**
  При активном `web_search` проактивно задаются `effort: low`, `search_context_size: low` и `text.verbosity: low` (детерминированный JSON для кэша префикса OpenAI). Реализованы разбор FastAPI-ошибок (`detail`), кэшируемые откаты неподдерживаемых параметров (`prompt_cache_key`, `text.verbosity`, `user_location`), учёт каталога усилий при `effort: none` и закрытие зависшего сокета при повторе `postResponses`. Сторож SSE сбрасывается только на реальных событиях потока, игнорируя пустые `: keepalive`.
- **[`internal/bridge/stream_tts.go`](internal/bridge/stream_tts.go), [`internal/bridge/engine.go`](internal/bridge/engine.go), [`cmd/quasar-bridge/main.go`](cmd/quasar-bridge/main.go)**
  Консервативный отключатель веб-поиска `skipWebSearchForSmartMode` включён по умолчанию (`QUASAR_SMART_WEB_SEARCH`, можно выключить через `0` или в панели): любые новости, погода, даты, бренды, цены, города и события сохраняют `web_search`, а короткие реакции, советы и школьные знания идут напрямую без него. Проверка простоты запроса (`ngram.Simple`) получает чистую фразу без `momentNote`.
- **[`internal/netproxy/trojan.go`](internal/netproxy/trojan.go), [`internal/chatgpt/store.go`](internal/chatgpt/store.go), [`cmd/quasar-bridge/chatgpt_http_linux.go`](cmd/quasar-bridge/chatgpt_http_linux.go)**
  Нативный Trojan-TLS с кэшем DNS (до 4 IPv4), TLS-сессий и HTTP/2 PING. `WarmOnWake` использует `idleAfter = 60 с` и `warmReusedTimeout = max(1800 мс, 3×RTT)` и не закрывает сокет при активных запросах. `StartPrewarmer` повторяет прогрев каждые `500 мс` до `15 с` на раннем старте, а `StartRefresher` дожидается валидного времени после синхронизации NTP (`Year() >= 2024`).

---

## 4. Плагины, веб-панель и холодный старт

- **[`cmd/quasar-bridge/panel_plugins.go`](cmd/quasar-bridge/panel_plugins.go), [`internal/plugins/`](internal/plugins)**
  Подтверждение операций с плагинами переведено на веб-режим (`confirmation: "web"`, с защитой CSRF, same-origin и явной галочкой доверия) без голосового кода с колонки. Все 13 регулярных выражений пакета `internal/plugins` переведены на ленивую компиляцию (`lazyRegexp`), каталог грузится отложенно, проверка нескольких плагинов при старте распараллелена.
- **[`cmd/quasar-bridge/main.go`](cmd/quasar-bridge/main.go), [`cmd/quasar-bridge/diagnostics.go`](cmd/quasar-bridge/diagnostics.go)**
  Мягкий лимит памяти `GOMEMLIMIT=56MiB` (`GOGC=400`), буфер логов панели `256 KiB`, асинхронный прогрев `x509.SystemCertPool()` и `/models` после открытия порта, однократный расчёт `ETag` встроенных файлов панели.

---

## 5. Упаковка, `fast-ntp` и настройка ОС Мини 2

- **[`.github/workflows/ci.yml`](.github/workflows/ci.yml), [`scripts/build-speaker-package.py`](scripts/build-speaker-package.py), [`packaging/speaker/`](packaging/speaker)**
  Сборка релизных архивов переведена на несжатый ELF (без UPX: `32 мс` старт и экономия `15..26 МБ` ОЗУ на Мини 2). Бинарник [`cmd/fast-ntp/`](cmd/fast-ntp) (с повтором через `200 мс` и резервом Cloudflare / Google) автоматически собирается в архив и ставится через `install.sh` в `/data/opt/bin/fast-ntp`. `control.sh` пишет журнал в RAM (`/tmp/quasar-bridge.log`) и сначала проверяет порт по `/proc/net/tcp`.
- **[`tune-mini2.sh`](tune-mini2.sh), [`cmd/quasar-bridge/tune.go`](cmd/quasar-bridge/tune.go), [`docs/mini2-boot-tuning.md`](docs/mini2-boot-tuning.md)**
  Атомарный патчер `-tune` отключает `fluent-bitd`, `monitord`, `traffic_monitor`, синхронизирует CRC споттера и включает `streaming_tts: true`. Скрипт `tune-mini2.sh` патчит `21-unbound.conf` (кэш в `/data/opt/unbound.last.conf`, `do-ip6: no`, `prefetch`, `serve-expired`), `S49chrony` (`-4`), `S00cpufreq` (`tcp_notsent_lowat`, `vfs_cache_pressure`, `bbr`), отключает `power_save` / `bgscan` / `p2p_disabled` и выносит Bluetooth и второстепенные демоны за пределы критического пути загрузки.

### Команды проверки и сборки

```sh
python3 scripts/check-public-tree.py
go test -race -count=1 ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go vet ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go vet -tags "noairplay,nomcp" ./...
```

| Цель `Makefile` | Назначение |
| :--- | :--- |
| `make build-arm64` / `make build-slim-arm64` | Станции `ARM64` (полная и без AirPlay/MCP) |
| `make build-armv7` / `make build-slim-armv7` | 32-битные Станции `ARMv7` |
| `make fast-ntp` / `make qb-fastpath` | Утилиты `<10 мс` NTP и внешней команды fastpath |
| `make build-all` | Сборка всех 5 платформ (`linux`, `darwin`, `windows`) |
