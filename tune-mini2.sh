#!/bin/sh
# Interactive tuner & one-command installer for Yandex Station Mini 2
# (Hi-Fi 10-band EQ, +23 MB RAM & 128 MB ZRAM, 6.93s fast boot, Turbo config & Trojan-TLS).
# Run from a computer over SSH: sh tune-mini2.sh root@SPEAKER_IP -p 2222
# Or directly on the speaker:   sh tune-mini2.sh
set -eu
umask 022

RELEASE_URL=${QUASAR_RELEASE_URL:-https://github.com/klanva/quasar-bridge-turbo/releases/latest/download}
BACKUP_DIR=/data/opt/backup/mini2-orig
STATE_DIR=${QUASAR_DATA_DIR:-/data/opt/quasar-bridge}
QUASAR_CFG=/system/vendor/quasar/quasar.cfg
LAUNCH_JSON=/system/vendor/quasar/launch.json

bold= cyan= green= yellow= red= reset=
setup_color=0
if [ -t 1 ] && [ "${TERM:-dumb}" != dumb ] && [ -z "${NO_COLOR:-}" ] && [ "${QUASAR_SETUP_COLOR:-1}" != 0 ]; then
  bold=$(printf '\033[1m')
  cyan=$(printf '\033[1;36m')
  green=$(printf '\033[1;32m')
  yellow=$(printf '\033[1;33m')
  red=$(printf '\033[1;31m')
  reset=$(printf '\033[0m')
  setup_color=1
fi

section() { printf '\n%s── %s ──%s\n\n' "$cyan" "$1" "$reset"; }
info() { printf '  %s\n' "$*"; }
ok() { printf '%s  ✓ %s%s\n' "$green" "$*" "$reset"; }
warn() { printf '%s  ! %s%s\n' "$yellow" "$*" "$reset"; }
error() { printf '%s  ✗ %s%s%s\n' "$red" "$*" "$reset" "" >&2; }

quote() {
  case "$1" in
    ''|*[!a-zA-Z0-9_./:=@%+,-]*)
      printf "'"; printf '%s' "$1" | sed "s/'/'\\\\''/g"; printf "'" ;;
    *) printf '%s' "$1" ;;
  esac
}

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --connect-timeout 15 -o "$1" "$2"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$1" "$2"
  else
    return 1
  fi
}

# ── Host mode: invoked with an SSH target (e.g. root@SPEAKER_IP -p 2222) ──
host_mode() (
  target=$1
  shift
  ssh_args=""
  tune_args=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --eq|--eq-stock|--memory|--boot|--bridge|--trojan|--all|--status|--rollback|--no-reboot|--yes)
        tune_args="$tune_args $(quote "$1")"
        shift
        ;;
      --city)
        [ "$#" -ge 2 ] || { error '--city требует значение.'; exit 1; }
        tune_args="$tune_args --city $(quote "$2")"
        shift 2
        ;;
      -p|-i|-l|-o|-F|-J|-c)
        [ "$#" -ge 2 ] || { error "Флаг SSH $1 требует аргумент."; exit 1; }
        ssh_args="$ssh_args $(quote "$1") $(quote "$2")"
        shift 2
        ;;
      -*)
        ssh_args="$ssh_args $(quote "$1")"
        shift
        ;;
      *)
        tune_args="$tune_args $(quote "$1")"
        shift
        ;;
    esac
  done

  work=$(mktemp -d /tmp/quasar-tune-ssh.XXXXXX)
  remote_stage=""
  # shellcheck disable=SC2086
  eval "set -- -o ControlMaster=auto -o ControlPersist=60 -o ControlPath=$(quote "$work/ssh") $ssh_args"

  # shellcheck disable=SC2329
  cleanup() {
    rc=$?
    trap - EXIT HUP INT TERM
    if [ -n "$remote_stage" ]; then
      ssh -n "$@" "$target" "rm -rf '$remote_stage'" >/dev/null 2>&1 || true
    fi
    ssh -O exit "$@" "$target" >/dev/null 2>&1 || true
    rm -rf "$work"
    exit "$rc"
  }
  trap 'cleanup "$@"' EXIT
  trap 'exit 1' HUP INT TERM

  if [ -t 0 ]; then
    exec 3<&0
  else
    case $- in
      *s*) exec 3</dev/tty ;;
      *) exec 3<&0 ;;
    esac
  fi

  section 'Подключение к колонке'
  info "Подключение к ${target}…"
  arch=$(ssh -n "$@" "$target" 'uname -m')
  ok "Колонка на связи · $arch"

  remote_stage=$(ssh -n "$@" "$target" 'umask 077; mktemp -d /tmp/quasar-tune.XXXXXX')
  case "$remote_stage" in
    /tmp/quasar-tune.*) ;;
    *) error 'Не удалось создать временный каталог на колонке.'; remote_stage=""; exit 1 ;;
  esac

  ssh -T "$@" "$target" "cat > '$remote_stage/tune-mini2.sh' && chmod 700 '$remote_stage/tune-mini2.sh'" < "$0"

  # Pre-fetch fast-ntp on the host PC (where HTTPS always works) if ARM64 Mini 2.
  fast_ntp_bin=""
  if [ "$arch" = "aarch64" ] || [ "$arch" = "arm64" ]; then
    if fetch "$work/fast-ntp-linux-arm64" "$RELEASE_URL/fast-ntp-linux-arm64" 2>/dev/null &&
       fetch "$work/fast-ntp-linux-arm64.sha256" "$RELEASE_URL/fast-ntp-linux-arm64.sha256" 2>/dev/null; then
      if (cd "$work" && (sha256sum -c fast-ntp-linux-arm64.sha256 >/dev/null 2>&1 || shasum -a 256 -c fast-ntp-linux-arm64.sha256 >/dev/null 2>&1)); then
        ssh -T "$@" "$target" "cat > '$remote_stage/fast-ntp' && chmod 755 '$remote_stage/fast-ntp'" < "$work/fast-ntp-linux-arm64"
        fast_ntp_bin="$remote_stage/fast-ntp"
        ok 'Утилита fast-ntp скачана и проверена по SHA-256.'
      fi
    fi
  fi

  ok 'Скрипт передан на колонку.'
  ssh -tt -o ControlMaster=no "$@" -S none "$target" "QUASAR_SETUP_COLOR=$setup_color QUASAR_FAST_NTP_STAGE=$(quote "$fast_ntp_bin") sh '$remote_stage/tune-mini2.sh' $tune_args" <&3
)

# If first argument looks like an SSH target (not a --flag), run in host mode.
if [ "$#" -gt 0 ]; then
  case "$1" in
    -*) ;;
    *) host_mode "$@"; exit $? ;;
  esac
