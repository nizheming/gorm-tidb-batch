#!/usr/bin/env bash
# Run against a new, disposable TiDB. Never use the caller's TIDB_DSN.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ $(uname -sm) != "Linux x86_64" ]]; then
  echo 'This helper targets Linux amd64. See README for the external TiDB command.' >&2
  exit 1
fi
work=$(mktemp -d)
pid=
cleanup() {
  if [[ -n $pid ]]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 1' INT TERM
sql_port=14029
status_port=14030
for port in "$sql_port" "$status_port"; do
  if (echo > "/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
    echo "Port $port is already in use. Refusing to use an existing server." >&2
    exit 1
  fi
done

echo "Building demo and downloading TiDB v8.5.4 ..."
go build -o "$work/demo" ./cmd/demo
curl -fsSL --retry 3 --max-time 180 \
  https://tiup-mirrors.pingcap.com/tidb-v8.5.4-linux-amd64.tar.gz -o "$work/tidb.tar.gz"
echo "cbbf7022945118bb32db9cbf9b0ba9f7f68f53013ed296aa8c4dc86a329e8b4d  $work/tidb.tar.gz" | sha256sum -c -
tar -xzf "$work/tidb.tar.gz" -C "$work" tidb-server
"$work/tidb-server" -store unistore -path "$work/data" \
  -host 127.0.0.1 -P "$sql_port" -status-host 127.0.0.1 -status "$status_port" \
  -log-file "$work/tidb.log" >"$work/server.out" 2>&1 &
pid=$!
for _ in {1..60}; do
  if ! kill -0 "$pid" 2>/dev/null; then break; fi
  if curl -fs --max-time 2 "http://127.0.0.1:$status_port/status" >/dev/null &&
    (echo > "/dev/tcp/127.0.0.1/$sql_port") 2>/dev/null; then
    TIDB_DSN="root@tcp(127.0.0.1:$sql_port)/test" "$work/demo"
    exit 0
  fi
  sleep 1
done
tail -n 15 "$work/server.out" "$work/tidb.log" >&2
exit 1
