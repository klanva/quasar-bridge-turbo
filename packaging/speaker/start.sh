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
export SSL_CERT_FILE="${SSL_CERT_FILE:-/system/vendor/quasar/ca-certificates.crt}"
export GOMAXPROCS="${GOMAXPROCS:-4}"
export GOMEMLIMIT="${GOMEMLIMIT:-48MiB}"
export GOGC="${GOGC:-400}"
cd "$state"
if [ "$(id -u)" = "0" ] && command -v nice >/dev/null 2>&1 && nice -n -5 true 2>/dev/null; then
 exec nice -n -5 "$package/bin/quasar-bridge" -config "$state/config.json" "$@"
fi
exec "$package/bin/quasar-bridge" -config "$state/config.json" "$@"