fi

# ── Speaker mode (runs directly on the Yandex Station as root) ──
test "$(id -u)" = 0 || { error 'Запустите скрипт от root.'; exit 1; }

hidden=false
rw_active=0
need_reboot=0
no_reboot=0
assume_yes=0
city_arg=""

remount_rw() {
  if [ "$rw_active" -eq 0 ]; then
    mount -o remount,rw /
    rw_active=1
  fi
}

remount_ro() {
  if [ "$rw_active" -eq 1 ]; then
    sync
    mount -o remount,ro / 2>/dev/null || true
    rw_active=0
  fi
}

cleanup_speaker() {
  rc=$?
  trap - EXIT HUP INT TERM
  if [ "$hidden" = true ]; then stty echo 2>/dev/null || true; printf '\n'; fi
  remount_ro
  exit "$rc"
}
trap cleanup_speaker EXIT
trap 'exit 1' HUP INT TERM

ask() {
  printf '%s? %s%s ' "$bold" "$1" "$reset"
  IFS= read -r answer || { error 'Ввод прерван.'; exit 1; }
  if [ ! -t 0 ]; then printf '\n'; fi
}

secret() {
  if [ -t 0 ]; then stty -echo; hidden=true; fi
  printf '%s? %s%s ' "$bold" "$1" "$reset"
  IFS= read -r answer || { error 'Ввод прерван.'; exit 1; }
  if [ "$hidden" = true ]; then stty echo; hidden=false; fi
  printf '\n'
}

is_yes() {
  case "$1" in y|Y|yes|YES|д|Д|да|Да) return 0 ;; *) return 1 ;; esac
}

board_id() {
  if [ -r /proc/device-tree/amlogic-dt-id ]; then
    tr -d '\0\r\n' < /proc/device-tree/amlogic-dt-id
  else
    echo "unknown"
  fi
}

is_mini2() {
  case "$(board_id)" in axg_mini2*) return 0 ;; *) return 1 ;; esac
}

is_mini2_revf_uni() {
  case "$(board_id)" in *axg_mini2_revf-uni*) return 0 ;; *) return 1 ;; esac
}

find_bridge_bin() {
  for cand in \
    "$STATE_DIR/app/bin/quasar-bridge" \
    /bkupgrade/data/opt/quasar-bridge/app/bin/quasar-bridge; do
    if [ -x "$cand" ]; then
      echo "$cand"
      return 0
    fi
  done
  return 1
}

require_tune_bin() {
  BRIDGE_BIN=$(find_bridge_bin || true)
  if [ -z "$BRIDGE_BIN" ]; then
    error 'Не найден Quasar Bridge Turbo. Сначала установите его через install.sh.'
    exit 1
  fi
  if ! "$BRIDGE_BIN" -h 2>&1 | grep -q -- '-tune'; then
    error 'Установлена старая версия Quasar Bridge без встроенного патчера -tune. Обновите через install.sh.'
    exit 1
  fi
}

ensure_backup() {
  if [ -f "$BACKUP_DIR/.done" ]; then
    return 0
  fi
  section 'Резервная копия заводских файлов'
  mkdir -p "$BACKUP_DIR"
  for f in \
    /etc/fstab /etc/dhcpcd.conf /etc/chrony.conf \
    /etc/init.d/rcS /etc/init.d/S00cpufreq /etc/init.d/S00hostname \
    /etc/init.d/S02sysctl /etc/init.d/S10mdev /etc/init.d/S40wifi \
    /etc/init.d/S45tas58xx /etc/init.d/S49chrony /etc/init.d/S61leds_brightness \
    /etc/init.d/S70dac-init /etc/init.d/S70unbound \
    /lib/dhcpcd/dhcpcd-hooks/21-unbound.conf \
    /system/vendor/quasar/quasar.cfg /system/vendor/quasar/launch.json \
    /system/vendor/quasar/onboot.sh /system/vendor/quasar/chrony-status; do
    if [ -e "$f" ]; then
      rel=${f#/}
      mkdir -p "$BACKUP_DIR/$(dirname "$rel")"
      cp -a "$f" "$BACKUP_DIR/$rel"
    fi
  done
  date -u +"%Y-%m-%dT%H:%M:%SZ" > "$BACKUP_DIR/.done"
  sync
  ok "Заводские оригиналы сохранены в $BACKUP_DIR"
}

write_script() {
  dest=$1
  mode=$2
  tmp="$dest.new.$$"
  cat > "$tmp"
  if ! sh -n "$tmp" 2>/dev/null; then
    rm -f "$tmp"
    error "Синтаксическая ошибка в $dest — запись отменена."
    exit 1
  fi
  chmod "$mode" "$tmp"
  mv -f "$tmp" "$dest"
}

install_zram_service() {
  write_script /etc/init.d/S02zram 755 <<'EOF'
#!/bin/sh
case "$1" in
start)
  [ -e /sys/block/zram0/disksize ] || exit 0
  grep -q '/dev/zram0' /proc/swaps && exit 0
  cur=$(cat /sys/block/zram0/disksize 2>/dev/null || echo 0)
  if [ "$cur" = "0" ]; then
    if grep -qw 'lz4' /sys/block/zram0/comp_algorithm 2>/dev/null; then
      echo lz4 > /sys/block/zram0/comp_algorithm 2>/dev/null || true
    else
      echo lzo > /sys/block/zram0/comp_algorithm 2>/dev/null || true
    fi
    echo 134217728 > /sys/block/zram0/disksize 2>/dev/null || exit 0
  fi
  /sbin/mkswap /dev/zram0 >/dev/null 2>&1 && /sbin/swapon /dev/zram0 >/dev/null 2>&1 || true
  [ -w /proc/sys/vm/swappiness ] && printf '80\n' > /proc/sys/vm/swappiness 2>/dev/null || true
  [ -w /proc/sys/vm/page-cluster ] && printf '0\n' > /proc/sys/vm/page-cluster 2>/dev/null || true
  ;;
stop)
  /sbin/swapoff /dev/zram0 2>/dev/null || true
  ;;
esac
exit 0
EOF
  /etc/init.d/S02zram start || true
}

apply_eq() {
  section 'Hi-Fi 10-полосный эквалайзер (F32LE)'
  if ! is_mini2; then
    warn "Обнаружена плата $(board_id) (не Мини 2). Профиль АЧХ настроен под динамик Мини 2."
    if [ "$assume_yes" -eq 0 ]; then
      ask 'Продолжить установку эквалайзера? [y/N]'
      is_yes "$answer" || return 0
    fi
  fi
  require_tune_bin
  ensure_backup
  remount_rw
  "$BRIDGE_BIN" -tune eq -speaker-config "$QUASAR_CFG"
  remount_ro
  need_reboot=1
  ok '10-полосный Hi-Fi эквалайзер (ФВЧ 55 Гц + soft-knee компрессор) применён.'
}

