#!/bin/sh
# Installs Argus with install.sh as test/stack.sh does, uses it, restarts it, and breaks
# it in the ways that users do. Removes everything at the end. Takes about 3 minutes.
#
#   sh test/smoke_test.sh
#
# The variables of test/stack.sh work here too, such as ARGUS_IMAGE.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
stack=$work/stack
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-argus-test-smoke}"
cleanup() {
  status=$?
  trap - EXIT
  if [ "$status" -ne 0 ] && [ -f "$stack/argus/.env" ]; then
    (cd "$stack/argus" && docker compose ps -a && docker compose logs --tail 40) || true
  fi
  [ ! -f "$stack/argus/.env.saved" ] || mv "$stack/argus/.env.saved" "$stack/argus/.env"
  [ ! -d "$stack" ] || sh "$root/test/stack.sh" down "$stack" || status=1
  rm -rf "$work"
  [ "$status" -ne 0 ] || echo "All checks passed"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

section() { printf '\n== %s\n' "$*"; }
ok() { echo "ok: $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
equal() { [ "$2" = "$3" ] || fail "$1: want $3, got $2"; ok "$1"; }        # NAME GOT WANT
has() { case $2 in *"$3"*) ok "$1" ;; *) fail "$1: no '$3' in: $2" ;; esac; } # NAME TEXT PART

section "Compose without .env"
mkdir "$work/bare"
cp "$root/docker-compose.yml" "$work/bare/"
# One at a time: some versions of Compose name only the first that is missing
required="POSTGRES_PASSWORD CLICKHOUSE_PASSWORD REDIS_PASSWORD ARGUS_QUERY_PASSWORD ARGUS_QUERY_PASSWORD_SHA256"
for name in $required; do
  if out=$(
    cd "$work/bare"
    for other in $required; do export "$other=x"; done
    unset "$name"
    docker compose config 2>&1
  ); then fail "it was accepted without $name"; fi
  has "$name is required" "$out" "$name is missing a value: run the installer or copy .env.example"
done

section "Install"
sh "$root/test/stack.sh" up "$stack" > "$work/vars" 2> "$work/install.log" || { cat "$work/install.log"; fail "install.sh"; }
. "$work/vars"
url=$ARGUS_ACCEPTANCE_URL dir=$ARGUS_ACCEPTANCE_DIR
compose() { (cd "$dir" && docker compose "$@"); }
setting() { sed -n "s/^$1=//p" "$dir/.env"; }
install() { HOME=$stack/home ARGUS_DIR=$dir ARGUS_DOWNLOAD_URL=file://${1:-$stack/release} sh "$root/install.sh" 2>&1; }
api() { # METHOD PATH [curl arguments]; prints the body and then the status
  method=$1 path=$2; shift 2
  curl -sS --noproxy '*' --max-time 30 -b "$work/jar" -c "$work/jar" -X "$method" -w '\n%{http_code}' "$@" "$url$path"
}
status_of() { printf '%s\n' "$1" | tail -n 1; }
field() { printf '%s\n' "$1" | sed -n 's/.*"'"$2"'":"\([^"]*\)".*/\1/p' | head -n 1; }

has "says where it is" "$(cat "$work/install.log")" "Argus is running: $url"
for name in POSTGRES_PASSWORD CLICKHOUSE_PASSWORD REDIS_PASSWORD ARGUS_QUERY_PASSWORD; do
  value=$(setting $name)
  equal "$name has 64 characters" ${#value} 64
  ! grep -q "$value" "$work/install.log" || fail "the installer printed $name"
  ! ps axww -o args | grep -v grep | grep -q "$value" || fail "$name is in a command line"
done
equal "all passwords are different" "$(sed -n 's/^[A-Z_]*PASSWORD=//p' "$dir/.env" | sort -u | wc -l | tr -d ' ')" 4
equal "only the owner can read .env" "$(ls -l "$dir/.env" | cut -c1-10)" "-rw-------"
[ -z "$(ls "$dir"/.env.new.* 2>/dev/null)" ] || fail "a temporary file with passwords is left"

section "What is open"
equal "dashboard" "$(compose port argus-server 8080)" "127.0.0.1:$(setting ARGUS_PORT)"
equal "PostgreSQL" "$(compose port postgres 5432)" "127.0.0.1:$(setting POSTGRES_PORT)"
equal "Redis" "$(compose port redis 6379)" "127.0.0.1:$(setting REDIS_PORT)"
equal "number of published ports" "$(compose ps -q | xargs docker inspect --format '{{range .HostConfig.PortBindings}}{{len .}} {{end}}' | tr -cd 1 | wc -c | tr -d ' ')" 3
has "Redis wants a password" "$(compose exec -T redis sh -c 'unset REDISCLI_AUTH; redis-cli ping')" NOAUTH
equal "metrics are not on the web port" "$(status_of "$(api GET /metrics)")" 404
gateway=$(docker network inspect "${COMPOSE_PROJECT_NAME}_default" --format '{{(index .IPAM.Config 0).Gateway}}')
for address in "http://$gateway:$(setting ARGUS_PORT)" http://1.1.1.1 http://example.com http://postgres:5432 http://redis:6379; do
  out=$(compose exec -T clickhouse wget -T 5 -q -O /dev/null "$address" 2>&1) && fail "ClickHouse reaches $address"
  case $out in *unreachable* | *"bad address"* | *"timed out"*) ok "ClickHouse does not reach $address" ;; *) fail "$address: $out" ;; esac
