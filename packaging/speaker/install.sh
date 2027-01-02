#!/bin/sh
# Run from an extracted, verified release archive on the speaker, as root.
set -eu
umask 077
package=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
state=${QUASAR_DATA_DIR:-/data/opt/quasar-bridge}
init=${QUASAR_INIT_DIR:-/etc/init.d}
export QUASAR_DATA_DIR="$state"
fail() { echo "$*" >&2; exit 1; }
test "$(id -u)" = 0 || fail 'Run the installer as root.'
case "$state" in /*) ;; *) fail 'QUASAR_DATA_DIR must be absolute.' ;; esac
case "$state" in *[!a-zA-Z0-9_./-]*|*/../*|*/..) fail 'Unsupported QUASAR_DATA_DIR path.' ;; esac
case "$(uname -m):$(cat "$package/ARCH")" in
 aarch64:arm64|arm64:arm64|armv7l:armv7|armv8l:armv7) ;;
 *) fail 'Archive architecture does not match this speaker.' ;;
esac
test -d "$init" || fail 'No init.d directory; this firmware needs a different boot hook.'
hook=$init/S96quasar-bridge
if [ -e "$hook" ] && ! grep -q 'quasar-bridge standalone init hook' "$hook"; then
 fail 'An unrelated S96quasar-bridge hook exists; inspect it first.'
fi
mkdir -p "$state"
chmod 0700 "$state"
mkdir "$state/.install-lock" 2>/dev/null || fail 'Another install/uninstall is in progress.'
# shellcheck source=packaging/speaker/firmware.sh
. "$package/firmware.sh"
stage=
backup_tmp=
switched=false
had_old=false
low_space=false
cleanup() {
 result=$?
 trap - EXIT HUP INT TERM
 if [ "$result" -ne 0 ] && [ "$switched" = true ]; then
  if [ ! -d "$state/app" ] || sh "$state/app/control.sh" stop; then
   rm -rf "$state/app"
   if [ "$had_old" = true ]; then
    if [ -d "$state/app.previous" ]; then
     mv "$state/app.previous" "$state/app"
    elif [ -n "$backup_tmp" ] && [ -d "$backup_tmp/app" ]; then
     cp -R "$backup_tmp/app" "$state/app"
    fi
    if [ -d "$state/app" ]; then
     sh "$state/app/control.sh" start || echo 'Previous version could not restart; inspect service.log.' >&2
    fi
   fi
  else
   echo 'Could not stop candidate; leaving app and app.previous for manual recovery.' >&2
  fi
 fi
 if [ -n "$stage" ]; then rm -rf "$stage"; fi
 if [ -n "$backup_tmp" ]; then rm -rf "$backup_tmp"; fi
 firmware_restore || result=1
 rmdir "$state/.install-lock"
 exit "$result"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
# Free any stale rollback copy before checking available NAND space.
rm -rf "$state/app.previous"
avail_kb=0
need_kb=0
if command -v df >/dev/null 2>&1 && command -v du >/dev/null 2>&1; then
 avail_kb=$(df -Pk "$state" 2>/dev/null | awk 'NR==2 { print $4; exit }' || echo 0)
 need_kb=$(du -sk "$package" 2>/dev/null | awk '{ print $1; exit }' || echo 0)
fi
case "$avail_kb" in ''|*[!0-9]*) avail_kb=0 ;; esac
case "$need_kb" in ''|*[!0-9]*) need_kb=0 ;; esac
if [ "$avail_kb" -gt 0 ] && [ "$need_kb" -gt 0 ] && [ "$avail_kb" -lt $((need_kb + 4096)) ]; then
 if [ -d "$state/app" ]; then
  low_space=true
 elif [ "$avail_kb" -lt $((need_kb + 1024)) ]; then
  fail "Недостаточно места на $state: свободно $((avail_kb / 1024)) МБ, нужно $(((need_kb + 1023) / 1024)) МБ."
 fi
fi
copy_package() {
 target_dir=$1
 for name in bin start.sh control.sh install.sh setup.sh uninstall.sh firmware.sh S96quasar-bridge config.device.example.json ARCH VERSION LICENSE NOTICE THIRD_PARTY_NOTICES SOURCE.md docs; do
  cp -R "$package/$name" "$target_dir/$name"
 done
 chmod 0755 "$target_dir/"*.sh "$target_dir/bin/quasar-bridge"
 if [ -f "$target_dir/bin/fast-ntp" ]; then
  chmod 0755 "$target_dir/bin/fast-ntp"
 fi
}
if [ ! -e "$state/config.json" ]; then
 cp "$package/config.device.example.json" "$state/config.json"
