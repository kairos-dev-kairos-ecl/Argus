#!/bin/sh
# Installs Argus with Docker Compose, on Linux and macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/kairos-dev-kairos-ecl/Argus/main/install.sh | sh
#
# In a clone, ./install.sh --local builds and starts what is in the clone.
#
# It is safe to run again: that installs the newest version and keeps the data and the
# passwords. Any POSIX shell will do.
set -eu

REPO=https://github.com/kairos-dev-kairos-ecl/Argus
PASSWORDS="POSTGRES_PASSWORD CLICKHOUSE_PASSWORD REDIS_PASSWORD ARGUS_QUERY_PASSWORD"

usage() {
  cat <<EOF
usage: install.sh [--local] [--env-only]

  --local     use the clone that this script is in, and download nothing of Argus
  --env-only  only write the file .env with random passwords

Environment:
  ARGUS_DIR           where to install (default: ~/.argus)
  ARGUS_VERSION       such as v1.2.0 (default: the latest release)
  ARGUS_DOWNLOAD_URL  a folder with the files of a release, instead of GitHub

If there is no .env yet, the settings in .env.example can be given too, such as
ARGUS_PORT=9080. After that, change them in .env.
EOF
}

say() { printf '%s\n' "$*"; }
warn() { printf 'Warning: %s\n' "$*" >&2; }
die() { printf '\nError: %s\n' "$*" >&2; exit 1; }

compose() { (cd "$dir" && docker compose "$@"); }

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256
  elif command -v openssl >/dev/null 2>&1; then openssl dgst -sha256 -r
  else return 1; fi | cut -d' ' -f1
}

# Hex: these become part of URLs
random() {
  value=$(od -An -v -tx1 -N32 /dev/urandom | tr -d ' \n')
  [ ${#value} -eq 64 ] || die "cannot read random numbers from /dev/urandom"
  printf %s "$value"
}

check_docker() {
  command -v docker >/dev/null 2>&1 || die "Docker is not installed. See https://docs.docker.com/get-docker/"
  docker_version=$(docker version --format '{{.Server.Version}}' 2>/dev/null) && [ -n "$docker_version" ] ||
    die "Docker does not answer. Is it running, and may this user use it? Try: docker version"
  case ${docker_version%%.*} in
    *[!0-9]* | '') warn "cannot tell whether Docker $docker_version is version 28 or later, which Argus needs" ;;
    *) [ "${docker_version%%.*}" -ge 28 ] || die "Argus needs Docker Engine 28 or later. This is $docker_version" ;;
  esac
  docker compose version >/dev/null 2>&1 ||
    die "the Compose plugin of Docker is not installed. See https://docs.docker.com/compose/install/"
}

download() { # NAME: into $tmp
  say "Downloading $1"
  curl -fsSL --retry 3 --proto-redir =https -o "$tmp/$1" "$url/$1" ||
    die "cannot download $url/$1. Nothing was changed"
}

verify() { # NAME
  want=$(awk -v name="$1" '$2 == name || $2 == "*" name { print $1; exit }' "$tmp/checksums.txt")
  [ -n "$want" ] || die "checksums.txt of the release does not have $1. Nothing was changed"
  got=$(sha256 < "$tmp/$1") && [ -n "$got" ] || die "found no program for SHA-256 checksums: sha256sum, shasum or openssl"
  [ "$got" = "$want" ] || die "$1 does not have the checksum in the release. Nothing was changed"
}

fetch_release() {
  command -v curl >/dev/null 2>&1 || die "curl is not installed"
  case $(uname -s) in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "$(uname -s) is not supported, only Linux and macOS. For Windows there is install.ps1" ;;
  esac
  case $(uname -m) in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    *) die "$(uname -m) is not supported, only amd64 and arm64" ;;
  esac
  if [ -n "${ARGUS_DOWNLOAD_URL:-}" ]; then url=${ARGUS_DOWNLOAD_URL%/}
  elif [ -n "${ARGUS_VERSION:-}" ]; then url=$REPO/releases/download/$ARGUS_VERSION
  else url=$REPO/releases/latest/download; fi

  # All of it, before anything is changed
  binary=argus-$os-$arch
  download checksums.txt
  grep -q ' [*]\{0,1\}argus-compose\.tar\.gz$' "$tmp/checksums.txt" ||
    die "this release is older than this installer and does not work with it"
  for name in argus-compose.tar.gz "$binary"; do
    download "$name"
    verify "$name"
  done
  mkdir "$tmp/files"
  tar -xzf "$tmp/argus-compose.tar.gz" -C "$tmp/files" || die "cannot unpack argus-compose.tar.gz"
}

