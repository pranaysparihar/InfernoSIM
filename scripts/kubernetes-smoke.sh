#!/usr/bin/env bash
# Disposable, single-node Kubernetes test. Never use the caller's kubeconfig.
set -euo pipefail
umask 077
if [[ $# != 1 || -z $1 ]]; then
  echo "Usage: bash scripts/kubernetes-smoke.sh NEW_OUTPUT_DIR" >&2
  exit 2
fi
ROOT=$(cd "$(dirname "$0")/.." && pwd)
mkdir -- "$1"
OUT=$(cd "$1" && pwd)
cd "$ROOT"
LAB="infernosim-$(python3 -c 'import secrets; print(secrets.token_hex(8))')"
NODE=kindest/node:v1.35.0@sha256:4613778f3cfcd10e615029370f5786704559103cf27bef934597ba562b269661
WORK=$(mktemp -d)
export KUBECONFIG="$WORK/config" KIND_EXPERIMENTAL_PROVIDER=docker
created=0
built=0
cleanup() {
  if (( created )); then
    kind delete cluster --name "$LAB" --kubeconfig "$KUBECONFIG"
  fi
  if (( built )); then docker image rm "$IMAGE" >/dev/null; fi
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

IMAGE=${INFERNOSIM_KUBE_IMAGE:-infernosim:$LAB}
if [[ -z ${INFERNOSIM_KUBE_IMAGE:-} ]]; then
  docker build --tag "$IMAGE" .
  built=1
fi
docker image inspect --format 'Loading {{.Id}}' "$IMAGE"
kind get clusters > "$WORK/existing"
if grep -Fxq "$LAB" "$WORK/existing"; then
  echo "Cluster name already in use" >&2
  exit 1
fi
created=1
kind create cluster --name "$LAB" --image "$NODE" --wait 120s --kubeconfig "$KUBECONFIG"
kind load docker-image --name "$LAB" "$IMAGE"
python3 examples/kubernetes/check.py "$WORK" "$LAB" "$IMAGE" "$OUT"
echo "Kubernetes smoke passed. Report retained in $OUT/kubernetes.json"