apply_eq_stock() {
  section 'Возврат заводского эквалайзера'
  require_tune_bin
  remount_rw
  "$BRIDGE_BIN" -tune eq-stock -speaker-config "$QUASAR_CFG"
  remount_ro
  need_reboot=1
  ok 'Заводской эквалайзер восстановлен.'
}

apply_memory() {
  section 'Память (+23 МБ ОЗУ), 128 МБ ZRAM и чистка телеметрии'
  require_tune_bin
  ensure_backup
  remount_rw
  install_zram_service
  "$BRIDGE_BIN" -tune debloat -speaker-config "$QUASAR_CFG"
  if [ -f "$LAUNCH_JSON" ]; then
    "$BRIDGE_BIN" -tune launch-no-telemetry -launch-config "$LAUNCH_JSON"
  fi
  remount_ro
  need_reboot=1
  ok 'ZRAM 128 МБ включён, телеметрия и дампы в NAND отключены, включена градиентная подсветка кольца.'
}

apply_boot() {
  section 'Ускорение холодной загрузки Мини 2 (66.3 с → 6.93 с)'
  if ! is_mini2_revf_uni; then
    error "Пакет быстрой загрузки проверен строго для платы axg_mini2_revf-uni (у вас: $(board_id))."
    info 'Чтобы исключить риск окирпичивания, установка init-скриптов отменена.'
    info 'Эквалайзер (--eq), память/ZRAM (--memory) и Турбо-конфиг (--bridge) работают отдельно.'
    return 1
  fi
  require_tune_bin
  ensure_backup

  # Install fast-ntp binary into /data/opt/bin/fast-ntp if staged, bundled, or downloadable.
  mkdir -p /data/opt/bin
  if [ -n "${QUASAR_FAST_NTP_STAGE:-}" ] && [ -x "$QUASAR_FAST_NTP_STAGE" ]; then
    cp "$QUASAR_FAST_NTP_STAGE" /data/opt/bin/fast-ntp.new
    chmod 755 /data/opt/bin/fast-ntp.new
    mv -f /data/opt/bin/fast-ntp.new /data/opt/bin/fast-ntp
    ok 'Утилита fast-ntp установлена в /data/opt/bin/fast-ntp'
  elif [ -x "$STATE_DIR/app/bin/fast-ntp" ]; then
    cp "$STATE_DIR/app/bin/fast-ntp" /data/opt/bin/fast-ntp.new
    chmod 755 /data/opt/bin/fast-ntp.new
    mv -f /data/opt/bin/fast-ntp.new /data/opt/bin/fast-ntp
    ok 'Утилита fast-ntp установлена из пакета Quasar Bridge в /data/opt/bin/fast-ntp'
  elif [ ! -x /data/opt/bin/fast-ntp ]; then
    if fetch /tmp/fast-ntp.dl "$RELEASE_URL/fast-ntp-linux-arm64" 2>/dev/null; then
      chmod 755 /tmp/fast-ntp.dl
      mv -f /tmp/fast-ntp.dl /data/opt/bin/fast-ntp
      ok 'Утилита fast-ntp скачана и установлена.'
    else
      rm -f /tmp/fast-ntp.dl
      warn 'fast-ntp не скачался (будет работать штатный chronyd -4; fast-ntp можно доложить позже в /data/opt/bin/fast-ntp).'
    fi
  else
    ok 'Утилита fast-ntp уже установлена.'
  fi

  remount_rw
  install_zram_service

  write_script /etc/init.d/S00cpufreq 755 <<'EOF'
#!/bin/sh
case "$1" in
start)
  for gov in /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor; do
    [ -w "$gov" ] && printf 'performance\n' > "$gov" 2>/dev/null || true
  done
  mount -o remount,ro,noatime,bulk_read / 2>/dev/null || true
  mount -o remount,rw,noatime,bulk_read /bkupgrade 2>/dev/null || true
  mount -o remount,rw,noatime,bulk_read /data 2>/dev/null || true
  for kv in \
    "net/ipv4/tcp_slow_start_after_idle=0" \
    "net/ipv4/tcp_low_latency=1" \
    "net/ipv4/tcp_fastopen=3" \
    "net/ipv4/tcp_notsent_lowat=16384" \
    "net/ipv4/tcp_fin_timeout=15" \
    "net/ipv4/tcp_tw_reuse=1" \
    "net/ipv4/tcp_keepalive_time=60" \
    "net/ipv4/tcp_keepalive_intvl=10" \
    "net/ipv4/tcp_keepalive_probes=3" \
    "net/core/rmem_max=524288" \
    "net/core/wmem_max=524288" \
    "net/core/netdev_max_backlog=2048" \
    "vm/vfs_cache_pressure=50"
  do
    k=${kv%%=*}; v=${kv#*=}
    [ -w "/proc/sys/$k" ] && printf '%s\n' "$v" > "/proc/sys/$k" 2>/dev/null || true
  done
  if grep -qw 'bbr' /proc/sys/net/ipv4/tcp_available_congestion_control 2>/dev/null; then
    printf 'bbr\n' > /proc/sys/net/ipv4/tcp_congestion_control 2>/dev/null || true
  fi
  ;;
esac
exit 0
EOF

  write_script /etc/init.d/S00hostname 755 <<'EOF'
#!/bin/sh
NAME="Customize hostname"
CONF=/etc/hostname.conf
error() { echo "Error: $*" >&2; exit 1; }
set_hostname() {
  eval HOSTNAME="\$$1"
  [ -n "$HOSTNAME" ] || HOSTNAME=$(cat /etc/hostname)
  [ -n "$DEVICEID" ] || DEVICEID=$(device_id -r)
  tail4=$(printf '%s' "$DEVICEID" | tail -c 4)
  HOSTNAME="$HOSTNAME-$tail4"
  hostname "$HOSTNAME"
}
case "$1" in
  start)
    [ -r "$CONF" ] || error "Failed to open configuration file: $CONF"
    . "$CONF"
    DEVICEID=""
    LOCALE=""
    if [ -r /proc/cmdline ]; then
      read -r CMDLINE < /proc/cmdline
      for tok in $CMDLINE; do
        case "$tok" in
          androidboot.deviceid=*) DEVICEID=${tok#*=} ;;
          androidboot.localization=*) LOCALE=${tok#*=} ;;
        esac
      done
    fi
    case "$LOCALE" in *.*) LOCALE="${LOCALE%%.*}_${LOCALE#*.}" ;; esac
    [ -n "$LOCALE" ] || LOCALE=$(yandex-get-localization -s "_")
    set_hostname "$LOCALE"
    ;;
  *) exit 1 ;;
