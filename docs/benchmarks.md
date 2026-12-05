# Performance Benchmarks

agent-orca ships a reproducible performance, contention, and security-hardening
benchmark suite in [`hack/bench`](../hack/bench/main.go). This page covers the
latest homelab results comparing the `v0.19.0` release against the PostgreSQL-backed
execution architecture, followed by complete documentation for running and extending
the suite.

## Executive Summary

| Benchmark Area | `v0.19.0` Baseline | `5877ed2b` (25 PG conns) | `6bcbf8cf-45conn` (45 PG conns + 1-CTE) | Net Gain (`6bcbf8cf-45conn` vs `v0.19.0` / `5877ed2b`) |
| :--- | :--- | :--- | :--- | :--- |
| **S1 Control-plane `AgentRun` CRDs created** | 200 → 2,000 per step (hit 2,000 cap) | **0** (PostgreSQL `runs`) | **0** (PostgreSQL `runs`) | Eliminates `etcd` write amplification |
| **S1 Peak SLA-compliant throughput** (`p99 <= 2,000 ms`) | 227.72 rps @ `c=20` (tripped @ `c=200`, 132.04 rps, p99 3,652.09 ms) | 298.29 rps @ `c=50`; 288.70 rps @ `c=200` (p99 1,876.50 ms) | **518.41 rps @ `c=200`** (**p99 999.21 ms**); **528.31 rps** @ `c=400` (p99 2,038.88 ms) | **2.28×** peak SLA-compliant throughput vs `v0.19.0` (**1.80×** @ `c=200` vs `5877ed2b`) |
| **S3a 2 MB checkpoint write bandwidth** | 31.15 MB/s, p99 2,102.25 ms, 334.98 MB Redis RAM (volatile) | 42.30 MB/s, p99 1,523.71 ms (durable PG) | **83.78 MB/s**, **p99 876.87 ms** (durable PG + TTL) | **2.69×** bandwidth & **2.40×** lower p99 vs `v0.19.0` Redis |
| **S3b `RecordSpend` (`distinct_runs`)** | N/A (in-memory/Redis; no SQL ledger) | Peak 279.50 rps @ 25w; 276.44 rps @ 100w | **Peak 795.93 rps @ 50w**; **693.11 rps @ 100w** (0 errors, 0 deadlocks) | **2.85×** peak ops/s vs `5877ed2b` |
| **S3b `RecordSpend` (`same_run` hot lock)** | N/A | 31.76 rps @ 100w (p99 10,512.39 ms) | **88.10 rps @ 100w** (**p99 2,783.12 ms**, 0 deadlocks) | **2.77×** ops/s & **3.78×** lower p99 vs `5877ed2b` |

## Latest Results vs. `v0.19.0`

### Test Environment & Builds Compared

All ramp measurements ran against a 4-node Kubernetes homelab cluster running
CloudNativePG (`postgres-1`, `max_connections = 100`, TLS disabled inside cluster
network, ~201.9 MB `etcd` DB baseline with ~15.2–15.4 ms `etcd` WAL fsync p99)
and Redis (`agent-orca-redis-master-0`), captured into immutable snapshots under
[`hack/bench/results/`](../hack/bench/results/):

1. **`v0.19.0`** ([`ramp-v0190.json`](../hack/bench/results/ramp-v0190.json)) —
   Baseline release architecture where interactive chat creates one `AgentRun` CRD
   in `etcd` per turn and stores checkpoints transiently in Redis.
2. **`5877ed2b`** ([`ramp-5877ed2b.json`](../hack/bench/results/ramp-5877ed2b.json)) —
   Scale-hardening Phases 1–4 (`ExecutionStore` on PostgreSQL with `FORCE` RLS,
   zero `AgentRun` CRDs on chat turns, durable zstd checkpoints, atomic idempotent
   spend ledger, hardcoded 25-connection pool, multi-statement SQL transactions).
