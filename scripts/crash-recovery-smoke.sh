#!/usr/bin/env bash
# Run every crash boundary against fresh PostgreSQL and Redpanda containers.
set -euo pipefail
umask 077
if [[ $# != 1 || -z $1 ]]; then
  echo "Usage: bash scripts/crash-recovery-smoke.sh NEW_OUTPUT_DIR" >&2
  exit 2
fi
SELECTED=${INFERNOSIM_RECOVERY_CASE:-}
if [[ -n "$SELECTED" && ! "$SELECTED" =~ ^(safe|unsafe)-(none|before-db-commit|after-db-commit|lost-db-response|lost-http-response|after-offset-commit)$ ]]; then
  echo "Unknown recovery case" >&2
  exit 2
fi
ROOT=$(cd "$(dirname "$0")/.." && pwd)
mkdir -- "$1"
OUT=$(cd "$1" && pwd)
cd "$ROOT"

POSTGRES_IMAGE=docker.io/library/postgres:17-alpine@sha256:84962f84a57fd2e6333de040999ad81cb6497e10bbf428579955fec06c5db325
REDPANDA_IMAGE=docker.io/redpandadata/redpanda:v25.2.9@sha256:bd6c35647153a4dbc19507c8037dcca0802484c23e6e5fbb97591a62539e313a
WORK=$(mktemp -d)
cleanup() {
  for service in postgres redpanda; do
    if [[ -s "$WORK/$service.cid" ]]; then
      docker rm -fv "$(cat "$WORK/$service.cid")" >/dev/null || true
    fi
  done
  if [[ -s "$WORK/network" ]]; then
    docker network rm "$(cat "$WORK/network")" >/dev/null || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

wait_ready() {
  local container=$1
  shift
  for ((attempt = 0; attempt < 60; attempt++)); do
    if docker exec "$container" "$@" >/dev/null 2>&1; then return; fi
    sleep 1
  done
  echo "$container did not become ready" >&2
  docker logs --tail 50 "$container" >&2
  exit 1
}

go build -trimpath -o "$WORK/infernosim" ./cmd/agent
LAB="infernosim-recovery-$(python3 -c 'import secrets; print(secrets.token_hex(8))')"
PASSWORD=$(python3 -c 'import secrets; print(secrets.token_hex(24))')
docker network create "$LAB" > "$WORK/network"
POSTGRES_PASSWORD=$PASSWORD docker run --detach --network "$LAB" \
  --name "$LAB-pg" --cidfile "$WORK/postgres.cid" --env POSTGRES_PASSWORD \
  --publish 127.0.0.1::5432 "$POSTGRES_IMAGE" >/dev/null

# Let Docker reserve the actual ports. Start the broker only once its
# advertised address matches the host-side endpoint the worker will use.
docker run --detach --network "$LAB" --name "$LAB-rp" --cidfile "$WORK/redpanda.cid" \
  --publish 127.0.0.1::19092 --entrypoint /bin/sh "$REDPANDA_IMAGE" -ec '
    while ! test -s /tmp/advertise; do sleep 0.1; done
    exec /entrypoint.sh redpanda start --overprovisioned --smp 1 --memory 512M \
      --reserve-memory 0M --node-id 0 --check=false \
      --kafka-addr internal://0.0.0.0:9092,external://0.0.0.0:19092 \
      --advertise-kafka-addr internal://127.0.0.1:9092,external://"$(cat /tmp/advertise)"
  ' >/dev/null
BROKER=$(docker port "$LAB-rp" 19092/tcp)
DATABASE=$(docker port "$LAB-pg" 5432/tcp)
[[ "$BROKER" =~ ^127\.0\.0\.1:[0-9]+$ && "$DATABASE" =~ ^127\.0\.0\.1:[0-9]+$ ]]
docker exec "$LAB-rp" /bin/sh -ec 'echo "$1" > /tmp/advertise' sh "$BROKER"
wait_ready "$LAB-pg" pg_isready -h 127.0.0.1 -U postgres
wait_ready "$LAB-rp" rpk cluster info -X brokers=127.0.0.1:9092
DSN="postgres://postgres:$PASSWORD@$DATABASE/postgres?sslmode=disable"
if [[ -z "$SELECTED" ]]; then
  INFERNOSIM_TEST_POSTGRES_DSN=$DSN go test -count=1 ./pkg/crashrecovery -run Postgres
fi

for mode in safe unsafe; do
  for crash in none before-db-commit after-db-commit lost-db-response lost-http-response after-offset-commit; do
    if [[ -n "$SELECTED" && "$SELECTED" != "$mode-$crash" ]]; then continue; fi
    report="$OUT/$mode-$crash"
    code=0
    INFERNOSIM_POSTGRES_DSN=$DSN "$WORK/infernosim" infra recovery \
      --broker "$BROKER" --mode "$mode" --crash "$crash" --report-dir "$report" || code=$?
    LAB_PASSWORD=$PASSWORD python3 - "$report" "$mode" "$crash" "$code" <<'PY'
import json
import os
from pathlib import Path
import sys
import xml.etree.ElementTree as ET

path, mode, crash, code = sys.argv[1:]
duplicate = mode == "unsafe" and crash in ("after-db-commit", "lost-db-response", "lost-http-response")
offset_first = crash == "after-offset-commit"
missing = offset_first and mode == "unsafe"
if int(code) != int(duplicate or missing):
    raise SystemExit(f"{mode} {crash} returned unexpected status {code}")
for artifact in Path(path).iterdir():
    if artifact.is_file() and os.environ["LAB_PASSWORD"].encode() in artifact.read_bytes():
        raise SystemExit("Temporary database password leaked into recovery artifacts")
report = json.loads((Path(path) / "recovery.json").read_text())
expected = {
    "version": 1, "seed_offset": 0,
    "mode": mode, "crash": crash, "status": "failed" if duplicate or missing else "passed",
    "redelivered": crash != "none" and not offset_first, "effects": 0 if missing else 2 if duplicate else 1,
    "committed_offset": 2 if offset_first else 1,
    "failure": "missing_refund" if missing else "duplicate_refund" if duplicate else "",
}
if crash == "lost-http-response":
    expected.update(http_requests=2, lost_responses=1)
for field, value in expected.items():
    actual = report.get(field, "" if field == "failure" else None)
    if type(actual) is not type(value) or actual != value:
        raise SystemExit(f"{mode} {crash} expected {field}={value!r}, got {actual!r}")
attempts = []
if crash != "none":
    attempts.append({"attempt": 1, "delivery_offset": 0, "boundary": crash, "killed": True,
                     "durable_effects": 0 if missing or crash == "before-db-commit" else 1,
                     "committed_offset": 1 if offset_first else -1})
attempts.append({"attempt": len(attempts) + 1, "delivery_offset": 1 if offset_first else 0,
                 "boundary": "sentinel-acknowledged" if offset_first else "acknowledged",
                 "killed": False, "durable_effects": expected["effects"],
                 "committed_offset": expected["committed_offset"]})
if report.get("attempts") != attempts:
    raise SystemExit(f"{mode} {crash} unexpected delivery history")
suite = ET.parse(Path(path) / "infernosim-report.junit.xml")
if not suite.findall(".//testcase") or bool(suite.findall(".//failure")) != (duplicate or missing):
    raise SystemExit(f"{mode} {crash} inconsistent JUnit verdict")
PY
  done
done
echo "Verified ${SELECTED:-all twelve recovery controls}. Reports retained in $OUT"