esac
EOF

  write_script /etc/init.d/S10mdev 755 <<'EOF'
#!/bin/sh
DAEMON="mdev"
PIDFILE="/var/run/$DAEMON.pid"
start() {
  start-stop-daemon -S -b -m -p "$PIDFILE" -x /sbin/mdev -- -df
  if grep -q axg_mini2_revf-uni /proc/device-tree/amlogic-dt-id 2>/dev/null; then
    modprobe -abq aml_info leds_is31fl32xx snd_soc_sy6045s
  else
    find /sys/ -name modalias -print0 | xargs -0 sort -u | tr '\n' '\0' | xargs -0 modprobe -abq
  fi
}
stop() { start-stop-daemon -K -p "$PIDFILE"; }
case "$1" in
  start|stop) "$1" ;;
  restart) stop; start ;;
  *) exit 1 ;;
esac
EOF

  write_script /etc/init.d/S40wifi 755 <<'EOF'
#!/bin/sh
DAEMON=/usr/sbin/wpa_supplicant
CONFIG=/data/wifi/wpa_supplicant.conf
PIDFILE=/var/run/wpa_supplicant.pid
case "$1" in
start)
  mkdir -p /data/wifi
  [ -s "$CONFIG" ] || cp /etc/wpa_supplicant.conf "$CONFIG" 2>/dev/null || true
  if grep -q axg_mini2_revf-uni /proc/device-tree/amlogic-dt-id 2>/dev/null; then
    CHIP_TYPE="Unisoc"
  else
    /usr/bin/wifi_power 1
    CHIP_TYPE=$(yandex-wifichipmodel)
  fi
  case "$CHIP_TYPE" in
  "Unisoc")
    modprobe uwe5621_bsp_sdio
    modprobe sprdwl_ng
    i=0
    while [ ! -e /sys/class/net/wlan0 ] && [ "$i" -lt 200 ]; do
      usleep 10000
      i=$((i+1))
    done
    if [ ! -e /sys/class/net/wlan0 ]; then
      rmmod sprdwl_ng 2>/dev/null || true
      rmmod uwe5621_bsp_sdio 2>/dev/null || true
      /usr/bin/wifi_power 1
      modprobe uwe5621_bsp_sdio
      modprobe sprdwl_ng
      i=0
      while [ ! -e /sys/class/net/wlan0 ] && [ "$i" -lt 500 ]; do
        usleep 10000
        i=$((i+1))
      done
    fi
    ;;
  "NXP")
    modprobe moal
    i=0
    while [ ! -e /sys/class/net/wlan0 ] && [ "$i" -lt 500 ]; do
      usleep 10000
      i=$((i+1))
    done
    ;;
  "Amlogic")
    modprobe vlsicomm
    i=0
    while [ ! -e /sys/class/net/wlan0 ] && [ "$i" -lt 500 ]; do
      usleep 10000
      i=$((i+1))
    done
    ;;
  esac
  iw dev wlan0 set power_save off 2>/dev/null || iw wlan0 set power_save off 2>/dev/null || iwconfig wlan0 power off 2>/dev/null || true
  [ -w /sys/module/sprdwl_ng/parameters/ps_mode ] && printf '0\n' > /sys/module/sprdwl_ng/parameters/ps_mode 2>/dev/null || true
  EXTRA_CFG=""
  if [ -s /data/opt/last_wifi_freq ]; then
    LAST_FREQ=$(tr -cd '0-9 ' < /data/opt/last_wifi_freq 2>/dev/null || true)
    if [ -n "$LAST_FREQ" ]; then
      printf 'p2p_disabled=1\nautoscan=\nfreq_list=%s\n' "$LAST_FREQ" > /tmp/wpa_fast.conf
      EXTRA_CFG="-I/tmp/wpa_fast.conf"
    fi
  fi
  if [ -z "$EXTRA_CFG" ]; then
    printf 'p2p_disabled=1\nautoscan=\n' > /tmp/wpa_fast.conf
    EXTRA_CFG="-I/tmp/wpa_fast.conf"
  fi
  start-stop-daemon -S -x "$DAEMON" -- -s -B -Dnl80211 -iwlan0 -c"$CONFIG" $EXTRA_CFG -P "$PIDFILE"
  if [ -n "${LAST_FREQ:-}" ]; then
    (
      usleep 450000
      i=0
      connected=0
      while [ "$i" -lt 14 ]; do
        if wpa_cli -iwlan0 status 2>/dev/null | grep -q "wpa_state=COMPLETED"; then
          connected=1
          break
        fi
        usleep 100000
        i=$((i+1))
      done
      iw dev wlan0 set power_save off 2>/dev/null || iw wlan0 set power_save off 2>/dev/null || iwconfig wlan0 power off 2>/dev/null || true
      wpa_cli -iwlan0 set bgscan "" >/dev/null 2>&1 || true
      wpa_cli -iwlan0 set freq_list "" >/dev/null 2>&1
      [ "$connected" -eq 0 ] && wpa_cli -iwlan0 scan >/dev/null 2>&1
    ) >/dev/null 2>&1 &
  fi
  ;;
stop)
  start-stop-daemon -K -x "$DAEMON" -p "$PIDFILE" -o
  rmmod sprdwl_ng 2>/dev/null || true
  /usr/bin/wifi_power 0
  ;;
restart) "$0" stop; sleep 3; "$0" start ;;
*) exit 1 ;;
esac
EOF

  write_script /etc/init.d/S70unbound 755 <<'EOF'
#!/bin/sh
DAEMON="unbound"
PIDFILE="/var/run/$DAEMON.pid"
UNBOUND_ARGS=""
[ -r "/etc/default/$DAEMON" ] && . "/etc/default/$DAEMON"
start() {
  if [ ! -s /etc/unbound/unbound.conf ] && [ -s /data/opt/unbound.last.conf ]; then
    cp /data/opt/unbound.last.conf /etc/unbound/unbound.conf
  fi
  if [ ! -s /tmp/resolv.conf ] && [ -f /data/unbound_enabled ]; then
    echo "nameserver 127.0.0.1" > /tmp/resolv.conf
    chmod 644 /tmp/resolv.conf
  fi
  start-stop-daemon -S -q -p "$PIDFILE" -x "/usr/sbin/$DAEMON" -- $UNBOUND_ARGS
}
stop() {
  start-stop-daemon -K -q -p "$PIDFILE" && rm -f "$PIDFILE"
}
case "$1" in
  start|stop) "$1" ;;
  restart|reload) stop; usleep 100000; start ;;
  *) exit 1 ;;