3. **`6bcbf8cf-45conn`** ([`ramp-6bcbf8cf-45conn.json`](../hack/bench/results/ramp-6bcbf8cf-45conn.json)) —
   Latest tuned build deployed to homelab as `feat-6bcbf8cf` and exercised with
   `POSTGRES_MAX_OPEN_CONNS=45`, adding:
   - Configurable PG pool sizing (`POSTGRES_MAX_OPEN_CONNS` / `database.maxOpenConns`) in [`internal/postgresql/store.go`](../internal/postgresql/store.go)
   - Single-CTE SQL round trips for `CreateRun`, `SaveCheckpoint` (without echoing `messages_zstd` back over the wire), and `RecordSpend` in [`internal/postgresql/execution_store.go`](../internal/postgresql/execution_store.go)
   - `GetSessionSpend` (`GET /agentrun/{namespace}/{name}/spend?sessionId=...`) session roll-up so parallel child runs avoid serializing on one parent `run_spend` row
   - Bounded `run_checkpoints` TTL pruning (`CHECKPOINTS_RETENTION_DAYS`, default `7`) in [`internal/postgresql/checkpoints_retention.go`](../internal/postgresql/checkpoints_retention.go)

> **Suite S1 fixture note:** Off-cluster S1 runs against a `bench-chat`
> `AgentDeployment` configured with `warmPoolSize: 0` so in-process `UIServer`
> isolates the run-creation control-plane/PostgreSQL path without waiting on
> `warmClaimTimeout` (`15s`) against cluster-internal pod IPs.

### Suite S1: Concurrency Ramp & `etcd` Offload

![Suite S1 Concurrency Ramp Throughput and p99 Latency](./benchmarks/s1-concurrency-ramp.svg)

![Suite S1 etcd AgentRun CRDs vs PostgreSQL Runs](./benchmarks/s1-etcd-crds.svg)

| Concurrency (Turns) | `v0.19.0` (`etcd` CRDs) | `5877ed2b` (25 PG conns) | `6bcbf8cf-45conn` (45 PG conns + 1-CTE) |
| ---: | :--- | :--- | :--- |
| **20** (200) | 227.72 rps · p50 61.25 · p95 160.81 · p99 196.91 ms · **200 CRDs** | 202.09 rps · p50 82.98 · p95 231.08 · p99 233.15 ms · 0 CRDs / 200 PG | **210.74 rps** · p50 76.94 · p95 223.88 · p99 238.05 ms · 0 CRDs / 200 PG |
| **50** (500) | 221.43 rps · p50 172.43 · p95 419.73 · p99 517.12 ms · **500 CRDs** | 298.29 rps · p50 141.14 · p95 249.79 · p99 328.70 ms · 0 CRDs / 500 PG | **456.24 rps** · **p50 97.58** · **p95 178.26** · **p99 196.04 ms** · 0 CRDs / 500 PG |
| **100** (1,000) | 171.52 rps · p50 517.66 · p95 1,156.81 · p99 1,401.61 ms · **1,000 CRDs** | 281.96 rps · p50 268.22 · p95 658.76 · p99 934.87 ms · 0 CRDs / 1,000 PG | **425.90 rps** · **p50 192.52** · **p95 366.52** · **p99 466.98 ms** · 0 CRDs / 1,000 PG |
| **200** (2,000) | 132.04 rps · p50 1,194.97 · p95 2,768.12 · p99 3,652.09 ms · **TRIPPED** (`p99 > 2,000ms`; **2,000 CRDs**) | 288.70 rps · p50 512.74 · p95 1,379.80 · p99 1,876.50 ms · 0 CRDs / 2,000 PG | **518.41 rps** · **p50 287.86** · **p95 740.01** · **p99 999.21 ms** · 0 CRDs / 2,000 PG |
| **400** (4,000) | *Not reached* | 289.06 rps · p50 1,024.72 · p95 2,857.21 · p99 4,117.55 ms · **TRIPPED** (`p99 > 2,000ms`) | **528.31 rps** · **p50 553.62** · **p95 1,476.68** · **p99 2,038.88 ms** · **TRIPPED** (`p99 > 2,000ms`, 0% err) |

