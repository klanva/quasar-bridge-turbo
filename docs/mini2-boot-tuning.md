# Настройка Яндекс Станции Мини 2: звук, ОЗУ и старт за `6.93 с`

> **Важно:** этот набор — **отдельная, необязательная настройка ОС колонки** для рутованной **Яндекс Станции Мини 2** (`axg_mini2_revf-uni`, Linux 4.9, 4× Cortex-A53 1200 МГц, 238 МБ ОЗУ, SLC NAND UBIFS, Unisoc `uwe5621`).
> Сам `Quasar Bridge Turbo` работает на любой поддерживаемой Станции и без этих правок ОС.

## Автоматическая установка в одну команду (без ручного редактирования файлов)

Вам **не нужно** править JSON или `init.d`-скрипты руками. Запустите интерактивный мастер [`tune-mini2.sh`](../tune-mini2.sh) с компьютера по SSH (macOS, Linux или Windows Git Bash / WSL):

```sh
curl -fsSL -o /tmp/tune-mini2.sh \
  https://raw.githubusercontent.com/klanva/quasar-bridge-turbo/main/tune-mini2.sh \
  && sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222
```

Что делает мастер автоматически:
1. Перед первым изменением **сохраняет резервную копию всех заводских файлов** в `/data/opt/backup/mini2-orig/` (при повторных запусках оригиналы не перезаписываются).
2. Проверяет модель платы по `/proc/device-tree/amlogic-dt-id` — пакет быстрой загрузки (`--boot`) разрешён **строго на `axg_mini2_revf-uni`**, чтобы случайно не поставить его на другую Станцию.
3. Правит `quasar.cfg`, `launch.json` и `config.json` через встроенный в `quasar-bridge` атомарный JSON-патчер (`-tune`), проверяет каждый shell-скрипт через `sh -n` и гарантированно возвращает корневую ФС `/` обратно в режим `ro`.
4. Скачивает и проверяет по SHA-256 бинарник `fast-ntp` с компьютера (на колонке не нужны `python3`, `git`, `scp` или компилятор Go).

### Выбор отдельных модулей (или полный откат)

```sh
# Только 10-полосный Hi-Fi эквалайзер (F32LE, ФВЧ 55 Гц + мягкий компрессор)
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --eq

# Только память (+23 МБ ОЗУ, 128 МБ ZRAM, чистка телеметрии и градиент кольца)
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --memory

# Только быстрый старт (66.3 с -> 6.93 с, только revf-uni)
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --boot

# Турбо-конфиг Bridge + настройка Trojan-TLS (работает на любых Станциях)
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --bridge --trojan

# Проверить текущее состояние (ОЗУ, ZRAM, EQ, телеметрия, fast-ntp, Bridge)
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --status

# Вернуть только заводской эквалайзер
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --eq-stock

# Полный откат всех системных файлов к заводским + bootdelay=1
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --rollback
```

---

## Зачем это вообще делать

На заводских конфигах Мини 2 при включении в розетку тратит от **30 до 66 секунд** до момента, когда загораются кнопки и споттер «Алиса» начинает слушать голос:

| Этап запуска (`/proc/uptime`) | Сток с багом `chronyd` | Сток без бага NTP | После оптимизации |
| :--- | :---: | :---: | :---: |
| Задержка U-Boot (`bootdelay`) | `1.00 с` | `1.00 с` | **`0.00 с`** *(аппаратная кнопка восстановления работает)* |
| Появление `wlan0` (Unisoc Wi-Fi) | `4.38 с` | `4.38 с` | **`3.21 с`** |
| IP-адрес (`dhcpcd`) + точное время (`fast-ntp`) | `~11.5–45 с` | `~11.5 с` | **`3.90 с`** |
| Прогрузка `maind --platformd` до `main()` | `7.66 с` | `7.66 с` | **`4.54 с`** |
| Подтверждение интернета (`Generate204: OK`) | `~18–20 с` | `9.23 с` | **`5.40 с`** |
| Споттер «Алиса» слышит (`onPhraseSpotterBegin`) | `~66 с` | `~29 с` | **`6.45 с`** |
| Кнопки разблокированы + полная готовность | **`66.3 с`** | **`29.7 с`** | **`6.93 с`** *(~`7.5–8.3 с` от розетки)* |

Все штатные функции — **Яндекс Музыка, Bluetooth-колонка (`bluealsa` + `bluetoothd`), часы, кнопки, будильники, `SSH`, `ADB` и аппаратный `watchdog`** — полностью сохраняются.

---

## Правило №0: резервная копия

Перед любыми изменениями корневой ФС (`/`) скопируйте все оригиналы на раздел `/data`, который не затрагивается при `remount`:

