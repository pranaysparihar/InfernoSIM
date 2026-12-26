# Kubernetes recovery lab

From the repository root, with Docker, kind, kubectl and Python 3 installed, run

```bash
bash scripts/kubernetes-smoke.sh /tmp/infernosim-kube-run
```

Use a new output directory. The script builds the local image unless
`INFERNOSIM_KUBE_IMAGE` names a local image to load. It creates a uniquely named,
single-node kind cluster with its own temporary kubeconfig and removes the
cluster on exit. It never selects a cluster from your normal kubeconfig.

The script mounts three synthetic logs from `examples/incident-v3.4` in the
simulator and uses a second pod to request `/__infernosim/proof` through the
ClusterIP Service. It computes the expected incident hash from the local logs.

| Case | What must be observed |
| --- | --- |
| Pod replacement | After deleting the serving pod, its replacement has a different UID and start time, the same revision and the same semantic proof. |
| Rolling update | A pod template environment change creates a new revision. Both replicas are ready together, the Service responds during the overlap and the new pod serves the same incident. |
| Service disruption | A selector change removes all ready endpoints and requests fail while the pod still serves direct requests. Restoring the selector restores traffic to the same pod. |

Inspect `kubernetes.json` in the output directory. A successful run requires
all three checks. Setup and incomplete runs exit nonzero. The rolling check
samples availability at specific points. It does not measure continuous uptime
or simulate a node or control-plane failure. The cluster uses an isolated
synthetic fixture with no external workload or production credentials.