fi
chmod 0600 "$state/config.json"
if [ -f "$state/runtime.env" ]; then chmod 0600 "$state/runtime.env"; fi
airplay_source=release
if [ -d "$package/airplay-migration" ]; then airplay_source=$package/airplay-migration; fi
if [ "$low_space" = true ]; then
 # On 256 MB NAND speakers (Lite 1/2, Mini 2) /data may have <35 MB free, so
 # validate directly from /tmp and stash the previous copy in /tmp before copying.
 sh "$package/start.sh" -check-config
 sh "$package/start.sh" -migrate-airplay "$airplay_source" || fail 'Не удалось перенести AirPlay. Прежняя версия Bridge продолжает работать.'
 sh "$state/app/control.sh" stop
 had_old=true
 if wget -q -T 2 -t 1 -O /dev/null http://127.0.0.1:8443/healthz 2>/dev/null; then
  fail 'An unmanaged bridge is still running. Stop the YAM/manual instance and disable its autostart first.'
 fi
 old_kb=$(du -sk "$state/app" 2>/dev/null | awk '{ print $1; exit }' || echo 0)
 tmp_avail_kb=$(df -Pk /tmp 2>/dev/null | awk 'NR==2 { print $4; exit }' || echo 0)
 case "$old_kb" in ''|*[!0-9]*) old_kb=0 ;; esac
 case "$tmp_avail_kb" in ''|*[!0-9]*) tmp_avail_kb=0 ;; esac
 if [ "$old_kb" -gt 0 ] && [ "$tmp_avail_kb" -gt $((old_kb + 4096)) ]; then
  backup_tmp=$(mktemp -d /tmp/quasar-bridge-prev.XXXXXX)
  cp -R "$state/app" "$backup_tmp/app"
 fi
 rm -rf "$state/app"
 switched=true
 stage=$(mktemp -d "$state/.install.XXXXXX")
 copy_package "$stage"
 mv "$stage" "$state/app"
 stage=
else
 stage=$(mktemp -d "$state/.install.XXXXXX")
 copy_package "$stage"
 # Validate the candidate against existing state before stopping the working version.
 sh "$stage/start.sh" -check-config
 if [ -d "$state/app" ]; then
  # The old updater also calls this installer. Keep the running version if
  # its previously used receiver cannot be migrated to a verified package.
  sh "$stage/start.sh" -migrate-airplay "$airplay_source" || fail 'Не удалось перенести AirPlay. Прежняя версия Bridge продолжает работать.'
  sh "$state/app/control.sh" stop
  had_old=true
 fi
 if wget -q -T 2 -t 1 -O /dev/null http://127.0.0.1:8443/healthz 2>/dev/null; then
  fail 'An unmanaged bridge is still running. Stop the YAM/manual instance and disable its autostart first.'
 fi
 if [ "$had_old" = true ]; then mv "$state/app" "$state/app.previous"; fi
 switched=true
 mv "$stage" "$state/app"
 stage=
fi
sh "$state/app/control.sh" start
# Publish the boot hook only after the new listener is healthy.
firmware_writable
sed "s|@STATE@|$state|" "$state/app/S96quasar-bridge" > "$hook.new"
chmod 0755 "$hook.new"
mv -f "$hook.new" "$hook"
firmware_restore
if [ -f "$state/app/bin/fast-ntp" ]; then
 fast_ntp_dir=${QUASAR_FAST_NTP_DIR:-/data/opt/bin}
 if [ -d /data ] || [ -n "${QUASAR_FAST_NTP_DIR:-}" ]; then
  if mkdir -p "$fast_ntp_dir" 2>/dev/null; then
   ln -sf "$state/app/bin/fast-ntp" "$fast_ntp_dir/fast-ntp.new" &&
    mv -f "$fast_ntp_dir/fast-ntp.new" "$fast_ntp_dir/fast-ntp" ||
    rm -f "$fast_ntp_dir/fast-ntp.new"
  fi
 fi
fi
# Reclaim ~27 MB of NAND space once the new version and boot hook are live.
rm -rf "$state/app.previous"
echo "Installed $(cat "$state/app/VERSION"). Autostart: $hook"
echo "Config: $state/config.json. Next: control.sh check-backends, then control.sh apply."