done
if compose exec -T clickhouse touch /var/lib/clickhouse/user_files/x 2>/dev/null; then fail "user_files is writable"; fi
equal "user_files is empty" "$(compose exec -T clickhouse ls -A /var/lib/clickhouse/user_files)" ""

section "Setup, login, signal"
code=$(compose logs --no-log-prefix argus-server | sed -n 's/.*"setup_code":"\([^"]*\)".*/\1/p' | tail -n 1)
[ -n "$code" ] || fail "no setup code in the log"
email=admin@example.com
password=$(od -An -tx1 -N12 /dev/urandom | tr -d ' \n')
csrf=$(curl -sS --noproxy '*' -c "$work/jar" -o /dev/null -D - "$url/api/v1/auth/csrf-token" | tr -d '\r' | sed -n 's/^[Xx]-[Cc][Ss][Rr][Ff]-[Tt]oken: //p')
setup() {
  api POST /api/v1/auth/setup -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' -d \
    '{"setup_code":"'"$1"'","email":"'$email'","password":"'"$password"'","display_name":"Admin","instance_name":"Test","app_name":"My app","app_id":"my-app"}'
}
login() {
  api POST /api/v1/auth/login -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' "$@" \
    -d '{"email":"'$email'","password":"'"$password"'"}'
}
equal "setup with a wrong code" "$(status_of "$(setup AAAAAAAAAAAAAAAAAAAAAAAAAA)")" 403
out=$(setup "$code")
equal "setup" "$(status_of "$out")" 200
key=$(field "$out" api_key)
[ -n "$key" ] || fail "no API key"
send() { # ID
  api POST /v1/signals -H "X-Argus-API-Key: $key" -H 'Content-Type: application/json' -d \
    '{"signal_id":"'"$1"'","trace_id":"t1","timestamp":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'","source":{"app_id":"my-app","sdk_version":"1"},"layer":"L10_APPLICATION","category":"test.signal","severity":"INFO"}'
}
out=$(login -H 'X-Forwarded-For: 203.0.113.9')
equal "login" "$(status_of "$out")" 200
token=$(field "$out" access_token)
equal "send a signal" "$(status_of "$(send before-restart)")" 201
stored() { # ID
  tries=0
  until out=$(api GET '/v1/signals?app_id=my-app' -H "Authorization: Bearer $token") && case $out in *"$1"*) ;; *) false ;; esac; do
    tries=$((tries + 1)); [ $tries -lt 20 ] || fail "signal $1 is not there: $out"; sleep 1
  done
  ok "read the signal $1"
}
stored before-restart
out=$(api POST /api/v1/query -H "Authorization: Bearer $token" -H 'Content-Type: application/json' -d '{"sql":"SELECT count() AS n FROM signals"}')
equal "a query on the SQL page" "$(status_of "$out")" 200
out=$(api GET /api/v1/health/details -H "Authorization: Bearer $token")
case $out in *unhealthy* | *degraded* | *"not connected"*) fail "a database is not connected: $out" ;; esac
has "all databases are connected" "$out" '"status":"healthy"'
out=$(api GET /api/v1/auth/sessions -H "Authorization: Bearer $token")
case $out in *203.0.113.9*) fail "a forged X-Forwarded-For was believed" ;; esac
echo "This computer's address as Argus sees it: $(field "$out" ip_address) (gateway: $gateway)"