Key takeaways:
- **`etcd` bottleneck removed:** `v0.19.0` creates 1 `AgentRun` CRD per turn,
  degrading throughput from 227.72 rps (`c=20`) down to 132.04 rps (`c=200`) and
  tripping both the `2,000 ms` p99 SLA (`3,652.09 ms`) and `2,000`-CRD safety cap.
  Both hardened builds create **0 CRDs in `etcd`**.
- **Pool + single-CTE payoff:** Raising `POSTGRES_MAX_OPEN_CONNS` from 25 to 45
  and collapsing `CreateRun` + `sessions` upsert into one CTE pushed sustained
  throughput from a ~289 rps plateau (`5877ed2b`) to **518.41 rps at `c=200`**
  (**999.21 ms p99**) and **528.31 rps at `c=400`** (right on the `2,000 ms` SLA line at `2,038.88 ms`).

### Suite S3a: Checkpoint Payload Ramp (`10 KB -> 2 MB`)

![Suite S3a Checkpoint Payload Bandwidth and p99 Latency](./benchmarks/s3a-checkpoint-payload.svg)

Each step runs 20 concurrent workers × 5 `SaveCheckpoint` calls (`100` saves)
using deterministic incompressible payloads so PostgreSQL TOAST / wire paths are
stressed fairly:

| Payload | `v0.19.0` (Volatile Redis) | `5877ed2b` (PG 25 conns, multi-query) | `6bcbf8cf-45conn` (PG 45 conns, 1-CTE no-echo) |
| ---: | :--- | :--- | :--- |
| **10 KB** | 985.51 rps · 9.62 MB/s · p50 8.28 · p99 68.08 ms · 36.81 MB RAM | 246.27 rps · 2.40 MB/s · p50 56.53 · p99 199.37 ms · 1.52 MB rel | **330.95 rps** · 3.23 MB/s · p50 47.60 · p99 108.48 ms · 9.01 MB rel |
| **100 KB** | 689.63 rps · 67.35 MB/s · p50 22.70 · p99 53.01 ms · 48.11 MB RAM | 239.21 rps · 23.36 MB/s · p50 82.42 · p99 96.60 ms · 11.82 MB rel | **263.17 rps** · 25.70 MB/s · p50 69.50 · p99 89.72 ms · 19.12 MB rel |
| **500 KB** | 154.15 rps · 75.27 MB/s · p50 116.50 · p99 195.93 ms · 94.98 MB RAM | 66.58 rps · 32.51 MB/s · p50 274.82 · p99 392.71 ms · 62.78 MB rel | **114.03 rps** · **55.68 MB/s** · p50 139.01 · p99 377.97 ms · 69.26 MB rel |
| **2048 KB** | 15.57 rps · 31.15 MB/s · p50 1,031.57 · **p99 2,102.25 ms** · 334.98 MB RAM | 21.15 rps · 42.30 MB/s · p50 770.56 · p99 1,523.71 ms · 270.81 MB rel | **41.89 rps** · **83.78 MB/s** · **p50 418.87** · **p99 876.87 ms** · 274.66 MB rel |

Key takeaways:
- Redis (`v0.19.0`) is fastest for small ephemeral KV writes (`10–100 KB`), but
  consumes **334.98 MB RAM** on a single 384 MiB Redis pod at `2 MB` while
  single-threaded serialization stalls to **15.57 rps (31.15 MB/s, p99 2,102.25 ms)** —
  without disk durability or tenant RLS.
- Omitting `messages_zstd` from the `INSERT ... RETURNING` wire echo and folding
  version computation + `sessions.latest_checkpoint_id` update into one CTE
  boosted **2 MB** PostgreSQL checkpoint writes to **83.78 MB/s (p99 876.87 ms)**,
  **2.69× faster bandwidth** and **2.40× lower p99** than Redis at `2 MB`, with
  bounded disk retention via `CHECKPOINTS_RETENTION_DAYS` (default `7` days).

### Suite S3b: PostgreSQL `RecordSpend` Contention

![Suite S3b RecordSpend Lock Contention](./benchmarks/s3b-spend-contention.svg)

