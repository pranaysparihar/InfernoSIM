# Redis recovery controls

Run from a checkout with Docker and Python 3.

```bash
bash scripts/redis-smoke.sh /tmp/infernosim-redis-01
```

Use a new output directory. The script creates an authenticated, disposable
Redis 7.4 container on a dynamically assigned loopback port. It changes the
memory limit and disconnects a test client. Run the shell wrapper only.
The Python driver is private to this fixture.

For each case, two Redis clients follow a controlled ordering. Both the safe
worker and the deliberately unsafe worker run with and without the fault.
A fresh read-only connection checks the SQLite refund history after each run.
Each baseline and safe run must leave one refund. Each unsafe fault run must
leave two. The script fails on setup errors, missed faults, unexpected writes
or a missing counterexample. Only the completed matrix produces `redis.json`.
It contains 16 observations and paths to the individual SQLite files.

| Case | Fault and recovery |
| --- | --- |
| `lease-expiry` | A paused worker's lease expires. The new holder writes first. The safe destination rejects the old holder's lower fencing token. |
| `stale-cache` | A delayed cache fill overwrites a committed marker with pending state. The safe destination deduplicates by business ID. |
| `eviction` | Memory pressure evicts the only volatile marker. The run checks the actual eviction counter and key absence. The safe destination deduplicates the retry. |
| `connection-loss` | Redis suppresses the reply to a marker write. A peer verifies the marker and disconnects the writer. The safe worker reconnects and reads the marker before deciding whether to retry. |

These tests exercise a single Redis instance and a synthetic refund contract.
They do not cover cluster failover, durable counters across Redis restarts,
combined faults, arbitrary application code or all concurrent schedules.
