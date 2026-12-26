# Infrastructure recovery • v4.3.0 branch preview

A refund consumer can finish a write and die before it tells Kafka that the
message has been processed. When a new consumer receives that message, how
many refunds remain? This preview checks the database and consumer group
independently. It includes runnable reference applications and a bounded
explorer across four local labs.

## Release plan and acceptance

The v4.3 branch combines the infrastructure work proposed for v4.3 through
v5.0 in one preview. Each stage has a concrete release check.

| Order | Outcome | Dependencies | Acceptance |
| --- | --- | --- | --- |
| 1 | Distinguish a rolled-back write from a durable write with a missing acknowledgement | PostgreSQL 17, Kafka-compatible Redpanda, Go child worker | All twelve runs produce the expected durable count and final offset. Three unsafe runs show duplicates and one loses the refund. |
| 2 | Detect unsafe cache and lease recovery | Redis 7.4, Python with SQLite | Each of four faults exposes a duplicate in the unsafe client. The other twelve trials leave one refund. |
| 3 | Bound retries and recover after HTTP faults | Local Go HTTP services | All six safe controls pass and the paired unsafe controls violate the named checks. |
| 4 | Preserve simulator behavior across deployment changes | Docker, kind, kubectl, the branch image | Pod replacement, overlapping rollout and a confirmed Service outage and recovery preserve the expected incident proof. |
| 5 | Rerun the integrated release check from a trusted checkout | Previous stages, Go, Bash, Python 3 | All 19 scenario groups pass with JSON and JUnit evidence. The branch workflow packages a commit-specific Linux preview only after the test jobs pass. |

## Run from the branch

Use a new output path on each run. Go 1.26.12 or a later patched release,
Bash, Python 3, Docker, kind and kubectl are needed for the whole suite.
Run on Linux or macOS. The default test downloads container images on first use.

```bash
# The complete CI check. The script builds the CLI.
bash scripts/infra-ci.sh /tmp/infra-43-full

# Preview the order without starting a container or making a request.
go build -trimpath -o /tmp/infra-43 ./cmd/agent
/tmp/infra-43 infra explore --plan

# Check host dependencies without launching the labs.
/tmp/infra-43 infra doctor --labs recovery,network --json

# Repeat the network lab with independent reports.
/tmp/infra-43 infra explore --labs network --repeat 3 --report-dir /tmp/infra-43-repeat
/tmp/infra-43 infra verify --report-dir /tmp/infra-43-repeat/run-001

# Reproduce one unsafe case. Expect exit 1 and missing_refund.
/tmp/infra-43 infra reproduce --lab-root . --case unsafe-after-offset-commit \
  --report-dir /tmp/infra-43-loss

# Recheck a completed exploration without starting services.
/tmp/infra-43 infra verify --report-dir /tmp/infra-43-full

# Run only the paired network cases. No Docker or source checkout needed.
/tmp/infra-43 infra network --report-dir /tmp/infra-43-http

# Exercise the refund service with PostgreSQL and Kafka.
bash scripts/crash-recovery-smoke.sh /tmp/infra-43-recovery

# Choose a subset. Repeat the same parameters and use a fresh output path.
/tmp/infra-43 infra explore --lab-root . --labs recovery,network,redis \
  --seed 43 --budget 2 --report-dir /tmp/infra-43-subset
```

Use the `case_id` from a refund report with `infra reproduce --case`. The
command starts disposable services, checks exactly one case and exits 0 for
a pass, 1 for a confirmed violation or 2 for an invalid experiment.
The `timeline` in `recovery.json` records the delivery, crash, durable count
and consumer group offset at each step. An offset of -1 means no commit.

`explore`, `network`, `recovery` and `reproduce` accept `--repeat` from 1
to 100. Values above 1 produce `run-001`, `run-002` and so on. A confirmed
violation carries exit 1 across the remaining runs. Invalid runs stop the
sequence. Verify each repeated exploration in its own directory.

Only point `--lab-root` at a checkout you trust. It authorizes execution of
the selected repository scripts. The explorer uses a seed to order the labs,
and a budget of 1–4 whole labs to preserve each control pair. The seed does
not control kernel timing, broker scheduling, or Kubernetes readiness.
`plan.json` lists selected and deferred labs. `exploration.json` associates
each stable scenario ID with its evidence. The root JUnit, HTML and SARIF
reports describe the control results. A subset pass covers only selected labs.

`infra verify` checks a passing report offline. It recomputes the case list
and order, rechecks the per-case JSON observations and compares each file's
SHA-256 digest against the saved summary. It exits 2 on missing, inconsistent
or modified evidence. Keep the original summary from a trusted run. Digests
detect drift relative to that summary, and cannot establish the authenticity
of a replaced bundle. Verification uses recorded observations. Only a fresh
run inspects live database, broker and cluster state.