`v0.19.0` had no PostgreSQL spend ledger (in-memory/volatile Redis counters).
Suite S3b stresses PostgreSQL row locking in [`RecordSpend`](../internal/postgresql/execution_store.go#L602-L694)
with `1 -> 100` concurrent writers (5 updates/writer, idempotent keys, `$1,000` cap)
comparing independent runs (`distinct_runs`) vs. all writers contending on a
single `run_id` (`same_run`):

| Mode | Writers (Ops) | `5877ed2b` (25 PG conns, 5 queries/op) | `6bcbf8cf-45conn` (45 PG conns, 1-CTE) | Speedup |
| :--- | ---: | :--- | :--- | :--- |
| **`same_run`** | 1 (5) | 13.48 rps · p50 64.99 · p99 119.53 ms · 0 deadlocks | **25.08 rps** · p50 34.52 · p99 67.67 ms · 0 deadlocks | **1.86× rps** |
| **`same_run`** | 10 (50) | 25.82 rps · p50 346.86 · p99 598.59 ms · 0 deadlocks | **81.30 rps** · p50 88.97 · p99 415.75 ms · 0 deadlocks | **3.15× rps** |
| **`same_run`** | 25 (125) | 28.40 rps · p50 776.81 · p99 1,357.34 ms · 0 deadlocks | **85.28 rps** · p50 154.86 · p99 997.30 ms · 0 deadlocks | **3.00× rps** |
| **`same_run`** | 50 (250) | 31.25 rps · p50 1,108.07 · p99 4,281.95 ms · 0 deadlocks | **83.50 rps** · p50 257.47 · p99 2,104.58 ms · 0 deadlocks | **2.67× rps** |
| **`same_run`** | 100 (500) | 31.76 rps · p50 1,812.63 · p99 10,512.39 ms · 0 deadlocks | **88.10 rps** · **p50 773.27** · **p99 2,783.12 ms** · 0 deadlocks | **2.77× rps** (3.78× lower p99) |
| **`distinct_runs`** | 1 (5) | 15.40 rps · p50 62.97 · p99 69.16 ms · 0 deadlocks | **34.92 rps** · p50 27.65 · p99 30.57 ms · 0 deadlocks | **2.27× rps** |
| **`distinct_runs`** | 10 (50) | 125.86 rps · p50 76.61 · p99 88.66 ms · 0 deadlocks | **172.13 rps** · p50 52.13 · p99 108.59 ms · 0 deadlocks | **1.37× rps** |
| **`distinct_runs`** | 25 (125) | 279.50 rps · p50 87.33 · p99 102.38 ms · 0 deadlocks | **644.33 rps** · p50 38.88 · **p99 45.05 ms** · 0 deadlocks | **2.31× rps** |
| **`distinct_runs`** | 50 (250) | 256.00 rps · p50 158.38 · p99 458.88 ms · 0 deadlocks | **795.93 rps** · p50 44.10 · **p99 107.22 ms** · 0 deadlocks | **3.11× rps** (4.28× lower p99) |
| **`distinct_runs`** | 100 (500) | 276.44 rps · p50 195.16 · p99 1,123.17 ms · 0 deadlocks | **693.11 rps** · p50 101.91 · **p99 368.19 ms** · 0 deadlocks | **2.51× rps** (3.05× lower p99) |

Collapsing `RecordSpend` from 5 separate round trips (`SELECT` idempotency -> `INSERT DO NOTHING` -> `SELECT FOR UPDATE` -> `INSERT` event -> `UPDATE` -> `UPDATE runs`) into one atomic CTE slashed row lock hold time nearly 3× on hot rows (`same_run`), while child-run isolation + `GetSessionSpend` (`?sessionId=...`) unlocks **644–841 rps** with zero deadlocks.

### Extended Breaking-Point Suites (S4, S5, S6 — Phase 5 Wiring)

Captured on homelab (`phase5-stress`, [`stress-phase5.json`](../hack/bench/results/stress-phase5.json), plus regression ramp [`ramp-phase5.json`](../hack/bench/results/ramp-phase5.json) confirming `541.25 rps` @ `c=200` / `840.65 rps` `RecordSpend` with zero regressions):

#### Suite S4: mTLS `/v1/bind` & `IdleReclaimer` Churn

![Suite S4 mTLS Bind and IdleReclaimer Churn](./benchmarks/s4-mtls-bind.svg)

| Mode | Concurrency | Throughput (binds/s) | p50 (ms) | p99 (ms) | Error % | Pods Reclaimed | Status |
| :--- | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| `mtls_pooled` | 10 | 12,586.53 | 0.15 | 3.26 | 0.00% | 50 / 50 | PASS |
| `mtls_pooled` | 50 | 30,672.18 | 0.48 | 5.72 | 0.00% | 250 / 250 | PASS |
| `mtls_pooled` | 100 | **123,437.74** | **0.73** | **0.96** | **0.00%** | 500 / 500 | PASS |
| `mtls_pooled` | 250 | 28,151.21 | 4.63 | 27.27 | 16.40% | 1,045 | **TRIPPED** (single-pod listen backlog) |
| `mtls_cold_handshake` | 100 | **16,369.36** | **4.38** | **12.15** | **0.00%** | 500 / 500 | PASS |
| `mtls_cold_handshake` | 250 | 15,389.48 | 7.44 | 43.77 | 24.96% | 938 | **TRIPPED** (single-pod TLS accept queue) |

- **Takeaway:** Even full TLS 1.3 mutual-auth handshakes sustain **16,369 binds/sec** at `c=100` (`p99 12.15 ms`, `0%` errors) against a single sidecar `:9444` listener before OS listen-backlog saturation at `c=250`. Because each warm pod has its own IP/listener in cluster deployments, mTLS `/v1/bind` is not a cluster bottleneck.

#### Suite S5: High-Fanout Live SSE Streaming (`GET .../stream`)

![Suite S5 High-Fanout Live SSE Streaming](./benchmarks/s5-sse-fanout.svg)

| Simultaneous Streams | Completion Throughput (streams/s) | TTFT p99 (ms) | Completion p99 (ms) | Error % | Redis Used Memory | Status |
| ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| **25** | 54.65 | 93.25 | 222.00 | 0.00% | 35.6 MB | PASS |
| **100** | **156.76** | **222.54** | **309.27** | **0.00%** | 40.4 MB | PASS |
| **250** | 51.17 | 2,776.82 | 4,237.26 | 0.00% | 39.2 MB | PASS (pool queueing knee) |
| **500** | 96.56 | 1,058.63 | 3,815.03 | **0.00%** | **40.8 MB** | PASS |

- **Takeaway:** Zero dropped streams (`0.00%` error rate) and flat Redis memory (`35.6 → 40.8 MB`) all the way to **500 simultaneous live SSE streams**. Latency shows a clear knee between `c=100` (`309 ms` p99) and `c=250` (`4,237 ms` p99) where `go-redis` blocking `XREAD` connections and 2s PG safety-net `GetRun` polls begin queueing on the single-replica connection pools — confirming that scaling past ~200 concurrent streams per operator replica benefits from horizontal operator replicas + CNPG PgBouncer.

#### Suite S6: Chaos Recovery Under Load (Redis Eviction + Pod Reclamation)

- Seeded **50** active sessions with 32 KB PostgreSQL checkpoints, `$0.05` atomic spend each (`$2.50` total), Redis ephemeral cache entries, and tracked `IdleReclaimer` allocations.
- Simultaneously purged all **50** `bench-chaos` Redis keys and triggered `IdleReclaimer.ReapOnce` (**50 / 50** pods reclaimed).
- **Result:** **50 / 50 (100%)** checkpoints recovered intact from PostgreSQL, **`$2.50 / $2.50` (0.00% drift)** exact session spend preserved, **`255.91 ms` p99 recovery latency**.

### Functional & Admission Verification (Suites B1, B2, B4)

Earlier baseline A/B validation (`v0.19.0` vs. hardened builds on homelab) also verified:
- **Suite B1 (20×10 = 200 turns):** Hardened PostgreSQL path created **0** `AgentRun` CRDs (vs. **200** in `v0.19.0`) and supported real token streaming on `GET /api/deployments/{ns}/{deploy}/stream` (`streamSupported: true` vs. `false` placeholder stub on `v0.19.0`), with `200/200` successful turns (`0` errors; post-optimization `feat-hardened-opt` measured `176.35 turns/s`, `p99 258.41 ms`).
- **Suite B2 (`:8082` Internal API `/checkpoint` & `/spend`):** Against the hardened operator (`feat-89314e00`, `60` checkpoint ops / `50` spend ops), measured `Checkpoint Save` `p50 22.69 / p99 30.25 ms`, `Checkpoint Load` `p50 17.30 / p99 36.89 ms`, `RecordSpend` `p50 21.76 / p99 31.87 ms`, and verified `HTTP 402 Payment Required` enforcement on budget breach (`maxBudgetUSD = 1.0`). (`v0.19.0` pods lacked `:8082` `/checkpoint` & `/spend`, storing transient state only in Redis.)
- **Suite B4 (`kubectl apply --dry-run=server`, 20 `Agent` resources):** Admission latency measured `p50 103.71 / p95 125.08 ms` on `v0.19.0` and `p50 94.17 / p95 116.62 ms` on `feat-89314e00` (`p50 102.06 / p95 110.44 ms` on `feat-hardened-opt`), with security admission controls enforced (`requireSandboxRejected: true`, `autoMountServiceAccountTokenFalse: true`).

---

## Benchmark Suite Reference (`hack/bench`)

### Source Files

| File | Purpose |
| :--- | :--- |
| [`hack/bench/main.go`](../hack/bench/main.go) | CLI entrypoint, `run` & `compare` modes (`B1`, `B2`, `B4`), Prometheus Golden Signals scraper, stats calculator |
| [`hack/bench/direct_b1.go`](../hack/bench/direct_b1.go) | In-process `UIServer` B1 harness exercising live kube-apiserver (`-direct-pg=false`) or PostgreSQL (`-direct-pg=true`) |
| [`hack/bench/ramp.go`](../hack/bench/ramp.go) | Breaking-point `ramp` & `compare-ramp` modes (`S1`, `S3a`, `S3b`) with automatic safety circuit breakers |
| [`hack/bench/gen_charts.py`](../hack/bench/gen_charts.py) | Stdlib-only Python generator producing the SVG charts under `docs/benchmarks/` |
| [`hack/bench/RAMP_REPORT.md`](../hack/bench/RAMP_REPORT.md) | Latest auto-generated Markdown report from `-mode compare-ramp` |
| [`hack/bench/results/`](../hack/bench/results/) | Archived raw JSON snapshots (`ramp-v0190.json`, `ramp-5877ed2b.json`, `ramp-6bcbf8cf-45conn.json`) |

### Modes and Suites

- **`-mode run` / `-mode compare`:**
  - **Suite B1 (`runSuiteB1` / `runDirectSuiteB1`):** Drives concurrent chat sessions (`POST /api/deployments/{ns}/{deploy}/execute`), counts `AgentRun` CRDs created in `etcd` vs. rows created in PostgreSQL `runs`, and probes `GET /api/deployments/{ns}/{deploy}/stream` to confirm live SSE vs. placeholder stubs.
  - **Suite B2 (`runSuiteB2`):** Exercises operator Internal API `:8082` (`POST /agentrun/{ns}/{run}/checkpoint`, `GET .../checkpoint`, `POST .../spend`), confirms `HTTP 402` budget rejection, and optionally validates checkpoint survival across Redis loss.
  - **Suite B4 (`runSuiteB4`):** Runs `20` `kubectl apply --dry-run=server` admissions of `Agent` resources to measure webhook admission p50/p95/p99 latency.
  - **Cluster Golden Signals (`queryPromSnapshot`):** Queries Prometheus before and after steps for `etcd_mvcc_db_total_size_in_bytes`, `etcd_disk_wal_fsync_duration_seconds_bucket` (2m p99 ms), `etcd_server_leader_changes_seen_total` (5m), `apiserver_request_total` (write & `tokenreviews` QPS), and `redis_memory_used_bytes`.
- **`-mode ramp` / `-mode compare-ramp`:**
  - **Suite S1 (`runRampS1`):** Steps concurrency (`-ramp-steps`, default `20,50,100,200,400`) × `-ramp-turns` (`10`), cleaning up created CRDs after each step, and halts automatically when any safety circuit breaker trips:
    - Error rate > `5.0%` (`rampMaxErrorRatePct`)
    - Execute p99 latency > `2,000 ms` (`rampMaxP99Ms`)
    - `etcd` WAL fsync p99 > `50 ms` (`rampMaxEtcdFsyncP99Ms`, checked both pre-step and post-step)
    - `etcd` leader changes > `0`
    - `AgentRun` CRDs created >= `2,000` (`rampMaxCRDCap`)
  - **Suite S3a (`runRampS3Payloads`):** Benchmarks 20 workers × 5 writes at `10 KB`, `100 KB`, `500 KB`, and `2048 KB` deterministic incompressible byte payloads against PostgreSQL `SaveCheckpoint` (`-direct-pg=true`) or Redis (`-direct-pg=false` with `-redis-url`, subject to a `250 MiB` Redis safety ceiling; writes & cleans `bench-ramp:*` keys without flushing Redis).
  - **Suite S3b (`runRampS3Contention`):** Runs `1, 10, 25, 50, 100` concurrent goroutines × 5 updates calling `RecordSpend` in both `same_run` (hot row lock) and `distinct_runs` modes, recording errors and PostgreSQL deadlocks and cleaning up `ramp-spend-%` rows afterwards.

### CLI Flags and Environment Variables

| Flag / Env | Default | Description |
| :--- | :--- | :--- |
| `-mode` | `run` | `run` \| `compare` \| `ramp` \| `compare-ramp` |
| `-label` | `hardened` | Label written into result JSON and chart/table headings |
| `-direct-b1` | `false` | Run B1 via in-process `UIServer` against live cluster/PG (`-mode run`) |
| `-direct-pg` | `true` | `true` enables PostgreSQL `ExecutionStore`; `false` exercises `v0.19.0` `etcd` CRD + Redis path |
| `-pg-dsn` | `""` | PostgreSQL DSN (e.g. `postgresql://agentorca:***@127.0.0.1:15432/agentorca?sslmode=disable`) |
| `-redis-url` | `""` | Redis URL for S3a Redis baseline when `-direct-pg=false` |
| `-prom-url` | `http://127.0.0.1:19090` | Prometheus endpoint for cluster golden signals |
| `-ui-url`, `-ui-token` | `http://127.0.0.1:18083` | External UI API endpoint & bearer token (for HTTP B1 runs) |
| `-internal-url`, `-router-token` | `http://127.0.0.1:18082` | Operator Internal API `:8082` URL & projected SA token (for B2 runs) |
| `-namespace`, `-deployment` | `agent-orca-system`, `bench-chat` | Target Kubernetes namespace & `AgentDeployment` fixture |
| `-concurrency`, `-turns`, `-cp-ops` | `20`, `10`, `60` | B1 concurrency/turns and B2 checkpoint op count |
| `-flush-redis` | `false` | Issues `FLUSHDB` during B2 (**isolated staging only — never run against shared Redis**) |
| `-ramp-steps`, `-ramp-turns` | `20,50,100,200,400`, `10` | Concurrency sequence and turns per session for S1 |
| `-tenant-id` | `tnt_01a20bf1-...` | Tenant UUID passed through RLS scope during S3a/S3b |
| `-baseline`, `-candidate`, `-out` | `""`, `""`, `bench-result.json` | Input JSONs for `compare` / `compare-ramp` and output file path |
| `POSTGRES_MAX_OPEN_CONNS` | `25` | Connection pool size used by `postgresql.NewStore` (clamped at `500`) |

### How to Run the Ramp Suite Safely

#### 1. Build and prepare the non-destructive fixture

Setting `warmPoolSize: 0` avoids off-cluster dial timeouts when running
in-process `UIServer` from a workstation:

```bash
go build -o /tmp/orca-bench ./hack/bench

kubectl apply -f - <<'EOF'
apiVersion: agentorca.agentorca.io/v1alpha1
kind: Agent
metadata:
  name: bench-noop
  namespace: agent-orca-system
spec:
  modelSelectorRef: openrouter
  runtime:
    framework: openai-compatible
    inputMode: http
    ociRef: ghcr.io/heddles/agent-orca/openai-reference:latest
---
apiVersion: agentorca.agentorca.io/v1alpha1
kind: AgentDeployment
metadata:
  name: bench-chat
  namespace: agent-orca-system
spec:
  agentRef: bench-noop
  inputSource:
    type: chat
  replicas: 0
  warmPoolSize: 0
EOF
```

#### 2. Check PostgreSQL connection headroom and port-forward services

Always keep `POSTGRES_MAX_OPEN_CONNS` plus active cluster replicas comfortably
below `max_connections`:

```bash
kubectl -n agent-orca-system exec postgres-1 -- \
  psql -U postgres -d agentorca -c "SHOW max_connections; SELECT count(*) FROM pg_stat_activity;"

kubectl -n agent-orca-system port-forward svc/postgres-rw 15432:5432 &
kubectl -n monitoring port-forward svc/kps-kube-prometheus-stack-prometheus 19090:9090 &
# Optional, only if running v0.19.0 S3a Redis baseline:
kubectl -n agent-orca-system port-forward svc/agent-orca-redis-master 16379:6379 &
```

#### 3. Run baseline & candidate ramps and regenerate report + charts

```bash
PG_PW=$(kubectl -n agent-orca-system get secret postgres-app -o jsonpath='{.data.password}' | base64 -d)

# Tuned PostgreSQL candidate (example: 45 open conns)
POSTGRES_MAX_OPEN_CONNS=45 /tmp/orca-bench \
  -mode ramp \
  -label 6bcbf8cf-45conn \
  -direct-pg=true \
  -pg-dsn "postgresql://agentorca:${PG_PW}@127.0.0.1:15432/agentorca?sslmode=disable" \
  -prom-url http://127.0.0.1:19090 \
  -namespace agent-orca-system \
  -deployment bench-chat \
  -ramp-steps 20,50,100,200,400 \
  -ramp-turns 10 \
  -out /tmp/ramp-tuned.json

# Regenerate Markdown report and SVGs
/tmp/orca-bench -mode compare-ramp \
  -baseline hack/bench/results/ramp-v0190.json \
  -candidate /tmp/ramp-tuned.json \
  -out hack/bench/RAMP_REPORT.md

python3 hack/bench/gen_charts.py \
  --v0190 hack/bench/results/ramp-v0190.json \
  --hardened hack/bench/results/ramp-5877ed2b.json \
  --tuned /tmp/ramp-tuned.json
```

#### 4. Clean up cluster resources

```bash
kubectl -n agent-orca-system delete agentdeployment bench-chat --ignore-not-found
kubectl -n agent-orca-system delete agent bench-noop --ignore-not-found
kubectl -n agent-orca-system delete agentrun -l agentorca.io/deployment=bench-chat --ignore-not-found
kubectl -n agent-orca-system exec postgres-1 -- psql -U postgres -d agentorca -c \
  "DELETE FROM runs WHERE deployment_name='bench-chat';
   DELETE FROM sessions WHERE deployment_name='bench-chat';
   DELETE FROM run_checkpoints WHERE run_id LIKE 'ramp-%';
   DELETE FROM run_spend WHERE run_id LIKE 'ramp-%';
   DELETE FROM run_spend_events WHERE run_id LIKE 'ramp-%';"
```

See also [Architecture](architecture.md), [Observability](observability.md), and
[Redis](redis.md).
