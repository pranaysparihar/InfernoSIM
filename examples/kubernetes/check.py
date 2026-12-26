"""Check the temporary kind cluster provisioned by scripts/kubernetes-smoke.sh."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time


work, cluster, image, out = sys.argv[1:]
if not re.fullmatch(r"infernosim-[0-9a-f]{16}", cluster) or os.getenv("KUBECONFIG") != str(Path(work) / "config"):
    raise SystemExit("Run through scripts/kubernetes-smoke.sh")
context = "kind-" + cluster


def kubectl(*args, manifest=None):
    command = ["kubectl", "--kubeconfig", os.environ["KUBECONFIG"], "--context", context,
               "--namespace", "default", "--cache-dir", str(Path(work) / "cache"), *args]
    return subprocess.run(command, input=manifest, stdout=subprocess.PIPE, check=True,
                          text=True, timeout=120).stdout.strip()


def get(*args):
    return json.loads(kubectl("get", *args, "-o", "json"))


def wait(description, check):
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        time.sleep(0.5)
    raise RuntimeError(f"Timed out waiting for {description}")


def ready_pods():
    pods = get("pods", "-l", "app=simulator")["items"]
    return [p for p in pods if not p["metadata"].get("deletionTimestamp")
            and any(c["type"] == "Ready" and c["status"] == "True"
                    for c in p["status"].get("conditions", []))]


def endpoints():
    slices = get("endpointslices", "-l", "kubernetes.io/service-name=simulator")["items"]
    return {e["targetRef"]["uid"] for s in slices for e in (s.get("endpoints") or [])
            if e["conditions"]["ready"]}


def proof(address):
    # Keep transport failures separate from kubectl or container failures.
    result = kubectl("exec", "probe", "--", "sh", "-ec",
                     'wget -T 3 -qO- "$1" || echo unavailable', "sh",
                     f"http://{address}:19001/__infernosim/proof")
    if result == "unavailable":
        return None
    data = json.loads(result)
    if data["incident_hash"] != fixture_hash or not data["semantic_hash"]:
        raise RuntimeError("Service responded with the wrong fixture")
    return data


def snapshot():
    kubectl("rollout", "status", "deployment/simulator", "--timeout=90s")
    pods = ready_pods()
    if len(pods) != 1:
        raise RuntimeError("Expected a single ready pod after rollout")
    pod = pods[0]
    uid = pod["metadata"]["uid"]
    wait("Service endpoint", lambda: endpoints() == {uid})
    address = pod["status"]["podIP"]
    direct = wait("pod proof", lambda: proof(address))
    routed = wait("Service proof", lambda: proof(service_ip))
    if direct != routed:
        raise RuntimeError("Service and active pod returned different proofs")
    revision = get("deployment/simulator")["metadata"]["annotations"]["deployment.kubernetes.io/revision"]
    return {"pod": pod["metadata"]["name"], "uid": uid, "ip": address,
            "image_id": pod["status"]["containerStatuses"][0]["imageID"],
            "revision": int(revision), "started_at": routed["started_at"],
            "semantic_hash": routed["semantic_hash"]}


def check_replacement(previous, current, rolling):
    if (previous["uid"] == current["uid"] or previous["started_at"] == current["started_at"]
            or previous["image_id"] != current["image_id"]
            or previous["revision"] + int(rolling) != current["revision"]
            or previous["semantic_hash"] != current["semantic_hash"]):
        raise RuntimeError("Unexpected pod identity, deployment revision or simulator state")


def set_route(disabled):
    patch = {"spec": {"selector": {"paused": "true" if disabled else None}}}
    kubectl("patch", "service/simulator", "--type=merge", "-p", json.dumps(patch))


report = {"status": "invalid", "image": image, "cases": []}
try:
    # Verify exactly the synthetic incident mounted in the simulator, including
    # filename separators used by simserver.hashFiles.
    fixture = Path("examples/incident-v3.4")
    names = ["inbound.log", "outbound.log", "messages.log"]
    fixture_hash = hashlib.sha256(b"".join(
        name.encode() + b"\x00" + (fixture / name).read_bytes() + b"\x00" for name in names
    )).hexdigest()
    report["incident_hash"] = fixture_hash
    kubectl("create", "configmap", "fixture", *(f"--from-file={fixture / n}" for n in names))
    template = Path(__file__).with_name("lab.yaml").read_text()
    kubectl("apply", "-f", "-", manifest=template.replace("IMAGE_FROM_KIND", json.dumps(image)))
    kubectl("wait", "--for=condition=Ready", "pod/probe", "--timeout=90s")
    service_ip = get("service/simulator")["spec"]["clusterIP"]
    baseline = snapshot()
    report["baseline"] = baseline

    kubectl("delete", "pod", baseline["pod"], "--timeout=60s")
    wait("replacement pod", ready_pods)
    replacement = snapshot()
    check_replacement(baseline, replacement, rolling=False)
    report["cases"].append({"id": "pod-replacement", "status": "passed", "after": replacement})

    kubectl("set", "env", "deployment/simulator", "LAB_REVISION=2")
    wait("overlapping ready replicas", lambda: len(ready_pods()) == 2)
    if not proof(service_ip):
        raise RuntimeError("Service unavailable during rolling update")
    updated = snapshot()
    check_replacement(replacement, updated, rolling=True)
    report["cases"].append({"id": "rolling-update", "status": "passed", "after": updated,
                            "ready_during_rollout": 2, "service_probe_during_rollout": "passed"})

    set_route(disabled=True)
    wait("empty Service endpoints", lambda: not endpoints())
    wait("failed Service request", lambda: proof(service_ip) is None)
    direct = proof(updated["ip"])
    if not direct or direct["started_at"] != updated["started_at"]:
        raise RuntimeError("Target pod unhealthy during Service disruption")
    set_route(disabled=False)
    recovered = snapshot()
    if recovered != updated:
        raise RuntimeError("Pod changed during Service disruption")
    report["cases"].append({"id": "service-disruption", "status": "passed", "after": recovered,
                            "ready_endpoints_during_disruption": 0, "direct_pod_probe": "passed",
                            "service_probe_during_disruption": "unavailable"})
    report["status"] = "passed"
finally:
    (Path(out) / "kubernetes.json").write_text(json.dumps(report, indent=2) + "\n")
