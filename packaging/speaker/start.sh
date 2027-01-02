#!/bin/sh
set -eu
umask 077
package=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
state=${QUASAR_DATA_DIR:-/data/opt/quasar-bridge}
if [ -f "$state/runtime.env" ]; then
 set -a
 # shellcheck disable=SC1091
 . "$state/runtime.env"
 set +a
fi
if [ -z "${SSL_CERT_FILE:-}" ]; then
 for ca in /system/vendor/quasar/ca-certificates.crt /system/vendor/quasar/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt; do
  if [ -r "$ca" ]; then
   export SSL_CERT_FILE="$ca"
   break
  fi
 done
fi
export GOMAXPROCS="${GOMAXPROCS:-4}"
if [ -z "${GOMEMLIMIT:-}" ] || [ -z "${GOGC:-}" ]; then
 mem_kb=0
 if [ -r /proc/meminfo ]; then
  mem_kb=$(awk '/^MemTotal:/ { print $2; exit }' /proc/meminfo 2>/dev/null || echo 0)
 fi
 case "$mem_kb" in ''|*[!0-9]*) mem_kb=0 ;; esac
 if [ "$mem_kb" -gt 0 ] && [ "$mem_kb" -le 300000 ]; then
  export GOMEMLIMIT="${GOMEMLIMIT:-40MiB}"
  export GOGC="${GOGC:-150}"
 else
  export GOMEMLIMIT="${GOMEMLIMIT:-56MiB}"
  export GOGC="${GOGC:-400}"
 fi
fi
cd "$state"
if [ "$(id -u)" = "0" ] && command -v renice >/dev/null 2>&1; then
 renice -5 "$$" >/dev/null 2>&1 || true
fi
exec "$package/bin/quasar-bridge" -config "$state/config.json" "$@"
