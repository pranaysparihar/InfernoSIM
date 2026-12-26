#!/usr/bin/env bash
# A trusted source checkout, Go, Python 3, Docker, kind and kubectl are required.
set -euo pipefail
umask 077
if [[ $# != 1 || -z $1 ]]; then
  echo "Usage: bash scripts/infra-ci.sh NEW_OUTPUT_DIR" >&2
  exit 2
fi
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT=$(python3 -c 'import os,sys; print(os.path.abspath(sys.argv[1]))' "$1")
cd "$ROOT"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
go build -trimpath -o "$WORK/infernosim" ./cmd/agent
"$WORK/infernosim" infra explore --lab-root "$ROOT" --report-dir "$OUT"
"$WORK/infernosim" infra verify --report-dir "$OUT"
python3 - "$OUT" <<'PY'
import json
from pathlib import Path
import sys
import xml.etree.ElementTree as ET

out = Path(sys.argv[1])
proof = json.loads((out / "exploration.json").read_text())
expected = {"recovery", "redis", "network", "kubernetes"}
if (proof["status"] != "passed" or set(proof["plan"]["selected"]) != expected
        or proof["plan"].get("deferred") or len(proof["cases"]) != 18):
    raise SystemExit("Integration run did not cover all four labs and 18 scenario groups")
for case in proof["cases"]:
    if case["status"] != "passed" or not all((out / path).is_file() for path in case["evidence"]):
        raise SystemExit("Bad scenario evidence for " + case["id"])
suite = ET.parse(out / "infernosim-report.junit.xml")
if len(suite.findall(".//testcase")) != 18 or suite.findall(".//failure"):
    raise SystemExit("Inconsistent JUnit summary")
print("All 18 infrastructure scenario groups verified")
PY