install_files() {
  mkdir -p "$dir" || die "cannot create $dir"
  cp -R "$tmp/files/." "$dir/" || die "cannot write to $dir"

  bin=/usr/local/bin
  [ -w "$bin" ] || bin=$HOME/.local/bin
  # A new file and not the old one with new contents, since that one may be running
  mkdir -p "$bin" && cp "$tmp/$binary" "$bin/.argus.new" && chmod 755 "$bin/.argus.new" &&
    mv -f "$bin/.argus.new" "$bin/argus" || die "cannot install the program argus to $bin"
  say "Installed the program argus to $bin"
  case ":$PATH:" in
    *":$bin:"*) ;;
    *) warn "$bin is not in your PATH" ;;
  esac
}

# Fills in .env.example
write_env() {
  if [ -e "$dir/.env" ]; then
    say "Using the passwords and settings in $dir/.env"
    chmod 600 "$dir/.env" || die "cannot make $dir/.env readable for you only"
  else
    # PostgreSQL keeps the password with which its volume was created
    volume=${COMPOSE_PROJECT_NAME:-argus}_postgres_data
    if docker volume inspect "$volume" >/dev/null 2>&1; then
      die "there is a database from an earlier install (Docker volume $volume), but no
$dir/.env with its password. Nothing was started. Either

- put the .env of that install there. If it had none, copy
  $dir/.env.example to .env and fill it in. The
  POSTGRES_PASSWORD of version 1.0.0 was: argus
- or delete the old data, which cannot be undone. In the folder of the old install:
  docker compose down -v

and run this again"
    fi
    [ -f "$dir/.env.example" ] || die "$dir/.env.example is missing"
    cpus=$(docker info --format '{{.NCPU}}' 2>/dev/null) || cpus=
    # Leave one to the rest
    case $cpus in '' | 0 | *[!0-9]*) ;; 1) ;; *) cpus=$((cpus - 1)) ;; esac
    : "${CLICKHOUSE_CPUS:=$cpus}"

    query_password=$(random)
    query_hash=$(printf %s "$query_password" | sha256) && [ ${#query_hash} -eq 64 ] ||
      die "found no program for SHA-256 checksums: sha256sum, shasum or openssl"
    new=$(mktemp "$dir/.env.new.XXXXXX") || die "cannot write to $dir"
    while IFS= read -r line || [ -n "$line" ]; do
      name=${line%%=*}
      case $line in
        ARGUS_QUERY_PASSWORD=) line=$name=$query_password ;;
        ARGUS_QUERY_PASSWORD_SHA256=) line=$name=$query_hash ;;
        *_PASSWORD=) line=$name=$(random) ;;
        '#'[A-Z]*=*)
          # Settings that were given to this script
          name=${name#?}
          case $name in *[!A-Z0-9_]*) die "cannot read this line of .env.example: $line" ;; esac
          eval "value=\${$name:-}"
          case $value in
            '') ;;
            *[!A-Za-z0-9.,:/@_-]*) rm -f "$new"; die "$name has a character that is not allowed: $value" ;;
            *) line=$name=$value ;;
          esac ;;
      esac
      printf '%s\n' "$line"
    done < "$dir/.env.example" > "$new"
    mv "$new" "$dir/.env" || die "cannot write $dir/.env"
    say "Wrote new random passwords to $dir/.env"
  fi
  case $(ls -l "$dir/.env") in
    -???------*) ;;
    *) warn "other users of this computer can read $dir/.env: this file system does not keep permissions" ;;
  esac
}

setting() { sed -n "s/^$1=//p" "$dir/.env" | tail -n 1; }