section "Everything stopped, removed and started again"
send just-before-stop >/dev/null
keys() { docker run --rm --label argus-test=1 --network none -v "${COMPOSE_PROJECT_NAME}_argus_data:/d:ro" --user 65532 --entrypoint sh \
  "$(compose config --images | grep redis)" -c 'cd /d && sha256sum *.pem *.key'; }
before=$(keys)
compose down 2>/dev/null
compose up -d --wait 2>/dev/null || fail "it does not start again"
equal "the same keys" "$(keys)" "$before"
equal "the login still works" "$(status_of "$(api GET /api/v1/auth/sessions -H "Authorization: Bearer $token")")" 200
stored before-restart
stored just-before-stop
equal "the API key still works" "$(status_of "$(send after-restart)")" 201

section "ClickHouse stops by itself"
id=$(compose ps -q clickhouse)
compose exec -T clickhouse sh -c 'kill 1'
tries=0
until [ "$(docker inspect --format '{{.RestartCount}}' "$id")" = 1 ]; do
  tries=$((tries + 1)); [ $tries -lt 60 ] || fail "Docker did not restart it"; sleep 1
done
compose up -d --wait 2>/dev/null || fail "ClickHouse does not come back"
ok "Docker restarted it"
stored after-restart
equal "send a signal" "$(status_of "$(send after-kill)")" 201
stored after-kill

section "Install again"
before=$(cat "$dir/.env")
out=$(install) || fail "$out"
equal ".env is unchanged" "$(cat "$dir/.env")" "$before"
case $out in *setup_code*) fail "it still speaks of the setup" ;; esac
stored before-restart

section "Downloads that go wrong"
cp -R "$stack/release" "$work/bad"
echo x >> "$work/bad/argus-compose.tar.gz"
if out=$(install "$work/bad"); then fail "a changed file was accepted"; fi
has "a changed file" "$out" "does not have the checksum in the release. Nothing was changed"
rm "$work/bad/argus-compose.tar.gz"
if out=$(install "$work/bad"); then fail "a missing file was accepted"; fi
has "a missing file" "$out" "cannot download"
equal "Argus still runs" "$(status_of "$(api GET /health)")" 200

section "A volume with another password"
mv "$dir/.env" "$dir/.env.saved"
if out=$(install); then fail "it started without the password"; fi
has ".env is gone" "$out" "there is a database from an earlier install"
[ ! -e "$dir/.env" ] || fail "it wrote a new .env"
sed "s/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=wrong/" "$dir/.env.saved" > "$dir/.env"
if out=$(install); then fail "it started with a wrong password"; fi
has ".env is wrong" "$out" "PostgreSQL does not accept the password"
equal "no loop" "$(compose ps -q --status running --status restarting argus-server)" ""
mv "$dir/.env.saved" "$dir/.env"
out=$(install) || fail "$out"
ok "it starts with the right one"
stored before-restart
echo