esac
EOF

  write_script /system/vendor/quasar/chrony-status 755 <<'EOF'
#!/bin/sh
[ -f /tmp/fast_ntp_synced ] && exit 0
chronyc -n tracking |
  grep "^Stratum" |
  awk '{stratum = ($NF+0 > 0)} END {exit !stratum}'
EOF

  cat > /etc/chrony.conf <<'EOF'
server 92.255.126.144 iburst minpoll 4 minsamples 1 offline
server 92.255.126.135 iburst minpoll 4 minsamples 1 offline
server 92.255.126.143 iburst minpoll 4 minsamples 1 offline
pool ntp.yantp.net iburst minpoll 4 minsamples 1 offline

driftfile /var/lib/chrony/drift
makestep 1.0 3
rtcsync
EOF

  # Ensure fast DHCP options in /etc/dhcpcd.conf idempotently.
  for opt in noarp ipv4only noipv4ll nodelay noipv6 noipv6rs "nohook 30-hostname"; do
    grep -qxF "$opt" /etc/dhcpcd.conf 2>/dev/null || printf '%s\n' "$opt" >> /etc/dhcpcd.conf
  done

  # Patch /etc/init.d/S49chrony to pass -4 (IPv4-only, avoids IPv6 NTP stalls).
  if [ -f /etc/init.d/S49chrony ] && ! grep -q 'chronyd.*-4' /etc/init.d/S49chrony; then
    sed 's|/usr/sbin/chronyd|/usr/sbin/chronyd -4|g; s|chronyd -4 -4|chronyd -4|g' /etc/init.d/S49chrony > /etc/init.d/S49chrony.new
    if sh -n /etc/init.d/S49chrony.new 2>/dev/null; then
      chmod 755 /etc/init.d/S49chrony.new
      mv -f /etc/init.d/S49chrony.new /etc/init.d/S49chrony
    else
      rm -f /etc/init.d/S49chrony.new
    fi
  fi

  # Patch dhcpcd unbound hook: skip PREINIT/NOCARRIER teardown, enforce fast IPv4 iterator
  # with prefetch + serve-expired, and persist /data/opt/unbound.last.conf only on change.
  mkdir -p /lib/dhcpcd/dhcpcd-hooks /data/opt
  write_script /lib/dhcpcd/dhcpcd-hooks/21-unbound.conf 644 <<'EOF'
# Fast boot unbound hook: never tear down unbound on PREINIT/NOCARRIER;
# keep IPv4-only iterator with prefetch + serve-expired cached in /data/opt/unbound.last.conf.
case "$reason" in
  BOUND|REBOOT|RENEW|INFORM)
    [ -f /data/unbound_enabled ] || return 0
    [ -n "${new_domain_name_servers:-}" ] || return 0
    _ub_tmp="/tmp/unbound.conf.new.$$"
    {
      cat <<'UBHEAD'
server:
  interface: 127.0.0.1
  access-control: 127.0.0.0/8 allow
  module-config: "iterator"
  do-ip4: yes
  do-ip6: no
  do-udp: yes
  do-tcp: yes
  prefetch: yes
  serve-expired: yes
  cache-min-ttl: 60
  msg-cache-size: 2m
  rrset-cache-size: 4m
  num-threads: 1
  use-syslog: no
  logfile: ""
forward-zone:
  name: "."
UBHEAD
      _ub_count=0
      for _ns in $new_domain_name_servers; do
        case "$_ns" in
          *:*|127.*|0.*) continue ;;
          *) printf '  forward-addr: %s\n' "$_ns"; _ub_count=$((_ub_count+1)) ;;
        esac
      done
      [ "$_ub_count" -gt 0 ] || printf '  forward-addr: 77.88.8.8\n  forward-addr: 1.1.1.1\n'
    } > "$_ub_tmp"
    if [ ! -s /etc/unbound/unbound.conf ] || ! cmp -s "$_ub_tmp" /etc/unbound/unbound.conf 2>/dev/null; then
      mkdir -p /etc/unbound
      cp "$_ub_tmp" /etc/unbound/unbound.conf
      if [ ! -s /data/opt/unbound.last.conf ] || ! cmp -s "$_ub_tmp" /data/opt/unbound.last.conf 2>/dev/null; then
        cp "$_ub_tmp" /data/opt/unbound.last.conf.new && mv -f /data/opt/unbound.last.conf.new /data/opt/unbound.last.conf || rm -f /data/opt/unbound.last.conf.new
      fi
      if [ -f /var/run/unbound.pid ]; then
        /etc/init.d/S70unbound restart >/dev/null 2>&1 &
      fi
    fi
    rm -f "$_ub_tmp"
    if [ ! -s /tmp/resolv.conf ]; then
      echo "nameserver 127.0.0.1" > /tmp/resolv.conf
      chmod 644 /tmp/resolv.conf
    fi
    ;;
esac
EOF
  if [ -s /etc/unbound/unbound.conf ] && [ ! -s /data/opt/unbound.last.conf ]; then
    cp /etc/unbound/unbound.conf /data/opt/unbound.last.conf 2>/dev/null || true
  fi

  write_script /lib/dhcpcd/dhcpcd-hooks/15-chrony-sync 644 <<'EOF'
# Fast boot: <10ms NTP sync via fast-ntp, Wi-Fi power_save off, async DNS pre-warm, Wi-Fi channel cache
case "$reason" in
  BOUND|REBOOT|RENEW)
    (
      iw dev wlan0 set power_save off 2>/dev/null || iw wlan0 set power_save off 2>/dev/null || iwconfig wlan0 power off 2>/dev/null || true
      [ -w /sys/module/sprdwl_ng/parameters/ps_mode ] && printf '0\n' > /sys/module/sprdwl_ng/parameters/ps_mode 2>/dev/null || true
      wpa_cli -iwlan0 set bgscan "" >/dev/null 2>&1 || true
    ) &
    (
      if [ ! -f /tmp/fast_ntp_synced ] && [ -x /data/opt/bin/fast-ntp ]; then
        if /data/opt/bin/fast-ntp >/dev/null 2>&1; then
          touch /tmp/fast_ntp_synced
        fi
      fi
      if [ -e /data/chrony_is_enabled ]; then
        chronyc -n online >/dev/null 2>&1
        chronyc -n burst 4/4 >/dev/null 2>&1
      fi
    ) &
    (
      u=0
      while [ ! -f /var/run/unbound.pid ] && [ "$u" -lt 20 ]; do
        usleep 50000
        u=$((u+1))
      done
      _trojan_host=""
      if [ -r /data/opt/quasar-bridge/runtime.env ]; then
        _taddr=$(awk -F= '/^QUASAR_TROJAN_ADDR=/{gsub(/^["\047]|["\047]$/, "", $2); print $2; exit}' /data/opt/quasar-bridge/runtime.env 2>/dev/null || true)
        _thost=${_taddr%:*}
        case "$_thost" in
          ''|*[!0-9.]*) [ -n "$_thost" ] && _trojan_host="$_thost" ;;
        esac
      fi
      for h in scbh.yandex.net quasar.yandex.net uniproxy.alice.yandex.net api.openai.com auth.openai.com $_trojan_host; do
        nslookup -type=A "$h" 127.0.0.1 >/dev/null 2>&1 &
      done
    ) &
    (
      freq=$(wpa_cli -iwlan0 status 2>/dev/null | awk -F= '$1=="freq"{print $2}')
      if [ -n "$freq" ]; then
        old=$(cat /data/opt/last_wifi_freq 2>/dev/null || true)
        [ "$freq" != "$old" ] && echo "$freq" > /data/opt/last_wifi_freq
      fi
    ) &
    ;;
