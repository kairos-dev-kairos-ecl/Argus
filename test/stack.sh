#!/bin/sh
# Starts a throwaway Argus the way users do: with install.sh, from a package like the
# one of a release, but made from this clone. Needs 3 GB of free memory.
#
#   sh test/stack.sh up DIR      prints how to reach it, as NAME=value
#   sh test/stack.sh down DIR    removes it with its data
#
# DIR must be new. The Compose files are in DIR/argus, so that is where
# "docker compose logs argus-server" and "docker compose stop postgres" work.
#
#   ARGUS_IMAGE             test this image instead of building one
#   COMPOSE_PROJECT_NAME    default argus-test-stack. For a second stack, change this
#   ARGUS_PORT, POSTGRES_PORT, REDIS_PORT    and these: 18080, 15432, 16379
#   CLICKHOUSE_MEMORY       default 1500m. For test/clickhouse_memory.sh: 6g
set -eu

usage() { echo "usage: $0 up|down DIR" >&2; exit 2; }
[ $# -eq 2 ] || usage
root=$(cd "$(dirname "$0")/.." && pwd)

case $1 in
  up)
    [ ! -e "$2" ] || { echo "$2 is there already. To remove it: $0 down $2" >&2; exit 1; }
    mkdir -p "$2/release" "$2/home"
    dir=$(cd "$2" && pwd)
    export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-argus-test-stack}"
    case $COMPOSE_PROJECT_NAME in argus-test-*) ;; *) echo "COMPOSE_PROJECT_NAME must start with argus-test-" >&2; exit 1 ;; esac
    export ARGUS_PORT="${ARGUS_PORT:-18080}" POSTGRES_PORT="${POSTGRES_PORT:-15432}" REDIS_PORT="${REDIS_PORT:-16379}"
    export CLICKHOUSE_MEMORY="${CLICKHOUSE_MEMORY:-1500m}"
    if [ -z "${ARGUS_IMAGE:-}" ]; then
      ARGUS_IMAGE=argus-test-stack:local
      docker build --tag "$ARGUS_IMAGE" "$root" >&2
    fi

    # What a release has
    release=$dir/release
    sh "$root/deployments/bundle.sh" "$ARGUS_IMAGE" "$release/argus-compose.tar.gz"
    container=$(docker create "$ARGUS_IMAGE")
    docker cp -q "$container:/usr/local/bin/argus" "$release/argus-linux-amd64"
    docker rm "$container" >/dev/null
    for name in argus-linux-arm64 argus-darwin-amd64 argus-darwin-arm64; do
      cp "$release/argus-linux-amd64" "$release/$name" # nobody runs these here
    done
    (cd "$release" && if command -v sha256sum >/dev/null; then sha256sum argus-*; else shasum -a 256 argus-*; fi > checksums.txt)

    # Docker finds its plugins in the home directory on some computers
    [ ! -e "$HOME/.docker" ] || ln -s "$HOME/.docker" "$dir/home/.docker"
    unset ARGUS_IMAGE # it is in the package
    HOME=$dir/home ARGUS_DIR=$dir/argus ARGUS_DOWNLOAD_URL=file://$release sh "$root/install.sh" >&2
    echo "ARGUS_ACCEPTANCE_URL=http://localhost:$ARGUS_PORT"
    echo "ARGUS_ACCEPTANCE_DIR=$dir/argus"
    echo "ARGUS_ACCEPTANCE_QUERY_PASSWORD=$(sed -n 's/^ARGUS_QUERY_PASSWORD=//p' "$dir/argus/.env")"
    ;;
  down)
    dir=$(cd "$2" && pwd)
    if [ -f "$dir/argus/.env" ]; then
      # From the file, so that nothing but this stack can be meant
      project=$(sed -n 's/^COMPOSE_PROJECT_NAME=//p' "$dir/argus/.env")
      case $project in argus-test-*) ;; *) echo "$dir is not a test stack" >&2; exit 1 ;; esac
      (cd "$dir/argus" && docker compose -p "$project" down -v)
    fi
    [ -d "$dir/release" ] && rm -rf "$dir"
    ;;
  *) usage ;;
esac
