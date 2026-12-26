#!/bin/sh
# Checks that ClickHouse has enough memory for the costliest queries that the SQL page
# allows: if not, the kernel kills it, and with it the storage of signals. Run this after
# changes to CLICKHOUSE_MEMORY, deployments/clickhouse or the version of ClickHouse.
# Needs Linux, Go and 8 GB of memory.
#
#   CLICKHOUSE_MEMORY=6g sh test/stack.sh up DIR
#   sh test/clickhouse_memory.sh DIR [MEGABYTES]
#
# PARALLEL is how many queries at once, by default "1 2 4" one after the other.
set -eu

[ $# -ge 1 ] || { echo "usage: $0 DIR [MEGABYTES]" >&2; exit 2; }
root=$(cd "$(dirname "$0")/.." && pwd)
stack=$(cd "$1/argus" && pwd)
megabytes=${2:-120}
work=$(mktemp -d)
trap 'touch "$work/stop"; wait; rm -rf "$work"' EXIT

program=${WORST_QUERY_PROGRAM:-$work/worst}
[ -n "${WORST_QUERY_PROGRAM:-}" ] || (cd "$root" && CGO_ENABLED=0 GOOS=linux go build -o "$program" ./test/clickhouse_memory)

cd "$stack"
setting() { sed -n "s/^$1=//p" .env; }
id=$(docker compose ps -q clickhouse)
killed() { docker inspect --format '{{.RestartCount}} {{.State.StartedAt}}' "$id"; }
ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN="clickhouse://argus_query:$(setting ARGUS_QUERY_PASSWORD)@clickhouse:9000/default"
export ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN

# What the kernel counts and cannot take back: no caches, but what it has swapped out
cgroup=$(ls -d "/sys/fs/cgroup/system.slice/docker-$id.scope" "/sys/fs/cgroup/docker/$id" 2>/dev/null | head -n 1) || cgroup=
watch() {
  peak=0
  while [ ! -e "$work/stop" ]; do
    now=$(($(sed -n 's/^anon //p' "$cgroup/memory.stat") + $(cat "$cgroup/memory.swap.current" 2>/dev/null || echo 0))) || break
    [ "$now" -le "$peak" ] || { peak=$now; echo $((peak / 1048576)) > "$work/peak"; }
    sleep 0.05
  done
}
[ -z "$cgroup" ] || watch &

before=$(killed)
for parallel in ${PARALLEL:-1 2 4}; do
  rm -f "$work/peak"
  docker run --rm --label argus-test=1 --memory 1g --network "$(setting COMPOSE_PROJECT_NAME)_clickhouse" \
    -e ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN -v "$program:/worst:ro" --entrypoint /worst \
    "$(docker compose config --images | grep redis)" -parallel "$parallel" -megabytes "$megabytes" ||
    { [ "$(killed)" = "$before" ] || echo "FAILED: ClickHouse was killed" >&2; exit 1; }
  [ "$(killed)" = "$before" ] || { echo "FAILED: ClickHouse was killed" >&2; exit 1; }
  echo "  highest since the start: $(cat "$work/peak" 2>/dev/null || echo unknown) MB"
done
docker compose exec -T clickhouse wget -q -O /dev/null http://127.0.0.1:8123/ping
echo "ClickHouse was not killed"