esac
EOF

  # Ensure S70dac-init primes ALSA clock cleanly and S61leds_brightness exits fast if no clock display.
  if [ -f /etc/init.d/S70dac-init ] && ! grep -q '/dev/zero' /etc/init.d/S70dac-init; then
    awk '
      { print }
      !done && /es8156_blob/ {
        print "  /usr/bin/aplay -q -D default -t raw -f S16_LE -c 2 -r 48000 -s 1 /dev/zero 2>/dev/null || true"
        done = 1
      }
    ' /etc/init.d/S70dac-init > /etc/init.d/S70dac-init.new
    if sh -n /etc/init.d/S70dac-init.new 2>/dev/null; then
      chmod 755 /etc/init.d/S70dac-init.new
      mv -f /etc/init.d/S70dac-init.new /etc/init.d/S70dac-init
    else
      rm -f /etc/init.d/S70dac-init.new
    fi
  fi

  # Remove redundant 4th maind fork from onboot.sh while preserving the rest of firmware onboot.sh.
  if [ -f /system/vendor/quasar/onboot.sh ]; then
    sed 's|q save-last-monotonic-time.*|cp /data/quasar/data/monotonic_time /tmp/power_off_timestamp 2>/dev/null \|\| true|' /system/vendor/quasar/onboot.sh > /system/vendor/quasar/onboot.sh.new
    if sh -n /system/vendor/quasar/onboot.sh.new 2>/dev/null; then
      chmod 755 /system/vendor/quasar/onboot.sh.new
      mv -f /system/vendor/quasar/onboot.sh.new /system/vendor/quasar/onboot.sh
    else
      rm -f /system/vendor/quasar/onboot.sh.new
    fi
  fi

  write_script /etc/init.d/rcS 755 <<'EOF'
#!/bin/sh

# Apply base sysctl defaults before S00cpufreq TCP tuning and S02zram VM tuning.
[ -x /etc/init.d/S02sysctl ] && /etc/init.d/S02sysctl start >/dev/null 2>&1
[ -x /etc/init.d/S00cpufreq ] && /etc/init.d/S00cpufreq start
[ -x /etc/init.d/S00hostname ] && /etc/init.d/S00hostname start
[ -x /etc/init.d/S01rw-dirs ] && /etc/init.d/S01rw-dirs start
[ -x /etc/init.d/S40net.lo ] && /etc/init.d/S40net.lo start

# Track A: Wi-Fi + DHCP + fast-ntp
(
  [ -x /etc/init.d/S40wifi ] && /etc/init.d/S40wifi start
  [ -x /etc/init.d/S40dhcpcd-db ] && /etc/init.d/S40dhcpcd-db start
  [ -x /etc/init.d/S41dhcpcd ] && /etc/init.d/S41dhcpcd start
) >/dev/null 2>&1 &

# Track B: Core supporting daemons in parallel (defer non-critical daemons off boot storm)
[ -x /etc/init.d/S70unbound ] && /etc/init.d/S70unbound start >/dev/null 2>&1 &
[ -x /etc/init.d/S30dbus ] && /etc/init.d/S30dbus start >/dev/null 2>&1 &
[ -x /etc/init.d/S01watchdog ] && /etc/init.d/S01watchdog start >/dev/null 2>&1 &
[ -x /etc/init.d/S02zram ] && /etc/init.d/S02zram start >/dev/null 2>&1 &
(
  sleep 2
  [ -x /etc/init.d/S49chrony ] && nice -n 10 /etc/init.d/S49chrony start
  [ -x /etc/init.d/S01syslogd ] && nice -n 10 /etc/init.d/S01syslogd start
  [ -x /etc/init.d/S02klogd ] && nice -n 10 /etc/init.d/S02klogd start
  [ -x /etc/init.d/S20urandom ] && nice -n 10 /etc/init.d/S20urandom start
) >/dev/null 2>&1 &

# Track E (CRITICAL PATH): mdev -> parallel(hardvold, teeinit, dac-init) -> Bridge + Quasar
[ -x /etc/init.d/S10mdev ] && /etc/init.d/S10mdev start
[ -x /etc/init.d/S46hardvold ] && /etc/init.d/S46hardvold start >/dev/null 2>&1 &
P1=$!
[ -x /etc/init.d/S49teeinit ] && /etc/init.d/S49teeinit start >/dev/null 2>&1 &
P2=$!
[ -x /etc/init.d/S70dac-init ] && /etc/init.d/S70dac-init start >/dev/null 2>&1 &
P3=$!
wait "$P1" "$P2" "$P3" 2>/dev/null || true

# Start quasar-bridge right alongside S99quasar (zero NAND/CPU contention with mdev/dac-init,
# still >2s ahead of aliced connecting to :8443 and aligned with DHCP/fast-ntp arrival).
[ -x /etc/init.d/S96quasar-bridge ] && /etc/init.d/S96quasar-bridge start >/dev/null 2>&1 &
[ -x /etc/init.d/S99quasar ] && /etc/init.d/S99quasar start

# Track F1: Buttons and SSH quickly after Quasar starts
(
  sleep 1
  [ -x /etc/init.d/S99input-event-daemon ] && nice -n 10 /etc/init.d/S99input-event-daemon start
  [ -x /etc/init.d/S99zdropbear ] && nice -n 10 /etc/init.d/S99zdropbear start
) >/dev/null 2>&1 &

