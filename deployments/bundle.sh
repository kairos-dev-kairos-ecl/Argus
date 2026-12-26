#!/bin/sh
# Packs what a computer needs to run Argus with Compose, for a release.
#
#   sh deployments/bundle.sh IMAGE OUTPUT.tar.gz
#
# IMAGE replaces the one that a clone builds. Give it with its digest: the checksum of
# the package then covers the image too.
set -eu

[ $# -eq 2 ] || { echo "usage: $0 IMAGE OUTPUT.tar.gz" >&2; exit 2; }
image=$1 output=$2
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/deployments/clickhouse/users.d" "$work/deployments/clickhouse/config.d"
sed -e "s|argus:local|$image|" -e '/^    build: \.$/d' -e '/deployments\/bundle.sh$/d' \
  "$root/docker-compose.yml" > "$work/docker-compose.yml"
grep -qF "image: \${ARGUS_IMAGE:-$image}" "$work/docker-compose.yml" ||
  { echo "docker-compose.yml has no argus:local to replace" >&2; exit 1; }
! grep -q '^ *build:' "$work/docker-compose.yml" ||
  { echo "docker-compose.yml still has a build section" >&2; exit 1; }
cp "$root/.env.example" "$work/"
for file in users.d/argus.xml config.d/argus.xml; do
  cp "$root/deployments/clickhouse/$file" "$work/deployments/clickhouse/$file"
done
find "$work" -type d -exec chmod 755 {} +
find "$work" -type f -exec chmod 644 {} +
tar -czf "$output" -C "$work" docker-compose.yml .env.example deployments
