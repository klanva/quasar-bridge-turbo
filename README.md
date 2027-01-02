# Quasar Bridge Turbo

[![Релиз](https://img.shields.io/github/v/release/klanva/quasar-bridge-turbo?display_name=tag&label=%D1%80%D0%B5%D0%BB%D0%B8%D0%B7&color=0D9488)](https://github.com/klanva/quasar-bridge-turbo/releases)
[![Проверки](https://img.shields.io/github/actions/workflow/status/klanva/quasar-bridge-turbo/ci.yml?label=%D0%BF%D1%80%D0%BE%D0%B2%D0%B5%D1%80%D0%BA%D0%B8)](https://github.com/klanva/quasar-bridge-turbo/actions/workflows/ci.yml)
[![Лицензия: Apache 2.0](https://img.shields.io/badge/%D0%BB%D0%B8%D1%86%D0%B5%D0%BD%D0%B7%D0%B8%D1%8F-Apache--2.0-3B82F6.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8.svg)](go.mod)
[![Форк](https://img.shields.io/badge/%D1%84%D0%BE%D1%80%D0%BA-skrashevich%2Fquasar--bridge-6E40C9.svg)](https://github.com/skrashevich/quasar-bridge)

Ускоренный форк **[Quasar Bridge](https://github.com/skrashevich/quasar-bridge)** для рутованных Яндекс Станций.

> **Ветка `beta-0.9` (`v0.9.0-rc1.5`, пререлиз):** собрана поверх ветки `community-plugins` оригинала (`0.9.0`, коммит `376be4a`). Стабильный канал `Latest` остаётся на `v0.8.2.1` в ветке `main`.
>
> Разработчикам: карта архитектуры, изменений по слоям, тестов и сборки лежит в **[DEVELOPMENT.md](DEVELOPMENT.md)**.

Музыку, таймеры, будильники и команды колонки по-прежнему обрабатывает штатный Яндекс. Приветствия, благодарности, время, дату, расчёты и конвертацию единиц колонка отвечает локально без сети. Запросы к OpenAI и ChatGPT идут через встроенный клиент Trojan-TLS с потоковой озвучкой и часовой памятью диалога, так что отдельный VPN на роутере не нужен.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/web-panel-overview-dark.png">
  <img alt="Веб-панель Quasar Bridge Turbo: состояние колонки, модель и сервисы" src="docs/images/web-panel-overview.png">
</picture>

## Живые замеры на Яндекс Станции Мини 2 (`v0.9.0-rc1.2+`)

Стенд: реальная Яндекс Станция Мини 2 (`ARM64`, 238 МБ ОЗУ), подписка ChatGPT (`gpt-6-luna`), встроенный Trojan-TLS (`199 мс` до OpenAI). Время указано от конца вопроса до первого произнесённого слова.

В оригинале `0.9.0` нет локального быстрого слоя и потоковой озвучки: колонка ждёт полный ответ модели плюс `~0.18 с` на синтез речи Яндекса. В Turbo короткие локальные ответы звучат почти сразу (`~0.01 с` за счёт раннего старта), а длинные ответы начинают проговариваться с первой фразы (`+ ~0.18 с` на синтез).

| Повседневный вопрос | Оригинал `0.9.0` | Turbo `0.9.0-rc1.2+` | Экономия |
| :--- | :---: | :---: | :--- |
| «Привет, как дела» | `2.40 с` | **`0.01 с`** | Мгновенно, без облака |
| «Да, я поняла, спасибо» | `1.93 с` | **`0.01 с`** | Мгновенно, без облака |
| «Сколько будет 15 умножить на 17» | `2.22 с` | **`0.18 с`** (`0.01 с` при раннем старте) | Локальный расчёт |
| «Как быстро проснуться утром» | `2.39 с` | **`1.79 с`** | `-0.60 с` (без лишнего поиска) |
| «Почему небо голубое» | `3.36 с` | **`1.61 с`** | В `2.1` раза быстрее |
| «А если кофе нельзя» *(уточнение)* | `2.42 с` | **`1.25 с`** | Почти в `2` раза быстрее |
| «Какая сегодня погода в Санкт-Петербурге» | `4.76 с` | **`2.59 с`** | `-2.17 с` (быстрый веб-поиск) |
| «Главные новости Санкт-Петербурга сегодня» | `13.04 с` | **`4.02 с`** | **В `3.2` раза быстрее (`-9.02 с`)** |
| **Среднее по 8 сценариям** | **`4.06 с`** | **`1.43 с`** | **В `2.8` раза быстрее (`-2.63 с` на вопрос)** |

Старт самого сервиса на живой Мини 2 занимает `32 мс` до открытия порта `127.0.0.1:8443` (против `363 мс` со сжатым UPX бинарником).

## Что умеет `0.9.0-rc1.5`

### Установка плагинов в один клик (включая AirPlay `1.4.0`)
- В веб-панели `:2704` работает каталог расширений сообщества: AirPlay, SoundCloud, YouTube Music, локальный STT и другие ([docs/plugins.md](docs/plugins.md)).
- Установка, обновление, включение и загрузка плагинов подтверждаются прямо в браузере (галочка доверия + кнопка «Установить»), без диктовки трёхзначного голосового кода с колонки.
- Голосовые команды установленных плагинов («Включи AirPlay», «Отключи AirPlay», «Включи эйрплей») срабатывают с приоритетом над общими правилами Яндекса и не запускают музыку вместо приёмника.

### Быстрые ответы на каждый день
- **Быстрый веб-поиск без лишнего обдумывания.** При включённом `web_search` запросы сразу идут с минимально нужным усилием (`effort: low`) и компактным поиском (`search_context_size: low`, `text.verbosity: low`). Это убирает скрытые многосекундные паузы на размышления и сокращает поиск новостей с `13 с` до `4 с`.
- **Умный пропуск веб-поиска (включён по умолчанию).** Обычные реакции, советы, кулинария и школьные знания отвечают напрямую без прицепления инструмента поиска (экономя тысячи скрытых токенов и `1..2 с` на каждом вопросе). Все запросы про новости, погоду, цены, расписания, даты, бренды и события гарантированно идут с веб-поиском. Тумблер доступен в веб-панели `:2704`.
- **Локальный слой без интернета.** Приветствия, составные благодарности («Да, я поняла, спасибо»), время, дата, день недели, дни до Нового года, арифметика, проценты, корни, конвертер единиц, монетка, кубик и статус моста отвечают локально с кэшированием аудио в RAM.
- **Плавная потоковая озвучка и чистый первый слог.** Колонка начинает говорить с первой фразы без паузы перед вторым предложением, не обрывает речь на `**жирном тексте**` и сносках `[1]`, вырезает punycode-домены `.рф` (`xn--...`) из ссылок веб-поиска, не отрезает начало фразы после тишины и мгновенно прерывает старый ответ при новом обращении «Алиса». Тумблер фраз ожидания («Секундочку») по умолчанию выключен.
- **Умный автошёпот без ложных срабатываний на шуме.** Детектор работает даже при играющей музыке (анализирует чистый пост-споттерный поток и игнорирует одиночные щелчки через `p98`), но не уходит в шёпот от шипения мультиварки, чайника или гула вытяжки (динамический порог `noise * 4`, проверка контраста, спектрального наклона `r1` и звонких гласных).
- **Быстрый подхват после голого «Алиса».** Если позвать «Алиса» без продолжения (или сказать «Алиса» в конце фразы), колонка коротко откликается («Да, слушаю?») и держит микрофон открытым даже при выключенном `listen_after_reply` и играющей музыке, без ложных срабатываний на обычных фразах.
- **Стабильный встроенный Trojan-TLS и связная память диалога на 1 час.** Туннель держит прогретое HTTP/2 соединение без ложных обрывов на паузах и не блокирует первый вопрос после перезагрузки. Яндекс всегда ходит напрямую, а его справочные ответы (вроде погоды) сохраняются в контексте диалога для последующих уточнений к модели. Диалог хранит `40` пар реплик (`16 КБ`) и восстанавливается из журнала в фоне после старта.

### Быстрая загрузка и бережное отношение к флеш-памяти Мини 2
- Релизный бинарник собирается без UPX: процесс запускается за `32 мс` и не держит `15..26 МБ` лишней невыгружаемой памяти в ОЗУ.
- Утилита `fast-ntp` (с повторной отправкой пакетов и резервными IPv4 серверами Cloudflare и Google) входит прямо в пакет установки и ставится автоматически.
- Журнал сервиса по умолчанию пишется в RAM (`/tmp/quasar-bridge.log`), не изнашивая флеш-память NAND.
- Мастер [`tune-mini2.sh`](tune-mini2.sh) настраивает 10-полосный эквалайзер, ZRAM `128 МБ`, ускоренную загрузку Мини 2 (кэш `unbound`, `chronyd -4`, отложенный Bluetooth, чистка `fluent-bitd` / `monitord` / `traffic_monitor`), турбо-конфиг и Trojan-TLS ([docs/mini2-boot-tuning.md](docs/mini2-boot-tuning.md)).

<details>
<summary>Скриншоты веб-панели</summary>

![Настройки Bridge](docs/images/web-panel-settings.png)
![Правила маршрутизации и проверка фраз](docs/images/web-panel-routing.png)
![Каталог расширений](docs/images/web-panel-plugin-catalog.png)
![Аккаунт ChatGPT и выбор модели](docs/images/web-panel-chatgpt-model.png)

</details>

## Установка пререлиза `v0.9.0-rc1.5`

Стабильный установщик по умолчанию тянет последний релиз (`Latest`, сейчас это `v0.8.2.1` на ветке `main`). Чтобы поставить пререлиз `v0.9.0-rc1.5` с ветки `beta-0.9`, передайте `QUASAR_RELEASE_URL`:

```sh
curl -fsSL -o /tmp/install-quasar-bridge.sh \
  https://raw.githubusercontent.com/klanva/quasar-bridge-turbo/beta-0.9/install.sh \
  && QUASAR_RELEASE_URL=https://github.com/klanva/quasar-bridge-turbo/releases/download/v0.9.0-rc1.5 \
  sh /tmp/install-quasar-bridge.sh root@SPEAKER_IP -p 2222
```

*(На Windows запускайте из Git Bash или WSL; замените `SPEAKER_IP` на локальный IP колонки.)*

После установки веб-панель доступна по адресу `http://SPEAKER_IP:2704/diagnostics/`.

Опциональная настройка Мини 2, турбо-конфиг и Trojan-TLS:

```sh
curl -fsSL -o /tmp/tune-mini2.sh \
  https://raw.githubusercontent.com/klanva/quasar-bridge-turbo/beta-0.9/tune-mini2.sh \
  && QUASAR_RELEASE_URL=https://github.com/klanva/quasar-bridge-turbo/releases/download/v0.9.0-rc1.5 \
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

Возврат на стабильную версию `v0.8.2.1` выполняется обычным запуском `install.sh` без `QUASAR_RELEASE_URL`. Полный откат к штатной Алисе голосом (*«Алиса, аварийный откат квазар бридж»*) или по SSH (выполняйте `rollback` до `uninstall.sh`):

```sh
sh /data/opt/quasar-bridge/app/control.sh rollback && reboot
# после проверки, что штатная Алиса отвечает:
sh /data/opt/quasar-bridge/app/uninstall.sh
```

</details>

## Совместимость и документация

| Модель Станции | Архитектура | Пакет | Примечание |
| :--- | :---: | :--- | :--- |
| **Яндекс Станция Мини 2 / Мини 3** | `ARM64` | `quasar-bridge-linux-arm64.tar.gz` | Есть [гайд настройки Мини 2](docs/mini2-boot-tuning.md) (`--boot` только для `Mini 2 revf-uni`) |
| **Яндекс Станция Лайт (`yandexmicro`)** | `ARM64` | `quasar-bridge-linux-arm64.tar.gz` | 64-битное ядро `aarch64`, `~244 МБ` ОЗУ, `256 МБ` NAND (`GOMEMLIMIT=40MiB` автоматически) |
| **Яндекс Станция Лайт 2 (`plum`)** | `ARM64` | `quasar-bridge-linux-arm64.tar.gz` | `root` через factory retail CA (`hackalice.me`), автоопределение CA в `/certs/` |
| **Яндекс Станция 2 / Миди** | `ARM64` | `quasar-bridge-linux-arm64.tar.gz` | Плагины, MCP, Trojan-TLS |
| **Макс / Мини 1 / 32-битные** | `ARMv7` | `quasar-bridge-linux-armv7.tar.gz` | 32-битная сборка и `fast-ntp` |

Документация в репозитории:
- **[DEVELOPMENT.md](DEVELOPMENT.md)**: инженерная карта `0.9.0 Turbo`, файлы по слоям, команды проверки и сборки.
- **[CHANGELOG.md](CHANGELOG.md)**: история изменений (`0.9.0-rc1.5`, `0.9.0-rc1.4`, `0.9.0-rc1.3`, `0.9.0-rc1.2`, `0.9.0-rc1.1`, `0.8.2.1`, `0.8.2`).
- **[docs/plugins.md](docs/plugins.md)** и **[docs/platform-plugins.md](docs/platform-plugins.md)**: плагины сообщества и Platform API.
- **[docs/classifier.md](docs/classifier.md)** и **[docs/streaming-tts.md](docs/streaming-tts.md)**: каскады классификации и потоковая озвучка.
- **[docs/fastpath-command.md](docs/fastpath-command.md)** и **[docs/routing-commands.md](docs/routing-commands.md)**: `qb-fastpath` и внешние команды маршрутизации.

## Благодарности и лицензия

Основа проекта и [Wiki](https://github.com/skrashevich/quasar-bridge/wiki) принадлежат **[skrashevich/quasar-bridge](https://github.com/skrashevich/quasar-bridge)**.

Лицензия: [Apache License 2.0](LICENSE) · [NOTICE](NOTICE) · [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES). Плагин AirPlay использует AAC-декодер `go-aac` под LGPL-3.0 и ALAC-декодер `saprobe-alac` под Apache-2.0.