# Track F2: Deferred Bluetooth stack (after Wi-Fi assoc/DHCP + platformd) and pstore cleanup
(
  sleep 4
  w=0
  while [ ! -e /sys/class/net/wlan0 ] && [ "$w" -lt 200 ]; do
    usleep 10000
    w=$((w+1))
  done
  [ -x /etc/init.d/S50hci0 ] && nice -n 10 /etc/init.d/S50hci0 start
  w=0
  while [ ! -S /var/run/dbus/system_bus_socket ] && [ "$w" -lt 100 ]; do
    usleep 50000
    w=$((w+1))
  done
  [ -x /etc/init.d/S51bluetoothd ] && nice -n 10 /etc/init.d/S51bluetoothd start
  sleep 2
  [ -x /etc/init.d/S52bluealsa ] && nice -n 15 /etc/init.d/S52bluealsa start
  usleep 200000
  [ -x /etc/init.d/S53bluealsa-aplay ] && nice -n 15 /etc/init.d/S53bluealsa-aplay start
  [ -x /etc/init.d/S54default-bluez-agent ] && nice -n 15 /etc/init.d/S54default-bluez-agent start
  [ -x /etc/init.d/S98pstore-clear ] && nice -n 15 /etc/init.d/S98pstore-clear start
) >/dev/null 2>&1 &
EOF

  "$BRIDGE_BIN" -tune debloat -speaker-config "$QUASAR_CFG"
  if [ -f "$LAUNCH_JSON" ]; then
    "$BRIDGE_BIN" -tune launch-no-telemetry -launch-config "$LAUNCH_JSON"
  fi

  # Cache current Wi-Fi frequency right now so the very next boot is already fast.
  cur_freq=$(wpa_cli -iwlan0 status 2>/dev/null | awk -F= '$1=="freq"{print $2}' || true)
  [ -n "$cur_freq" ] && echo "$cur_freq" > /data/opt/last_wifi_freq

  remount_ro
  need_reboot=1
  ok 'Пакет быстрой загрузки Мини 2 установлен (все скрипты проверены через sh -n).'

  # Optional U-Boot bootdelay=0 (-1.0s) — only with explicit user confirmation and safety check.
  if command -v fw_printenv >/dev/null 2>&1 && command -v fw_setenv >/dev/null 2>&1; then
    cur_delay=$(fw_printenv -n bootdelay 2>/dev/null || echo "")
    if [ "$cur_delay" != "0" ] && fw_printenv bootcmd 2>/dev/null | grep -q 'yandex_io_check_boot_mode'; then
      printf '\n'
      info 'Дополнительно: убрать 1-секундную паузу U-Boot (bootdelay=0, кнопка восстановления сохраняется).'
      if [ "$assume_yes" -eq 0 ]; then
        ask 'Установить bootdelay=0? [y/N]'
        if is_yes "$answer"; then
          fw_setenv bootdelay 0
          ok 'U-Boot bootdelay=0 установлен.'
        fi
      fi
    fi
  fi
}

setting_env() {
  printf '%s="' "$1"
  printf '%s' "$2" | sed 's/[\\`"$]/\\&/g'
  printf '"\n'
}

apply_trojan() {
  section 'Настройка встроенного Trojan-TLS (только для OpenAI / ChatGPT)'
  info 'Яндекс (Алиса, распознавание, музыка) всегда идёт напрямую без туннеля.'
  info 'Оставьте адрес пустым, чтобы пропустить или отключить Trojan-TLS.'
  printf '\n'
  ask 'Адрес сервера Trojan (host:port, например vps.example.com:2083):'
  t_addr=$answer
  mkdir -p "$STATE_DIR"
  chmod 0700 "$STATE_DIR"
  env_file="$STATE_DIR/runtime.env"
  tmp_env="$STATE_DIR/.runtime.env.new.$$"
  if [ -f "$env_file" ]; then
    sed '/^# BEGIN QUASAR TROJAN$/,/^# END QUASAR TROJAN$/d; /^QUASAR_TROJAN_/d' "$env_file" > "$tmp_env"
  else
    : > "$tmp_env"
  fi
  if [ -n "$t_addr" ]; then
    secret 'Пароль Trojan:'
    t_pass=$answer
    def_sni=${t_addr%:*}
    ask "SNI домен [$def_sni]:"
    t_sni=${answer:-$def_sni}
    {
      printf '\n# BEGIN QUASAR TROJAN\n'
      setting_env QUASAR_TROJAN_ADDR "$t_addr"
      setting_env QUASAR_TROJAN_PASSWORD "$t_pass"
      setting_env QUASAR_TROJAN_SNI "$t_sni"
      printf '# END QUASAR TROJAN\n'
    } >> "$tmp_env"
    ok "Trojan-TLS настроен ($t_addr, SNI=$t_sni)."
  else
    ok 'Trojan-TLS отключён / не задан.'
  fi
  chmod 0600 "$tmp_env"
  mv -f "$tmp_env" "$env_file"
  if [ -f "$STATE_DIR/app/control.sh" ]; then
    sh "$STATE_DIR/app/control.sh" restart || warn 'Перезапустите Bridge вручную: sh /data/opt/quasar-bridge/app/control.sh restart'
  fi
}

apply_bridge_config() {
  section 'Турбо-конфиг Quasar Bridge'
  require_tune_bin
  cfg="$STATE_DIR/config.json"
  if [ ! -f "$cfg" ]; then
    error "Файл $cfg не найден. Сначала установите Quasar Bridge через install.sh."
    return 1
  fi
  cp "$cfg" "$cfg.bak"
  city="$city_arg"
  if [ -z "$city" ] && [ "$assume_yes" -eq 0 ]; then
    ask 'Город по умолчанию для системного промпта (Enter — пропустить):'
    city=$answer
  fi
  if [ -n "$city" ]; then
    "$BRIDGE_BIN" -tune bridge-config -config "$cfg" -tune-city "$city"
  else
    "$BRIDGE_BIN" -tune bridge-config -config "$cfg"
  fi
  ok 'Применены 7 быстрых правил, контекст 1 час (40 пар), потоковый TTS, расширенный перехват отказов и голосовой промпт (модель и ключи сохранены).'
  if [ -f "$STATE_DIR/app/control.sh" ]; then
    sh "$STATE_DIR/app/control.sh" restart || true
  fi
}

