#!/usr/bin/env bash
# This fixture changes the Redis memory policy and disconnects a client.
# Always provision an isolated container. Never accept an existing server.
set -euo pipefail
umask 077
if [[ $# != 1 || -z $1 ]]; then
  echo "Usage: bash scripts/redis-smoke.sh NEW_OUTPUT_DIR" >&2
  exit 2
fi
ROOT=$(cd "$(dirname "$0")/.." && pwd)
mkdir -- "$1"
OUT=$(cd "$1" && pwd)
IMAGE=docker.io/library/redis:7.4-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe
WORK=$(mktemp -d)
cleanup() {
  if [[ -s "$WORK/redis.cid" ]]; then
    docker rm -fv "$(cat "$WORK/redis.cid")" >/dev/null || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

export REDIS_LAB_PASSWORD
REDIS_LAB_PASSWORD=$(python3 -c 'import secrets; print(secrets.token_hex(24))')
docker run --detach --cidfile "$WORK/redis.cid" --publish 127.0.0.1::6379 \
  --env REDIS_LAB_PASSWORD --entrypoint /bin/sh "$IMAGE" -ec '
    exec docker-entrypoint.sh redis-server --save "" --appendonly no \
        --maxmemory-policy volatile-ttl --requirepass "$REDIS_LAB_PASSWORD"
  ' >/dev/null
ADDRESS=$(docker port "$(cat "$WORK/redis.cid")" 6379/tcp)
[[ "$ADDRESS" =~ ^127\.0\.0\.1:[0-9]+$ ]]
python3 "$ROOT/examples/redislab/run.py" "${ADDRESS##*:}" "$OUT" "$IMAGE"
echo "Redis recovery controls passed. Evidence in $OUT/redis.json"