```sh
mkdir -p /data/opt/backup/boot-orig
cp -a \
  /etc/fstab /etc/dhcpcd.conf /etc/chrony.conf \
  /etc/init.d/rcS /etc/init.d/S00hostname /etc/init.d/S10mdev \
  /etc/init.d/S40wifi /etc/init.d/S45tas58xx /etc/init.d/S49chrony \
  /etc/init.d/S61leds_brightness /etc/init.d/S70dac-init /etc/init.d/S70unbound \
  /lib/dhcpcd/dhcpcd-hooks/21-unbound.conf \
  /system/vendor/quasar/quasar.cfg /system/vendor/quasar/launch.json \
  /system/vendor/quasar/onboot.sh /system/vendor/quasar/chrony-status \
  /data/opt/backup/boot-orig/
```

После каждой правки проверяйте все shell-скрипты через `sh -n`, JSON-файлы на валидность, выполняйте `sync` и обязательно возвращайте корень в режим только для чтения (`mount -o remount,ro /`).

---

## Что именно даёт ускорение (по слоям)

### 1. Разгон CPU и UBIFS `bulk_read` (`−0.4…0.7 с`)
- **`S00cpufreq`:** фиксирует `performance` (`1200 MHz`) с первой секунды загрузки (при питании от розетки температура держится на `46–47 °C`) и перемонтирует корень с `noatime,bulk_read` (оставляя `ro`), а `/bkupgrade` — с `noatime,bulk_read`.
- Ядро уже собрано с `ubifs_tnc_bulk_read`, но без флага `bulk_read` при загрузке делает `22 000+` мелких чтений по ~2 КБ вместо пакетного чтения.

### 2. Убираем пустые задержки в раннем `init` (`−1.0 с`)
- **`S00hostname`:** вместо запуска C++-утилиты `device_id` (`~180 мс` и чтение `unifykey`) читаем `androidboot.deviceid` и `androidboot.localization` прямо из `/proc/cmdline` на чистом `ash` (`<3 мс`).
- **`S10mdev`:** вместо `find /sys/ -name modalias | sort -u | modprobe -abq` (`~600 мс` обхода 86 устройств ради 3 модулей) загружаем напрямую `modprobe -abq aml_info leds_is31fl32xx snd_soc_sy6045s`, а ветку Wi-Fi/DHCP запускаем сразу после `S01rw-dirs`.
- **Пропуск неиспользуемого на `revf-uni`:** `S45tas58xx` (на плате стоит ES8156 + SY6045S, а не TAS5825M — экономит до `3 с`), `S61leds_brightness` (если нет дисплея часов на `0-003f`), пустые проходы `S02sysctl` и `S60touch_buttons_settings`.

### 3. Мгновенный Wi-Fi, `dhcpcd` и `<10 мс` NTP (`−6…40 с`)
- **Одноканальный старт Wi-Fi с откатом (`S40wifi`):** запоминаем последнюю рабочую частоту в `/data/opt/last_wifi_freq` и передаём `wpa_supplicant` временный оверлей `-I /tmp/wpa_fast.conf` (`freq_list=<freq>`). Скан занимает `~0.4 с` вместо `4.0 с`. Сразу после подключения — или через `1.8 с`, если канал/роутер сменился — фоновый скрипт сбрасывает ограничение (`wpa_cli set freq_list ""`) и запускает полный скан всех каналов.
- **Пропуск лишнего цикла `wifi_power 1` (`−0.45 с`):** драйвер `uwe5621_bsp_sdio` сам поднимает SDIO; если за `2.0 с` интерфейс `wlan0` не появился, скрипт автоматически откатывается на штатный `/usr/bin/wifi_power 1`.
- **`dhcpcd` (`−1.0 с`):** в `/etc/dhcpcd.conf` добавляем `nodelay`, `noarp`, `ipv4only`, `noipv4ll`, `noipv6`, `noipv6rs`, `nohook 30-hostname` — убираем случайную RFC-паузу перед запросом IP, сохраняя 100% совместимость с любым роутером.
- **Мгновенный NTP (`cmd/fast-ntp` + `chronyd -4`):** бинарник `fast-ntp` (собирается командой `make fast-ntp`) при получении IP параллельно опрашивает 3 прямых IPv4 NTP-сервера Яндекса + `ntp.yantp.net`, выставляет системные часы за **`<10 мс`** и ставит маркер `/tmp/fast_ntp_synced`. Сразу следом в фоне включается `chronyd -4` (`online` + `burst 4/4`) и спокойно держит `Stratum 3` с точностью `<0.1 мс`. В `/system/vendor/quasar/chrony-status` добавляем флаг `-n` (убирает 2-секундное зависание на обратном DNS) и мгновенную проверку маркера.
- **DNS без двойного перезапуска (`S70unbound` + `21-unbound.conf`):** кэшируем рабочий `unbound.conf` в `/data/opt/unbound.last.conf` (с `module-config: "iterator"`, `do-ip6: no`, `prefetch: yes`, `serve-expired: yes`) и не сносим его при `PREINIT`/`NOCARRIER`. При получении IP в фоне прогреваем `scbh.yandex.net`, `quasar.yandex.net` и `uniproxy.alice.yandex.net` (`−512 мс` на промахе кэша роутера).

