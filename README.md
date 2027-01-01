# Quasar Bridge Turbo

[![Релиз](https://img.shields.io/github/v/release/klanva/quasar-bridge-turbo?display_name=tag&label=%D1%80%D0%B5%D0%BB%D0%B8%D0%B7&color=0D9488)](https://github.com/klanva/quasar-bridge-turbo/releases)
[![Проверки](https://img.shields.io/github/actions/workflow/status/klanva/quasar-bridge-turbo/ci.yml?label=%D0%BF%D1%80%D0%BE%D0%B2%D0%B5%D1%80%D0%BA%D0%B8)](https://github.com/klanva/quasar-bridge-turbo/actions/workflows/ci.yml)
[![Лицензия: Apache 2.0](https://img.shields.io/badge/%D0%BB%D0%B8%D1%86%D0%B5%D0%BD%D0%B7%D0%B8%D1%8F-Apache--2.0-3B82F6.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8.svg)](go.mod)
[![Форк](https://img.shields.io/badge/%D1%84%D0%BE%D1%80%D0%BA-skrashevich%2Fquasar--bridge-6E40C9.svg)](https://github.com/skrashevich/quasar-bridge)

Ускоренный форк **[Quasar Bridge](https://github.com/skrashevich/quasar-bridge)** для рутованных Яндекс Станций.

> **Ветка `beta-0.9` (`v0.9.0-rc1.1`, пререлиз):** собрана поверх ветки `community-plugins` оригинала (`0.9.0`, коммит `376be4a`). Стабильный канал `Latest` остаётся на `v0.8.2.1` в ветке `main`.
>
> Разработчикам: карта архитектуры, изменений по слоям, тестов и сборки вынесена в **[DEVELOPMENT.md](DEVELOPMENT.md)**.

Музыку, таймеры, будильники и погоду обрабатывает штатный Яндекс. Время, дату, арифметику, конвертацию единиц и приветствия колонка обрабатывает локально за микросекунды без облака. Запросы к OpenAI и ChatGPT идут через встроенный клиент Trojan-TLS с потоковой озвучкой и часовой памятью диалога, так что отдельный VPN на роутере не нужен.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/web-panel-overview-dark.png">
  <img alt="Веб-панель Quasar Bridge Turbo: состояние колонки, модель и сервисы" src="docs/images/web-panel-overview.png">
</picture>

## Сравнение с оригиналом `0.9.0` (`376be4a`)

Стенд: `windows/amd64`, `Intel Core i5-12450H`, `Go 1.27.5`, медианы по 5 прогонам (`count=5`, один и тот же набор из 44 бенчмарков через `-overlay`). Замеры на реальном процессоре `Cortex-A53` Яндекс Станции Мини 2 будут добавлены после прогона на устройстве.

| Узел | Оригинал `0.9.0` (`376be4a`) | `0.9.0 Turbo` (`beta-0.9`) | Прирост |
| :--- | :--- | :--- | :--- |
| **N-gram классификатор (длинная фраза)** | `44 599 нс` · `19 288 Б` · `16` алл. | `3 357 нс` · `0 Б` · `0` алл. | **13.29×**, `0` аллокаций |
| **N-gram классификатор (средняя фраза)** | `11 799 нс` · `4 792 Б` · `13` алл. | `954.4 нс` · `0 Б` · `0` алл. | **12.36×**, `0` аллокаций |
| **Оценка простоты запроса (`SimpleHit`)** | `7 951 нс` · `2 456 Б` · `12` алл. | `707.6 нс` · `0 Б` · `0` алл. | **11.24×**, `0` аллокаций |
| **Правило умного дома (`home_devices`)** | `7 108 нс` · `112 Б` · `3` алл. | `1 255 нс` · `48 Б` · `1` алл. | **5.66×** + фикс ложных срабатываний |
| **Решение по правилу (`EngineDecideRule`)** | `10 809 нс` · `742 Б` · `15` алл. | `3 415 нс` · `448 Б` · `9` алл. | **3.17×** |
| **Запись диалога (`StartCommit`)** | `2 100 нс` · `5 392 Б` · `8` алл. | `692.1 нс` · `1 632 Б` · `3` алл. | **3.03×** |
| **Каскад с n-gram (`CascadeBuiltinHit`)** | `21 261 нс` · `5 967 Б` · `30` алл. | `7 184 нс` · `760 Б` · `12` алл. | **2.96×** |
| **Акустика шёпота (2 с речи)** | `3.995 мс` · `12 096 Б` · `18` алл. | `2.340 мс` · `0 Б` · `0` алл. | **1.71×**, `0` аллокаций |
| **Разбор SSE потока (80 дельт)** | `69 052 нс` · `14 635 Б` · `314` алл. | `44 144 нс` · `3 903 Б` · `112` алл. | **1.56×**, `-73%` байт |
| **Упаковка Ogg Opus (50 пакетов)** | `12 462 нс` · `20 152 Б` · `13` алл. | `10 756 нс` · `6 464 Б` · `6` алл. | **1.16×**, `-68%` байт |
| **Локальный fastpath (Turbo)** | нет (уходит в облако или n-gram) | `1.66-4.80 мкс` · `88-286 Б` | `<1 мс` без сети |

Размер бинарника `linux/arm64` (`-trimpath -ldflags="-s -w"`, без UPX):
- Оригинал `0.9.0` (`376be4a`): `25.63 MiB` (`26 869 920` Б).
- `0.9.0 Turbo` полная сборка: `26.44 MiB` (`27 721 888` Б, `+3.17%`).
- `0.9.0 Turbo` `slim` (`-tags "noairplay,nomcp"`): `24.88 MiB` (`26 083 488` Б, `-2.93%`).

## Что входит в `0.9.0-rc1.1`

### База оригинала `0.9.0`
- **Каталог расширений в веб-панели:** установка плагинов сообщества (AirPlay, SoundCloud, YouTube Music, локальный STT и другие) из каталога, GitHub или локальных файлов ([docs/plugins.md](docs/plugins.md)). Приёмник AirPlay вынесен в отдельный плагин, существующие настройки мигрируют по `identity.json`.
- **Platform API:** подключение внешних адаптеров для колонок без Алисы ([docs/platform-plugins.md](docs/platform-plugins.md)), собственные слова активации и именованные музыкальные запросы.
- **Каскад классификаторов и n-gram:** локальный классификатор `builtin` на n-граммах, плагины классификации, LLM-этап, кэш маршрутов и автоподбор `reasoning_effort` ([docs/classifier.md](docs/classifier.md)).
- **Адаптивный стриминг TTS:** ранняя озвучка ответов с учётом темпа речи и границ предложений ([docs/streaming-tts.md](docs/streaming-tts.md)).

### Что добавляет и исправляет Turbo
- **Локальный fastpath до классификатора (`<1 мс`).** Время, дата, день недели, дни до Нового года, арифметика, проценты, корни, конвертация единиц, монетка, кубик, статус моста, голое обращение *«Алиса»* и составные приветствия (*«привет как дела»*) отвечают локально раньше n-gram и облака. Отдельно собирается бинарник `qb-fastpath` ([docs/fastpath-command.md](docs/fastpath-command.md)).
- **Фикс первого слога и стабильный стриминг.** В начало Ogg Opus потока добавляется `80 мс` тишины, стартовый буфер прогресса поднят до `220 мс`, а подкачка тишины привязана к реальным часам (`+260 мс` упреждения). Стриминг TTS больше не обрывается на жирной разметке `**bold**` и ссылках веб-поиска `[1]`.
- **Тумблер фраз ожидания (`search_cues`).** По умолчанию выключен: во время поиска колонка молчит и сразу озвучивает ответ. При включении в веб-панели `:2704` (или `QUASAR_SEARCH_CUES=1`) проигрываются 22 короткие фразы ожидания по кругу с кэшированием в ОЗУ и пропуском в шёпоте.
- **Память диалога на 1 час (`40` пар / `16 КБ`).** При старте свежие реплики подгружаются в фоне из хвоста (`<= 256 КБ`) существующего журнала без лишней записи на флеш-память. Если играет трек или пауза между репликами составила от 3 минут, модель получает короткую несохраняемую пометку.
- **Кэш промпта, Trojan-TLS и автоподбор усилий.** Стабильный порядок ключей JSON (`json.Deterministic(true)`) и сортировка инструментов сохраняют префиксный кэш OpenAI. Для скрытых моделей вроде `gpt-6-luna` работает каталог усилий, а несовместимость `web_search` больше не портит `EffortCache`. Встроенный клиент Trojan-TLS пускает OpenAI через туннель, а Яндекс оставляет напрямую; доступен параметр `QUASAR_CHATGPT_TCP_MSS` (`536..1460`).
- **Обновлённая русская веб-панель (`:2704`).** Блок «Скорость и туннель» показывает p50/p95 до первого слова и первого звука, статус туннеля, реальную долю кэша промпта в токенах (`Кеш промпта`), 6 переключателей без перезапуска и чипы по последним запросам. Переведены режимы рассуждения, ошибки API, источники маршрута и языки STT; выровнены карточки каталога, иконки меню (SVG 18×18) и контраст в тёмной теме.
- **Настройка Яндекс Станции Мини 2 (`-tune` и `tune-mini2.sh`).** Команда `-tune bridge-config` записывает актуальный системный промпт без повторов и лишних встречных вопросов, включает `llm_prompt_cache: true` и оставляет `listen_after_reply: false`. Мастер [`tune-mini2.sh`](tune-mini2.sh) умеет ставить 10-полосный эквалайзер, ZRAM и быстрый старт (`fast-ntp`, подробнее в [docs/mini2-boot-tuning.md](docs/mini2-boot-tuning.md)).

<details>
<summary>Скриншоты разделов панели</summary>

![Настройки Bridge](docs/images/web-panel-settings.png)
![Правила маршрутизации и проверка фраз](docs/images/web-panel-routing.png)
![Каталог расширений](docs/images/web-panel-plugin-catalog.png)
![Аккаунт ChatGPT и выбор модели](docs/images/web-panel-chatgpt-model.png)

</details>

## Установка пререлиза `v0.9.0-rc1.1`

Стабильный установщик по умолчанию тянет последний релиз (`Latest`, сейчас `v0.8.2.1`). Чтобы поставить пререлиз `v0.9.0-rc1.1` с ветки `beta-0.9`, передайте `QUASAR_RELEASE_URL`:

```sh
curl -fsSL -o /tmp/install-quasar-bridge.sh \
  https://raw.githubusercontent.com/klanva/quasar-bridge-turbo/beta-0.9/install.sh \
  && QUASAR_RELEASE_URL=https://github.com/klanva/quasar-bridge-turbo/releases/download/v0.9.0-rc1.1 \
  sh /tmp/install-quasar-bridge.sh root@SPEAKER_IP -p 2222
```

*(На Windows запускайте из Git Bash или WSL; замените `SPEAKER_IP` на локальный IP колонки.)*

После установки откройте `http://SPEAKER_IP:2704/diagnostics/`.

Опциональная настройка Мини 2, турбо-конфиг и Trojan-TLS:

```sh
curl -fsSL -o /tmp/tune-mini2.sh \
  https://raw.githubusercontent.com/klanva/quasar-bridge-turbo/beta-0.9/tune-mini2.sh \
  && QUASAR_RELEASE_URL=https://github.com/klanva/quasar-bridge-turbo/releases/download/v0.9.0-rc1.1 \
  sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222
```

Флаги без меню: `--eq`, `--memory`, `--boot` (только Мини 2 `revf-uni`), `--bridge`, `--trojan`, `--status`, `--rollback`.

<details>
<summary>Ручная настройка Trojan-TLS, диагностика и откат</summary>

Переменные в `/data/opt/quasar-bridge/runtime.env` на колонке:

```sh
QUASAR_TROJAN_ADDR="your-vps.example.com:2083"
QUASAR_TROJAN_PASSWORD="your-trojan-password"
QUASAR_TROJAN_SNI="your-vps.example.com"

# Необязательно (по умолчанию берётся часовой пояс колонки)
QUASAR_WEB_SEARCH_COUNTRY="RU"
QUASAR_WEB_SEARCH_CITY="Moscow"
QUASAR_WEB_SEARCH_TZ="Europe/Moscow"
```

Диагностика на колонке:

```sh
pkg=/data/opt/quasar-bridge/app
sh "$pkg/control.sh" status
sh "$pkg/control.sh" logs
sh "$pkg/control.sh" check
sh "$pkg/control.sh" check-backends
```

Возврат на стабильную версию `v0.8.2.1` делается обычным запуском `install.sh` без `QUASAR_RELEASE_URL`. Полный откат к штатной Алисе голосом (*«Алиса, аварийный откат квазар бридж»*) или по SSH (выполняйте `rollback` до `uninstall.sh`):

```sh
sh /data/opt/quasar-bridge/app/control.sh rollback && reboot
# после проверки, что штатная Алиса отвечает:
sh /data/opt/quasar-bridge/app/uninstall.sh
```

</details>

## Совместимость и документация

| Модель Станции | Архитектура | Сборка | Примечание |
| :--- | :---: | :--- | :--- |
| **Яндекс Станция Мини 2** | `ARM64` | `build-arm64` или `slim` | Есть [гайд настройки Мини 2](docs/mini2-boot-tuning.md) |
| **Яндекс Станция 2 / Миди** | `ARM64` | `build-arm64` | Плагины, MCP, Trojan-TLS |
| **Яндекс Станция Лайт** | `ARM64` | `build-slim-arm64` | Сборка без AirPlay и MCP |
| **Макс / Мини 1 / 32-битные** | `ARMv7` | `build-armv7` или `slim` | 32-битная сборка и `fast-ntp` |

Документация в репозитории:
- **[DEVELOPMENT.md](DEVELOPMENT.md)**: инженерная карта `0.9.0 Turbo`, файлы по слоям, команды проверки и бенчмарков.
- **[CHANGELOG.md](CHANGELOG.md)**: список изменений по версиям (`0.9.0-rc1.1`, `0.8.2.1`, `0.8.2`).
- **[docs/plugins.md](docs/plugins.md)** и **[docs/platform-plugins.md](docs/platform-plugins.md)**: плагины сообщества и Platform API.
- **[docs/classifier.md](docs/classifier.md)** и **[docs/streaming-tts.md](docs/streaming-tts.md)**: каскады классификации и потоковая озвучка.
- **[docs/fastpath-command.md](docs/fastpath-command.md)** и **[docs/routing-commands.md](docs/routing-commands.md)**: `qb-fastpath` и внешние команды маршрутизации.

## Благодарности и лицензия

Основа проекта и [Wiki](https://github.com/skrashevich/quasar-bridge/wiki) принадлежат **[skrashevich/quasar-bridge](https://github.com/skrashevich/quasar-bridge)**.

Лицензия: [Apache License 2.0](LICENSE) · [NOTICE](NOTICE) · [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES). Плагин AirPlay использует AAC-декодер `go-aac` под LGPL-3.0 и ALAC-декодер `saprobe-alac` под Apache-2.0.