failed() {
  {
    say
    say "The last lines of the logs:"
    # The setup code stays out of what people paste into bug reports
    compose logs --tail 25 2>&1 | grep -v setup_code || true
  } >&2
  if compose logs argus-server 2>&1 | grep -q 'password authentication failed'; then
    compose stop argus-server >/dev/null 2>&1 || true # or it tries forever
    die "PostgreSQL does not accept the password in $dir/.env. It keeps the one with
which its volume was created. Put that one into .env as POSTGRES_PASSWORD, and run this
again. To change it, see docs/configuration.md"
  fi
  die "$1"
}

start() {
  memory=$(docker info --format '{{.MemTotal}}' 2>/dev/null) || memory=0
  if [ "${memory:-0}" -lt 7500000000 ] && [ -z "$(setting CLICKHOUSE_MEMORY)" ]; then
    warn "Docker has $((memory / 1000000)) MB of memory, and Argus should have 8 GB. Costly queries on
the SQL page can take up to 5 GB, and so stop other programs. CLICKHOUSE_MEMORY in
$dir/.env limits that"
  fi

  # ClickHouse runs as another user
  chmod a+r "$dir"/deployments/clickhouse/users.d/argus.xml "$dir"/deployments/clickhouse/config.d/argus.xml ||
    die "cannot make the ClickHouse settings readable"

  if [ "$local" = 1 ] && [ -z "${ARGUS_IMAGE:-$(setting ARGUS_IMAGE)}" ]; then
    say "Building Argus"
    compose build argus-server || die "the build failed"
    compose pull --policy missing --ignore-buildable || die "cannot download the images"
  else
    say "Downloading the images"
    compose pull --policy missing || die "cannot download the images"
  fi

  say "Starting Argus. The first time can take a minute"
  compose up -d --no-build --wait --wait-timeout 300 ||
    failed "Argus did not start. If a port is taken, set ARGUS_PORT, POSTGRES_PORT or REDIS_PORT
in $dir/.env, and run this again"

  # Also through the published port
  address=$(compose port argus-server 8080) || failed "Argus has no port"
  port=${address##*:}
  case $address in 0.0.0.0:* | '[::]:'*) address=127.0.0.1:$port ;; esac
  if command -v curl >/dev/null 2>&1; then
    tries=0
    until health=$(curl -fsS --noproxy '*' --max-time 15 "http://$address/health" 2>/dev/null); do
      tries=$((tries + 1))
      [ $tries -lt 15 ] || failed "Argus runs, but http://$address/health does not answer"
      sleep 2
    done
    case $health in *degraded*)
      warn "Argus runs, but cannot reach one of its databases. See: docker compose logs argus-server" ;;
    esac
    status=$(curl -fsS --noproxy '*' --max-time 15 "http://$address/api/v1/setup/status" 2>/dev/null) || status=
  fi

  public=$(setting ARGUS_PUBLIC_URL)
  public=${public:-http://localhost:$port}
  say
  say "Argus is running: $public"
  case ${status:-} in
    *'"needs_setup":false'*) ;;
    *)
      say
      say "To create the first admin, open $public/setup"
      say "and enter the setup code. This command shows it:"
      say
      say "  cd '$dir' && docker compose logs argus-server | grep setup_code | tail -n 1"
      ;;
  esac
  say
  say "Settings and passwords: $dir/.env"
  say "Stop it:                cd '$dir' && docker compose stop"
}

main() {
  local=0 env_only=0
  for arg in "$@"; do
    case $arg in
      --local) local=1 ;;
      --env-only) env_only=1 ;;
      -h | --help) usage; exit 0 ;;
      *) usage >&2; exit 2 ;;
    esac
  done
  umask 077
  # Compose would prefer these to what is in .env
  for name in $PASSWORDS ARGUS_QUERY_PASSWORD_SHA256; do unset "$name"; done

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 130' INT TERM

  check_docker
  if [ "$local" = 1 ]; then
    dir=$(cd "$(dirname "$0")" && pwd)
    [ -f "$dir/docker-compose.yml" ] && [ -f "$dir/Dockerfile" ] || die "--local works only in a clone of $REPO"
  else
    dir=${ARGUS_DIR:-$HOME/.argus}
    case $dir in /*) ;; *) dir=$PWD/$dir ;; esac
    fetch_release
    install_files
  fi
  write_env
  [ "$env_only" = 1 ] || start
}

# Last, so that a download that breaks off runs nothing
main "$@"