show_status() {
  section 'Текущее состояние колонки'
  info "Плата: $(board_id)"
  info "Время работы: $(awk '{printf "%.1f мин", $1/60}' /proc/uptime)"
  free -m | awk 'NR==2 {printf "  ОЗУ: свободно %s МБ из %s МБ\n", $7, $2} NR==3 {printf "  ZRAM/Swap: %s МБ (использовано %s МБ)\n", $2, $3}'
  if grep -q 'equalizer-10bands' "$QUASAR_CFG" 2>/dev/null; then
    ok 'Эквалайзер: Hi-Fi 10-полосный (F32LE)'
  else
    info 'Эквалайзер: заводской'
  fi
  if grep -q '"telemetry"' "$LAUNCH_JSON" 2>/dev/null; then
    info 'Телеметрия maind: включена (сток)'
  else
    ok 'Телеметрия maind: отключена (+23 МБ ОЗУ)'
  fi
  if [ -x /data/opt/bin/fast-ntp ]; then
    ok 'fast-ntp: установлен'
  else
    info 'fast-ntp: не установлен'
  fi
  if command -v fw_printenv >/dev/null 2>&1; then
    info "U-Boot bootdelay: $(fw_printenv -n bootdelay 2>/dev/null || echo unknown)"
  fi
  if [ -f "$BACKUP_DIR/.done" ]; then
    ok "Резервная копия для отката: $BACKUP_DIR"
  else
    info 'Резервная копия: ещё не создавалась'
  fi
  if [ -f "$STATE_DIR/bridge.pid" ]; then
    bpid=$(cat "$STATE_DIR/bridge.pid" 2>/dev/null || true)
    if [ -n "$bpid" ] && kill -0 "$bpid" 2>/dev/null; then
      rss=$(awk '/VmRSS:/ {print $2}' "/proc/$bpid/status" 2>/dev/null || echo '?')
      nice_v=$(awk '{print $19}' "/proc/$bpid/stat" 2>/dev/null || echo '?')
      ok "Quasar Bridge: работает (PID $bpid, VmRSS ${rss} кБ, nice $nice_v)"
    fi
  fi
}

apply_rollback() {
  section 'Полный откат к заводским файлам'
  if [ ! -f "$BACKUP_DIR/.done" ]; then
    error "Резервная копия $BACKUP_DIR не найдена — откатывать нечего."
    return 1
  fi
  remount_rw
  (
    cd "$BACKUP_DIR"
    find . -type f ! -name '.done' | while IFS= read -r rel; do
      target="/${rel#./}"
      cp -a "$BACKUP_DIR/$rel" "$target"
    done
  )
  rm -f /etc/init.d/S02zram /lib/dhcpcd/dhcpcd-hooks/15-chrony-sync
  if command -v fw_setenv >/dev/null 2>&1; then
    fw_setenv bootdelay 1 2>/dev/null || true
  fi
  remount_ro
  need_reboot=1
  ok 'Все заводские системные файлы и bootdelay=1 восстановлены.'
}

# Parse CLI flags for non-interactive / scripted invocation.
actions=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --eq) actions="$actions eq"; shift ;;
    --eq-stock) actions="$actions eq-stock"; shift ;;
    --memory) actions="$actions memory"; shift ;;
    --boot) actions="$actions boot"; shift ;;
    --bridge) actions="$actions bridge"; shift ;;
    --trojan) actions="$actions trojan"; shift ;;
    --all) actions="$actions eq memory boot bridge"; shift ;;
    --status) actions="$actions status"; shift ;;
    --rollback) actions="$actions rollback"; shift ;;
    --no-reboot) no_reboot=1; shift ;;
    --yes) assume_yes=1; shift ;;
    --city)
      [ "$#" -ge 2 ] || { error '--city требует значение.'; exit 1; }
      city_arg=$2
      shift 2
      ;;
    -h|--help)
      cat <<'HELP'
Использование:
  С компьютера:  sh tune-mini2.sh root@SPEAKER_IP -p 2222 [флаги]
  На колонке:    sh tune-mini2.sh [флаги]

Флаги (без флагов откроется интерактивное меню):
  --eq          Hi-Fi 10-полосный эквалайзер (F32LE, ФВЧ 55 Гц)
  --eq-stock    Вернуть заводской эквалайзер
  --memory      +23 МБ ОЗУ, 128 МБ ZRAM и чистка телеметрии/дампов
  --boot        Ускорение старта Мини 2 (66.3 с -> 6.93 с, только revf-uni)
  --bridge      Турбо-конфиг Bridge (правила, 120 с контекст, промпт)
  --trojan      Настроить встроенный Trojan-TLS (runtime.env)
  --all         Применить всё сразу (eq + memory + boot + bridge)
  --city ГОРОД  Город по умолчанию для --bridge
  --status      Показать текущее состояние колонки
  --rollback    Полный откат к заводским файлам
  --no-reboot   Не спрашивать о перезагрузке
HELP
      exit 0
      ;;
    *) error "Неизвестный параметр: $1"; exit 1 ;;
  esac
done

if [ -z "$actions" ]; then
  section 'Quasar Bridge Turbo · Настройка колонки'
  info "Плата: $(board_id)"
  printf '\n'
  info '1 — Hi-Fi 10-полосный эквалайзер (чистый бас, вокал, без хрипа)'
  info '2 — Память и тишина (+23 МБ ОЗУ, 128 МБ ZRAM, чистка телеметрии)'
  info '3 — Быстрая загрузка Мини 2 (66.3 с → 6.93 с: Wi-Fi кэш, fast-ntp, init)'
  info '4 — Турбо-конфиг Bridge + встроенный Trojan-TLS (для любых Станций)'
  info '5 — Всё сразу для Мини 2 (пункты 1 + 2 + 3 + 4)'
  info '6 — Показать текущее состояние'
  info '7 — Вернуть только заводской эквалайзер'
  info '0 — Полный откат к заводским файлам'
  printf '\n'
  ask 'Выберите пункт [5]:'
  choice=${answer:-5}
  case "$choice" in
    1) actions="eq" ;;
    2) actions="memory" ;;
    3) actions="boot" ;;
    4) actions="bridge trojan" ;;
    5) actions="eq memory boot bridge trojan" ;;
    6) actions="status" ;;
    7) actions="eq-stock" ;;
    0) actions="rollback" ;;
    *) error 'Неверный выбор.'; exit 1 ;;
  esac
fi

for act in $actions; do
  case "$act" in
    eq) apply_eq ;;
    eq-stock) apply_eq_stock ;;
    memory) apply_memory ;;
    boot) apply_boot ;;
    bridge) apply_bridge_config ;;
    trojan) apply_trojan ;;
    status) show_status ;;
    rollback) apply_rollback ;;
  esac
done

if [ "$need_reboot" -eq 1 ] && [ "$no_reboot" -eq 0 ]; then
  printf '\n'
  ask 'Для применения системных настроек нужна перезагрузка. Перезагрузить сейчас? [y/N]'
  if is_yes "$answer"; then
    info 'Перезагрузка колонки…'
    sync
    reboot
  else
    warn 'Изменения вступят в силу после перезагрузки (команда: reboot).'
  fi
fi