### 4. Развод NAND-шторма и зачистка раздутий в `maind` (`−3.1 с`)
- **Убираем 4-й `maind` из `onboot.sh`:** штатный `q save-last-monotonic-time` запускал четвёртый 20-мегабайтный экземпляр `maind` ради копирования одного файла — меняем на `cp /data/quasar/data/monotonic_time /tmp/power_off_timestamp`.
- **Чистый NAND для `platformd`:** в `rcS` убираем синхронное ожидание `wpa_supplicant.pid`, чтобы `S99quasar` стартовал сразу (`~3.2 с`). В `launch.json` держим все демоны на `"order": 0` (не ставьте `"order": 1` — `quasar_launcher2` ждёт завершения предыдущей группы!), даём `platformd` `"priority": -5`, а `mediad` (`+2.2 с`, `nice 10`), `telemetry` (`+3.5 с`, `nice 15`), `quasar-bridge` (`+3.8 с`, `nice 0`), `bluealsa`/`dropbear`/`adbd` разводим по очереди. Для микшера ALSA добавляем односэмпловый прогрев `aplay -s 1 /dev/zero` в `S70dac-init`.
- **Чистка `quasar.cfg`:**
  - `patterns.LOGS` → `"${TMP}/daemons_logs"` и уровень логирования **`"warn"`** *(именно `"warn"`, а не `"warning"`!)* + `Minidump.enabled: false` — логи в RAM уменьшаются на **96%** (`168 КБ → 6 КБ`) и не изнашивают NAND.
  - Синхронизация `fallbackModels.spotter["activation/alisa"]` с актуальным CRC модели — убирает тройную загрузку и выброс старой 1.1 МБ модели.
  - `bio_capability.enabled: false`, `smart_volume.enabled: false`, `audiod.brokenMicDetector.enabled: false`, `iot.providers.Matter: false`, `matter.ota.enabled: false` — экономит `~300–500 мс` на старте и ~3% фонового CPU.

### 5. Финальный штрих: U-Boot `bootdelay=0` (`−1.0 с`)
Выполнять **только после** проверки всех Linux-правок и проверки, что `yandex_io_check_boot_mode` присутствует в `bootcmd`:

```sh
fw_printenv bootdelay bootcmd   # убедитесь, что в bootcmd есть yandex_io_check_boot_mode
fw_setenv bootdelay 0
```

---

## Дополнительно для Мини 2: звук (Hi-Fi эквалайзер) и память (`+23 МБ` ОЗУ + ZRAM)

### 10-полосный Hi-Fi эквалайзер (`F32LE`)
В `/system/vendor/quasar/quasar.cfg` (ключ `audioclient.controller.playbackParams.common.gstProperties.VOLUME_EQUALIZER`) стандартную цепочку GStreamer мастер `tune-mini2.sh --eq` заменяет на 32-битный тракт с отсечкой инфразвука на `55 Гц` (убирает гул и хрип на высокой громкости), запасом по уровню `0.80`, 10-полосной АЧХ под компактный динамик Мини 2 и мягким компрессором:

```text
volume name=equalizer-preamp ! equalizer-nbands name=equalizer ! audioconvert ! audio/x-raw,format=F32LE ! audiocheblimit mode=high-pass cutoff=55 poles=4 ! volume volume=0.80 ! equalizer-10bands band0=-3.0 band1=1.6 band2=2.8 band3=-1.8 band4=-0.8 band5=0.5 band6=1.4 band7=1.8 band8=2.4 band9=2.0 ! audiodynamic mode=compressor characteristics=soft-knee threshold=0.80 ratio=0.50 ! audioconvert ! audio/x-raw,format=S16LE
```

### Зачистка системного балласта и `128 МБ` ZRAM
- **Отключение `maind --telemetry` в `launch.json`:** освобождает **`+23 МБ` ОЗУ** (ощутимый запас при 238 МБ на плате) без влияния на голос, музыку и локальную диагностику.
- **Сжатый своп в ОЗУ (`S02zram`):** `128 МБ` ZRAM на алгоритме `lzo` с `vm.swappiness=10` (под BusyBox используется `/sbin/swapon /dev/zram0` без флага `-p`).
- **Чистка телеметрии в `quasar.cfg` (`62 КБ → 49 КБ`):** отключение 8-канального отладочного дампа `audiosender`, фоновых записей `teleme3d.persistentBatcher` в NAND, `fluent-bitd`, `monitord`, `traffic_monitor` и всех `Minidump`; добавление `"activation"` в `onlineSpotterValidationDisabledTypes`, увеличение `vinsRequestTimeout` до `60000` и включение градиентной подсветки кольца (`useGradientPattern: true`).

---

## Полный откат

Одной командой с компьютера (восстанавливает все файлы из `/data/opt/backup/mini2-orig/`, удаляет `S02zram` и `15-chrony-sync`, возвращает `bootdelay=1` и переводит `/` обратно в `ro`):

```sh
sh /tmp/tune-mini2.sh root@SPEAKER_IP -p 2222 --rollback
```
