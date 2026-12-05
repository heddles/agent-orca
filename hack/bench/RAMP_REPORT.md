# agent-orca Breaking-Point A/B Ramp Report (Suites S1 & S3)

- **Baseline (`v0.19.0`):** `v0.19.0` (2026-12-05T03:06:30Z)
- **Candidate (`5877ed2b`):** `5877ed2b` (2026-12-05T03:04:51Z)

## Breaking-Point Summary

- **v0.19.0 S1 Break Point:** `c=200 (p99 3652.09ms > 2000ms; CRD safety cap reached (2000 >= 2000))`
- **5877ed2b S1 Break Point:** `c=400 (p99 4117.55ms > 2000ms)`

## Suite S1: Step-Load Concurrency Ramp (`20 -> 50 -> 100 -> 200 -> 400`)

### v0.19.0 (`etcd` CRD path)

| Concurrency | Turns | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Err % | CRDs Created | `etcd` fsync p99 (ms) | Tripped |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| 20 | 200 | 227.72 | 61.25 | 160.81 | 196.91 | 0.00% | 200 | 15.32 | false  |
| 50 | 500 | 221.43 | 172.43 | 419.73 | 517.12 | 0.00% | 500 | 15.32 | false  |
| 100 | 1000 | 171.52 | 517.66 | 1156.81 | 1401.61 | 0.00% | 1000 | 15.32 | false  |
| 200 | 2000 | 132.04 | 1194.97 | 2768.12 | 3652.09 | 0.00% | 2000 | 14.92 | true p99 3652.09ms > 2000ms; CRD safety cap reached (2000 >= 2000) |

### 5877ed2b (PostgreSQL `ExecutionStore`)

| Concurrency | Turns | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Err % | CRDs Created | PG Runs | `etcd` fsync p99 (ms) | Tripped |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| 20 | 200 | 202.09 | 82.98 | 231.08 | 233.15 | 0.00% | 0 | 200 | 15.39 | false  |
| 50 | 500 | 298.29 | 141.14 | 249.79 | 328.70 | 0.00% | 0 | 500 | 15.39 | false  |
| 100 | 1000 | 281.96 | 268.22 | 658.76 | 934.87 | 0.00% | 0 | 1000 | 15.31 | false  |
| 200 | 2000 | 288.70 | 512.74 | 1379.80 | 1876.50 | 0.00% | 0 | 2000 | 15.35 | false  |
| 400 | 4000 | 289.06 | 1024.72 | 2857.21 | 4117.55 | 0.00% | 0 | 4000 | 15.33 | true p99 4117.55ms > 2000ms |

## Suite S3a: Checkpoint Payload Ramp (`10 KB -> 2 MB`, 20 workers × 5 saves)

| Payload | Backend | Ops | Throughput (rps) | Bandwidth (MB/s) | p50 (ms) | p95 (ms) | p99 (ms) | Footprint (MB) | Tripped |
| ---: | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| 10 KB | redis (v0.19.0) | 100 | 985.51 | 9.62 | 8.28 | 68.01 | 68.08 | 36.81 | false  |
| 100 KB | redis (v0.19.0) | 100 | 689.63 | 67.35 | 22.70 | 52.78 | 53.01 | 48.11 | false  |
| 500 KB | redis (v0.19.0) | 100 | 154.15 | 75.27 | 116.50 | 160.40 | 195.93 | 94.98 | false  |
| 2048 KB | redis (v0.19.0) | 100 | 15.57 | 31.15 | 1031.57 | 2089.90 | 2102.25 | 334.98 | false  |
| 10 KB | postgres (5877ed2b) | 100 | 246.27 | 2.40 | 56.53 | 195.05 | 199.37 | 1.52 | false  |
| 100 KB | postgres (5877ed2b) | 100 | 239.21 | 23.36 | 82.42 | 92.06 | 96.60 | 11.82 | false  |
| 500 KB | postgres (5877ed2b) | 100 | 66.58 | 32.51 | 274.82 | 387.59 | 392.71 | 62.78 | false  |
| 2048 KB | postgres (5877ed2b) | 100 | 21.15 | 42.30 | 770.56 | 1355.02 | 1523.71 | 270.81 | false  |

## Suite S3b: PostgreSQL `RecordSpend` Lock Contention (`same_run` vs. `distinct_runs`)

| Mode | Writers | Ops | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Errors | Deadlocks |
| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| same_run | 1 | 5 | 13.48 | 64.99 | 119.53 | 119.53 | 0 | 0 |
| same_run | 10 | 50 | 25.82 | 346.86 | 543.44 | 598.59 | 0 | 0 |
| same_run | 25 | 125 | 28.40 | 776.81 | 1299.98 | 1357.34 | 0 | 0 |
| same_run | 50 | 250 | 31.25 | 1108.07 | 2881.63 | 4281.95 | 0 | 0 |
| same_run | 100 | 500 | 31.76 | 1812.63 | 6672.73 | 10512.39 | 0 | 0 |
| distinct_runs | 1 | 5 | 15.40 | 62.97 | 69.16 | 69.16 | 0 | 0 |
| distinct_runs | 10 | 50 | 125.86 | 76.61 | 87.68 | 88.66 | 0 | 0 |
| distinct_runs | 25 | 125 | 279.50 | 87.33 | 102.28 | 102.38 | 0 | 0 |
| distinct_runs | 50 | 250 | 256.00 | 158.38 | 310.01 | 458.88 | 0 | 0 |
| distinct_runs | 100 | 500 | 276.44 | 195.16 | 718.11 | 1123.17 | 0 | 0 |