## What the worker does

1. Create a fresh random PostgreSQL schema, a one-partition topic and a consumer
   group. Publish one synthetic refund of 2,500 cents at offset zero.
2. Start the CLI's worker in a child process with automatic offset commits
   disabled. It checks the exact delivery and blocks at the selected boundary.
3. The parent kills that child, waits for its exit and reads the durable effects
   through a fresh read-only transaction. A separate Kafka client checks the
   committed group offset. Unexpected state stops the run before restart.
4. For crashes before acknowledgement, a replacement must receive the same payload at
   offset zero. It completes processing and commits the next offset, one.
   The parent independently checks the final database and group offset again.

The safe worker claims the business ID and writes the effect within one
transaction. The unsafe control writes an effect for every delivery. Mode
does not enter the single-run verdict. A baseline processes the message once
without a kill or restart.

| Boundary | Durable effects after the kill | Safe final | Unsafe final |
| --- | ---: | ---: | ---: |
| `none` | No kill | 1 | 1 |
| `before-db-commit` | 0 | 1 | 1 |
| `after-db-commit` | 1 | 1 | 2 |
| `lost-db-response` | 1 | 1 | 2 |
| `lost-http-response` | 1 | 1 | 2 |
| `after-offset-commit` | Safe 1, unsafe 0 | 1 | 0 |

For `after-offset-commit`, the safe worker commits the refund before
acknowledging Kafka. The unsafe worker acknowledges first and dies before
writing the refund. Both groups must show a committed offset of 1. A fresh
consumer in the same group must read a marker at offset 1 and advance the
group to 2. The lab then checks the durable count again. A timeout or an
unexpected delivery invalidates the experiment. Only a confirmed skip with
zero refunds proves `missing_refund` in this case.

The lost database receipt case consumes the complete PostgreSQL COMMIT reply
below pgx on a dedicated plaintext loopback connection. It closes the connection
before the driver receives that reply. An unrelated transport error cannot
establish the fault. The HTTP case crosses Kafka, an HTTP refund service
and PostgreSQL. The service commits and closes the first connection without
a response. The campaign requires two POSTs and exactly one lost receipt.

For one case, supply `INFERNOSIM_POSTGRES_DSN` through the environment and
a disposable loopback broker. The CLI requires a fresh schema and topic for
each run. The standalone command leaves them available for inspection under
the reported run ID. Use the wrapper above for automatic container cleanup.
The database response-loss case requires `sslmode=disable` in this local lab.

```bash
/tmp/infra-43 infra recovery --broker 127.0.0.1:9092 \
  --mode unsafe --crash after-db-commit --report-dir /tmp/infra-43-unsafe
```

Single-case exit 0 means one refund, exit 1 means a verified effect-count
violation and exit 2 means invalid setup or incomplete proof. The deliberately
unsafe post-commit command above should exit 1 with `duplicate_refund`.
Repeat with `--mode safe` and a fresh path. Inspect `recovery.json` for the
attempt-by-attempt counts and offsets. The combined check requires expected
unsafe violations. Use the root JUnit for CI and keep per-case failures as
diagnostic evidence.

## Other labs and boundaries

- [Redis](../examples/redislab/README.md) checks expired leases, stale fills,
  real eviction and a lost reply. A separate SQLite store records effects.
- The network lab uses loopback HTTP. It compares a 150 ms deadline against
  a 350 ms delay, switches to a healthy route during a partial outage, limits
  an eight-caller retry burst, opens and recovers a circuit breaker, loses a
  refund receipt, and bounds nested retries. The breaker uses logical call
  slots. The receipt check uses an in-memory destination.
- [Kubernetes](../examples/kubernetes/README.md) creates its own temporary
  kind cluster and kubeconfig. The rollout changes an environment value on
  the same image and samples availability. It never deploys to an existing
  cluster.

The preview exercises synthetic reference workers and controlled schedules.
It has no generic workload attachment, disk failure simulation, replicated
broker failover or exhaustive interleaving coverage. A lab result makes no
claim about a production provider's exactly-once guarantees.

## Branch deployment

Pushes to `codex/v4.3-crash-recovery` run CI. The infrastructure job deploys
the branch image into a disposable cluster, verifies it and tears it down.
A successful branch run retains an Actions preview archive and checksum for
14 days. No main merge, release tag, Homebrew update, public container tag
or persistent cluster is part of this workflow. To roll back locally, run the
previous binary or image. Each lab creates independent state.
