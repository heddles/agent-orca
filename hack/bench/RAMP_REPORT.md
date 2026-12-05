# agent-orca Breaking-Point A/B Ramp Report (Suites S1 & S3)

- **Baseline (`v0.19.0`):** `v0.19.0` (2026-12-05T03:06:30Z)
- **Candidate:** `6bcbf8cf-45conn` (2026-12-05T03:51:16Z)

## Breaking-Point Summary

- **v0.19.0 S1 Break Point:** `c=200 (p99 3652.09ms > 2000ms; CRD safety cap reached (2000 >= 2000))`
- **6bcbf8cf-45conn S1 Break Point:** `c=400 (p99 2038.88ms > 2000ms)`

## Suite S1: Step-Load Concurrency Ramp (`20 -> 50 -> 100 -> 200 -> 400`)

### v0.19.0 (`etcd` CRD path)

| Concurrency | Turns | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Err % | CRDs Created | `etcd` fsync p99 (ms) | Tripped |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| 20 | 200 | 227.72 | 61.25 | 160.81 | 196.91 | 0.00% | 200 | 15.32 | false  |
| 50 | 500 | 221.43 | 172.43 | 419.73 | 517.12 | 0.00% | 500 | 15.32 | false  |
| 100 | 1000 | 171.52 | 517.66 | 1156.81 | 1401.61 | 0.00% | 1000 | 15.32 | false  |
| 200 | 2000 | 132.04 | 1194.97 | 2768.12 | 3652.09 | 0.00% | 2000 | 14.92 | true p99 3652.09ms > 2000ms; CRD safety cap reached (2000 >= 2000) |

### 6bcbf8cf-45conn (PostgreSQL `ExecutionStore`)

| Concurrency | Turns | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Err % | CRDs Created | PG Runs | `etcd` fsync p99 (ms) | Tripped |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| 20 | 200 | 210.74 | 76.94 | 223.88 | 238.05 | 0.00% | 0 | 200 | 15.22 | false  |
| 50 | 500 | 456.24 | 97.58 | 178.26 | 196.04 | 0.00% | 0 | 500 | 15.22 | false  |
| 100 | 1000 | 425.90 | 192.52 | 366.52 | 466.98 | 0.00% | 0 | 1000 | 15.27 | false  |
| 200 | 2000 | 518.41 | 287.86 | 740.01 | 999.21 | 0.00% | 0 | 2000 | 15.28 | false  |
| 400 | 4000 | 528.31 | 553.62 | 1476.68 | 2038.88 | 0.00% | 0 | 4000 | 15.31 | true p99 2038.88ms > 2000ms |

## Suite S3a: Checkpoint Payload Ramp (`10 KB -> 2 MB`, 20 workers × 5 saves)

| Payload | Backend | Ops | Throughput (rps) | Bandwidth (MB/s) | p50 (ms) | p95 (ms) | p99 (ms) | Footprint (MB) | Tripped |
| ---: | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| 10 KB | redis (v0.19.0) | 100 | 985.51 | 9.62 | 8.28 | 68.01 | 68.08 | 36.81 | false  |
| 100 KB | redis (v0.19.0) | 100 | 689.63 | 67.35 | 22.70 | 52.78 | 53.01 | 48.11 | false  |
| 500 KB | redis (v0.19.0) | 100 | 154.15 | 75.27 | 116.50 | 160.40 | 195.93 | 94.98 | false  |
| 2048 KB | redis (v0.19.0) | 100 | 15.57 | 31.15 | 1031.57 | 2089.90 | 2102.25 | 334.98 | false  |
| 10 KB | postgres (6bcbf8cf-45conn) | 100 | 330.95 | 3.23 | 47.60 | 108.21 | 108.48 | 9.01 | false  |
| 100 KB | postgres (6bcbf8cf-45conn) | 100 | 263.17 | 25.70 | 69.50 | 87.11 | 89.72 | 19.12 | false  |
| 500 KB | postgres (6bcbf8cf-45conn) | 100 | 114.03 | 55.68 | 139.01 | 335.97 | 377.97 | 69.26 | false  |
| 2048 KB | postgres (6bcbf8cf-45conn) | 100 | 41.89 | 83.78 | 418.87 | 853.57 | 876.87 | 274.66 | false  |

## Suite S3b: PostgreSQL `RecordSpend` Lock Contention (`same_run` vs. `distinct_runs`)

| Mode | Writers | Ops | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Errors | Deadlocks |
| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| same_run | 1 | 5 | 25.08 | 34.52 | 67.67 | 67.67 | 0 | 0 |
| same_run | 10 | 50 | 81.30 | 88.97 | 206.38 | 415.75 | 0 | 0 |
| same_run | 25 | 125 | 85.28 | 154.86 | 709.09 | 997.30 | 0 | 0 |
| same_run | 50 | 250 | 83.50 | 257.47 | 1447.76 | 2104.58 | 0 | 0 |
| same_run | 100 | 500 | 88.10 | 773.27 | 2185.89 | 2783.12 | 0 | 0 |
| distinct_runs | 1 | 5 | 34.92 | 27.65 | 30.57 | 30.57 | 0 | 0 |
| distinct_runs | 10 | 50 | 172.13 | 52.13 | 105.92 | 108.59 | 0 | 0 |
| distinct_runs | 25 | 125 | 644.33 | 38.88 | 44.06 | 45.05 | 0 | 0 |
| distinct_runs | 50 | 250 | 795.93 | 44.10 | 79.52 | 107.22 | 0 | 0 |
| distinct_runs | 100 | 500 | 693.11 | 101.91 | 246.69 | 368.19 | 0 | 0 |
