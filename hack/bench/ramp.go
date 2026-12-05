/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/apiserver"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/state"
)

const (
	rampMaxErrorRatePct   = 5.0
	rampMaxP99Ms          = 2000.0
	rampMaxEtcdFsyncP99Ms = 50.0
	rampMaxCRDCap         = 2000
	rampMaxRedisBytes     = 250 * 1024 * 1024 // 250 MiB ceiling (< 384 MiB maxmemory)
)

type RampStepResult struct {
	Concurrency     int          `json:"concurrency"`
	TurnsPerSession int          `json:"turnsPerSession"`
	TotalOps        int          `json:"totalOps"`
	Stats           LatencyStats `json:"stats"`
	ErrorRatePct    float64      `json:"errorRatePct"`
	CRDsCreated     int          `json:"crdsCreated"`
	PGRunsCreated   int          `json:"pgRunsCreated"`
	PromBefore      PromSnapshot `json:"promBefore"`
	PromAfter       PromSnapshot `json:"promAfter"`
	Tripped         bool         `json:"tripped"`
	TripReason      string       `json:"tripReason,omitempty"`
}

type S3PayloadStep struct {
	PayloadKB         int          `json:"payloadKB"`
	Backend           string       `json:"backend"`
	Concurrency       int          `json:"concurrency"`
	OpsPerWorker      int          `json:"opsPerWorker"`
	Stats             LatencyStats `json:"stats"`
	ThroughputMBs     float64      `json:"throughputMBs"`
	StorageBytesAfter int64        `json:"storageBytesAfter"`
	Tripped           bool         `json:"tripped"`
	TripReason        string       `json:"tripReason,omitempty"`
}

type S3ContentionStep struct {
	Writers      int          `json:"writers"`
	Mode         string       `json:"mode"` // "same_run" or "distinct_runs"
	OpsPerWorker int          `json:"opsPerWorker"`
	Stats        LatencyStats `json:"stats"`
	Deadlocks    int          `json:"deadlocks"`
}

type RampReport struct {
	Label        string             `json:"label"`
	Timestamp    time.Time          `json:"timestamp"`
	S1Steps      []RampStepResult   `json:"s1Steps"`
	S1BreakPoint string             `json:"s1BreakPoint"`
	S3Payloads   []S3PayloadStep    `json:"s3Payloads"`
	S3Contention []S3ContentionStep `json:"s3Contention"`
}

// cachedDeploymentClient mirrors controller-runtime's informer cache for
// AgentDeployment Get reads while forwarding AgentRun writes directly to kube-apiserver.
type cachedDeploymentClient struct {
	client.Client
	mu    sync.RWMutex
	cache map[client.ObjectKey]*agentorcav1alpha1.AgentDeployment
}

func newCachedDeploymentClient(c client.Client) *cachedDeploymentClient {
	return &cachedDeploymentClient{
		Client: c,
		cache:  make(map[client.ObjectKey]*agentorcav1alpha1.AgentDeployment),
	}
}

func (c *cachedDeploymentClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if dep, ok := obj.(*agentorcav1alpha1.AgentDeployment); ok {
		c.mu.RLock()
		hit, exists := c.cache[key]
		c.mu.RUnlock()
		if exists {
			*dep = *hit.DeepCopy()
			return nil
		}
		if err := c.Client.Get(ctx, key, dep, opts...); err != nil {
			return err
		}
		c.mu.Lock()
		c.cache[key] = dep.DeepCopy()
		c.mu.Unlock()
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func runAllRamp(label, promURL, ns, deploy, pgDSN, redisURL, tenantID, stepsCSV string, turnsPerSession int, usePG bool) RampReport {
	hc := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        128,
			MaxIdleConnsPerHost: 128,
		},
	}

	steps := parseRampSteps(stepsCSV)
	fmt.Printf("=== [%s] Suite S1: Concurrency Ramp (steps=%v, turns=%d) ===\n", label, steps, turnsPerSession)
	s1Steps, s1Break := runRampS1(hc, promURL, ns, deploy, pgDSN, usePG, steps, turnsPerSession)

	fmt.Printf("=== [%s] Suite S3a: Checkpoint Payload Size Ramp (10KB -> 2MB) ===\n", label)
	s3Payloads := runRampS3Payloads(hc, promURL, pgDSN, redisURL, tenantID, ns, usePG)

	var s3Contention []S3ContentionStep
	if usePG && pgDSN != "" {
		fmt.Printf("=== [%s] Suite S3b: RecordSpend Lock Contention Ramp ===\n", label)
		s3Contention = runRampS3Contention(pgDSN, tenantID)
	}

	return RampReport{
		Label:        label,
		Timestamp:    time.Now().UTC(),
		S1Steps:      s1Steps,
		S1BreakPoint: s1Break,
		S3Payloads:   s3Payloads,
		S3Contention: s3Contention,
	}
}

func parseRampSteps(csv string) []int {
	var out []int
	for _, part := range strings.Split(csv, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.Atoi(part); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []int{20, 50, 100, 200, 400}
	}
	return out
}

func runRampS1(hc *http.Client, promURL, ns, deploy, pgDSN string, usePG bool, steps []int, turns int) ([]RampStepResult, string) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		fatalf("loading kubeconfig: %v", err)
	}
	restCfg.QPS = -1
	rawClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		fatalf("creating k8s client: %v", err)
	}
	crdClient := newCachedDeploymentClient(rawClient)

	var pgStore *postgresql.Store
	if usePG && pgDSN != "" {
		pgStore, err = postgresql.NewStore(pgDSN)
		if err != nil {
			fatalf("connecting to postgres: %v", err)
		}
		defer func() { _ = pgStore.Close() }()
	}

	ui := apiserver.NewUIServer(nil, crdClient, false, nil, false, nil, pgStore, nil)
	handler := ui.Handler()

	// Silence noisy per-request INFO audit logs during high-concurrency ramps.
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))
	defer slog.SetDefault(prevLogger)

	// Clean any stray CRDs before starting.
	cleanupDeploymentCRDs(rawClient, ns, deploy)

	var results []RampStepResult
	breakPoint := "none (all steps passed within safety thresholds)"

	for _, conc := range steps {
		promBefore := queryPromSnapshot(hc, promURL)
		if promBefore.EtcdFsyncP99Ms > rampMaxEtcdFsyncP99Ms {
			reason := fmt.Sprintf("pre-step etcd WAL fsync p99 %.2fms > %.0fms", promBefore.EtcdFsyncP99Ms, rampMaxEtcdFsyncP99Ms)
			results = append(results, RampStepResult{
				Concurrency:     conc,
				TurnsPerSession: turns,
				PromBefore:      promBefore,
				PromAfter:       promBefore,
				Tripped:         true,
				TripReason:      reason,
			})
			breakPoint = fmt.Sprintf("c=%d (%s)", conc, reason)
			break
		}

		crdsBefore := countCRDsViaClient(rawClient, ns, deploy)
		pgRunsBefore := countPGRuns(deploy)

		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			latencies []float64
			errs      int64
		)

		start := time.Now()
		for s := 0; s < conc; s++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sessionID := fmt.Sprintf("ramp-%d-%d-%d", conc, start.UnixNano(), idx)
				path := fmt.Sprintf("/api/deployments/%s/%s/execute", ns, deploy)
				for t := 0; t < turns; t++ {
					payload := fmt.Sprintf(`{"input":"ramp turn %d","sessionId":%q}`, t, sessionID)
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					t0 := time.Now()
					handler.ServeHTTP(rec, req)
					dt := float64(time.Since(t0).Microseconds()) / 1000.0
					if rec.Code != http.StatusOK {
						atomic.AddInt64(&errs, 1)
						continue
					}
					mu.Lock()
					latencies = append(latencies, dt)
					mu.Unlock()
				}
			}(s)
		}
		wg.Wait()
		wall := time.Since(start).Seconds()

		crdsAfter := countCRDsViaClient(rawClient, ns, deploy)
		pgRunsAfter := countPGRuns(deploy)
		promAfter := queryPromSnapshot(hc, promURL)

		totalOps := conc * turns
		stats := computeStats(latencies, int(errs), wall)
		errRate := 0.0
		if totalOps > 0 {
			errRate = round2(float64(errs) * 100.0 / float64(totalOps))
		}
		crdsCreated := crdsAfter - crdsBefore
		pgCreated := pgRunsAfter - pgRunsBefore

		// Clean up CRDs created by this step immediately before evaluating next step.
		if crdsAfter > 0 {
			cleanupDeploymentCRDs(rawClient, ns, deploy)
		}

		var reasons []string
		if errRate > rampMaxErrorRatePct {
			reasons = append(reasons, fmt.Sprintf("error rate %.2f%% > %.1f%%", errRate, rampMaxErrorRatePct))
		}
		if stats.P99Ms > rampMaxP99Ms {
			reasons = append(reasons, fmt.Sprintf("p99 %.2fms > %.0fms", stats.P99Ms, rampMaxP99Ms))
		}
		if promAfter.EtcdFsyncP99Ms > rampMaxEtcdFsyncP99Ms {
			reasons = append(reasons, fmt.Sprintf("etcd fsync p99 %.2fms > %.0fms", promAfter.EtcdFsyncP99Ms, rampMaxEtcdFsyncP99Ms))
		}
		if promAfter.EtcdLeaderChanges > 0 {
			reasons = append(reasons, fmt.Sprintf("etcd leader changes %.0f > 0", promAfter.EtcdLeaderChanges))
		}
		if crdsCreated >= rampMaxCRDCap {
			reasons = append(reasons, fmt.Sprintf("CRD safety cap reached (%d >= %d)", crdsCreated, rampMaxCRDCap))
		}

		tripped := len(reasons) > 0
		tripReason := strings.Join(reasons, "; ")

		stepRes := RampStepResult{
			Concurrency:     conc,
			TurnsPerSession: turns,
			TotalOps:        totalOps,
			Stats:           stats,
			ErrorRatePct:    errRate,
			CRDsCreated:     crdsCreated,
			PGRunsCreated:   pgCreated,
			PromBefore:      promBefore,
			PromAfter:       promAfter,
			Tripped:         tripped,
			TripReason:      tripReason,
		}
		results = append(results, stepRes)
		fmt.Printf("  [S1 c=%d] rps=%.2f p50=%.2fms p95=%.2fms p99=%.2fms err=%.2f%% crds=%d pg=%d tripped=%v (%s)\n",
			conc, stats.RPS, stats.P50Ms, stats.P95Ms, stats.P99Ms, errRate, crdsCreated, pgCreated, tripped, tripReason)

		if tripped {
			breakPoint = fmt.Sprintf("c=%d (%s)", conc, tripReason)
			break
		}
	}

	return results, breakPoint
}

func countCRDsViaClient(c client.Client, ns, deploy string) int {
	var runs agentorcav1alpha1.AgentRunList
	if err := c.List(context.Background(), &runs,
		client.InNamespace(ns),
		client.MatchingLabels{"agentorca.io/deployment": deploy},
	); err != nil {
		return 0
	}
	return len(runs.Items)
}

func cleanupDeploymentCRDs(c client.Client, ns, deploy string) {
	var runs agentorcav1alpha1.AgentRunList
	if err := c.List(context.Background(), &runs,
		client.InNamespace(ns),
		client.MatchingLabels{"agentorca.io/deployment": deploy},
	); err != nil || len(runs.Items) == 0 {
		return
	}

	ch := make(chan *agentorcav1alpha1.AgentRun, len(runs.Items))
	for i := range runs.Items {
		ch <- &runs.Items[i]
	}
	close(ch)

	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range ch {
				_ = c.Delete(context.Background(), r)
			}
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if countCRDsViaClient(c, ns, deploy) == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func runRampS3Payloads(hc *http.Client, promURL, pgDSN, redisURL, tenantID, ns string, usePG bool) []S3PayloadStep {
	sizesKB := []int{10, 100, 500, 2048}
	const workers = 20
	const opsPerWorker = 5

	if usePG {
		if pgDSN == "" {
			return nil
		}
		pgStore, err := postgresql.NewStore(pgDSN)
		if err != nil {
			fatalf("S3a postgres connect: %v", err)
		}
		defer func() { _ = pgStore.Close() }()

		sqlDB, err := sql.Open("pgx", pgDSN)
		if err != nil {
			fatalf("S3a sql open: %v", err)
		}
		defer func() { _ = sqlDB.Close() }()

		execStore := pgStore.ExecutionStore()
		ctx := postgresql.WithTenant(context.Background(), tenantID)

		var out []S3PayloadStep
		for _, kb := range sizesKB {
			payload := makeDeterministicBytes(kb * 1024)
			var (
				wg   sync.WaitGroup
				mu   sync.Mutex
				lats []float64
				errs int64
			)
			start := time.Now()
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(wIdx int) {
					defer wg.Done()
					runID := fmt.Sprintf("ramp-s3-%dkb-w%d-%d", kb, wIdx, start.UnixNano())
					sessID := fmt.Sprintf("ramp-s3-sess-%dkb-w%d", kb, wIdx)
					for op := 0; op < opsPerWorker; op++ {
						t0 := time.Now()
						_, err := execStore.SaveCheckpoint(ctx, execution.Checkpoint{
							RunID:         runID,
							SessionID:     sessID,
							MessagesZstd:  payload,
							ContextTokens: int64(kb * 256),
						})
						dt := float64(time.Since(t0).Microseconds()) / 1000.0
						if err != nil {
							atomic.AddInt64(&errs, 1)
							continue
						}
						mu.Lock()
						lats = append(lats, dt)
						mu.Unlock()
					}
				}(w)
			}
			wg.Wait()
			wall := time.Since(start).Seconds()

			var relBytes int64
			_ = sqlDB.QueryRow(`SELECT pg_total_relation_size('run_checkpoints')`).Scan(&relBytes)

			cleanupPGRampData("DELETE FROM run_checkpoints WHERE run_id LIKE 'ramp-s3-%';")

			stats := computeStats(lats, int(errs), wall)
			mbps := 0.0
			if wall > 0 {
				mbps = round2((float64(len(lats)*kb) / 1024.0) / wall)
			}
			step := S3PayloadStep{
				PayloadKB:         kb,
				Backend:           "postgres",
				Concurrency:       workers,
				OpsPerWorker:      opsPerWorker,
				Stats:             stats,
				ThroughputMBs:     mbps,
				StorageBytesAfter: relBytes,
			}
			out = append(out, step)
			fmt.Printf("  [S3a PG %dKB] rps=%.2f p50=%.2fms p95=%.2fms p99=%.2fms bw=%.2fMB/s rel=%dMB err=%d\n",
				kb, stats.RPS, stats.P50Ms, stats.P95Ms, stats.P99Ms, mbps, relBytes/(1024*1024), errs)
		}
		return out
	}

	// Redis baseline for v0.19.0
	if redisURL == "" {
		return nil
	}
	store, err := state.NewStoreFromConfig(state.Config{Backend: "redis", RedisURL: redisURL})
	if err != nil {
		fatalf("S3a redis connect: %v", err)
	}
	defer func() { _ = store.Close() }()

	opts, err := state.ParseRedisURL(redisURL)
	if err != nil {
		fatalf("S3a parse redis url: %v", err)
	}
	rClient := redis.NewClient(opts)
	defer func() { _ = rClient.Close() }()

	var out []S3PayloadStep
	for _, kb := range sizesKB {
		memUsed := currentRedisUsedBytes(rClient, hc, promURL)
		if memUsed > rampMaxRedisBytes {
			reason := fmt.Sprintf("redis used_memory %.1fMB > 250MB safety ceiling", float64(memUsed)/(1024*1024))
			out = append(out, S3PayloadStep{
				PayloadKB:         kb,
				Backend:           "redis",
				Concurrency:       workers,
				OpsPerWorker:      opsPerWorker,
				StorageBytesAfter: memUsed,
				Tripped:           true,
				TripReason:        reason,
			})
			break
		}

		payload := makeDeterministicBytes(kb * 1024)
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			lats []float64
			errs int64
		)
		start := time.Now()
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(wIdx int) {
				defer wg.Done()
				for op := 0; op < opsPerWorker; op++ {
					key := fmt.Sprintf("s3-%dkb-w%d-op%d", kb, wIdx, op)
					t0 := time.Now()
					err := store.SaveKV(context.Background(), "bench-ramp", key, payload, 5*time.Minute)
					dt := float64(time.Since(t0).Microseconds()) / 1000.0
					if err != nil {
						atomic.AddInt64(&errs, 1)
						continue
					}
					mu.Lock()
					lats = append(lats, dt)
					mu.Unlock()
				}
			}(w)
		}
		wg.Wait()
		wall := time.Since(start).Seconds()
		memAfter := currentRedisUsedBytes(rClient, hc, promURL)

		// Delete all bench-ramp:* keys immediately after measurement.
		if keys, err := store.ListKV(context.Background(), "bench-ramp"); err == nil {
			for _, k := range keys {
				_ = store.DeleteKV(context.Background(), "bench-ramp", k)
			}
		}

		stats := computeStats(lats, int(errs), wall)
		mbps := 0.0
		if wall > 0 {
			mbps = round2((float64(len(lats)*kb) / 1024.0) / wall)
		}
		step := S3PayloadStep{
			PayloadKB:         kb,
			Backend:           "redis",
			Concurrency:       workers,
			OpsPerWorker:      opsPerWorker,
			Stats:             stats,
			ThroughputMBs:     mbps,
			StorageBytesAfter: memAfter,
		}
		out = append(out, step)
		fmt.Printf("  [S3a Redis %dKB] rps=%.2f p50=%.2fms p95=%.2fms p99=%.2fms bw=%.2fMB/s mem=%.2fMB err=%d\n",
			kb, stats.RPS, stats.P50Ms, stats.P95Ms, stats.P99Ms, mbps, float64(memAfter)/(1024*1024), errs)
	}
	return out
}

func runRampS3Contention(pgDSN, tenantID string) []S3ContentionStep {
	pgStore, err := postgresql.NewStore(pgDSN)
	if err != nil {
		fatalf("S3b postgres connect: %v", err)
	}
	defer func() { _ = pgStore.Close() }()

	execStore := pgStore.ExecutionStore()
	ctx := postgresql.WithTenant(context.Background(), tenantID)

	writerSteps := []int{1, 10, 25, 50, 100}
	const opsPerWriter = 5
	var out []S3ContentionStep

	for _, mode := range []string{"same_run", "distinct_runs"} {
		for _, writers := range writerSteps {
			var (
				wg        sync.WaitGroup
				mu        sync.Mutex
				lats      []float64
				errs      int64
				deadlocks int64
			)
			batchID := time.Now().UnixNano()
			start := time.Now()
			for w := 0; w < writers; w++ {
				wg.Add(1)
				go func(wIdx int) {
					defer wg.Done()
					runID := fmt.Sprintf("ramp-spend-hot-%d-%d", writers, batchID)
					if mode == "distinct_runs" {
						runID = fmt.Sprintf("ramp-spend-w%d-%d-%d", wIdx, writers, batchID)
					}
					for op := 0; op < opsPerWriter; op++ {
						t0 := time.Now()
						_, err := execStore.RecordSpend(ctx, execution.SpendDelta{
							RunID:            runID,
							SessionID:        "ramp-spend-sess",
							CostUSD:          0.001,
							PromptTokens:     50,
							CompletionTokens: 25,
							Provider:         "bench",
							Model:            "fake",
							IdempotencyKey:   fmt.Sprintf("%s:w%d:op%d:%d", mode, wIdx, op, batchID),
						}, 1000.0)
						dt := float64(time.Since(t0).Microseconds()) / 1000.0
						if err != nil {
							atomic.AddInt64(&errs, 1)
							if strings.Contains(strings.ToLower(err.Error()), "deadlock") {
								atomic.AddInt64(&deadlocks, 1)
							}
							continue
						}
						mu.Lock()
						lats = append(lats, dt)
						mu.Unlock()
					}
				}(w)
			}
			wg.Wait()
			wall := time.Since(start).Seconds()
			stats := computeStats(lats, int(errs), wall)

			out = append(out, S3ContentionStep{
				Writers:      writers,
				Mode:         mode,
				OpsPerWorker: opsPerWriter,
				Stats:        stats,
				Deadlocks:    int(deadlocks),
			})
			fmt.Printf("  [S3b %s w=%d] rps=%.2f p50=%.2fms p95=%.2fms p99=%.2fms err=%d deadlocks=%d\n",
				mode, writers, stats.RPS, stats.P50Ms, stats.P95Ms, stats.P99Ms, errs, deadlocks)
		}
	}

	cleanupPGRampData("DELETE FROM run_spend WHERE run_id LIKE 'ramp-spend-%'; DELETE FROM run_spend_events WHERE run_id LIKE 'ramp-spend-%';")
	return out
}

func makeDeterministicBytes(n int) []byte {
	rng := rand.New(rand.NewPCG(42, 99))
	buf := make([]byte, n)
	for i := 0; i < n; i += 8 {
		v := rng.Uint64()
		for j := 0; j < 8 && i+j < n; j++ {
			buf[i+j] = byte(v >> (8 * j))
		}
	}
	return buf
}

func currentRedisUsedBytes(rClient *redis.Client, hc *http.Client, promURL string) int64 {
	if rClient != nil {
		if info, err := rClient.Info(context.Background(), "memory").Result(); err == nil {
			for _, line := range strings.Split(info, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "used_memory:") {
					val := strings.TrimPrefix(line, "used_memory:")
					if n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
						return n
					}
				}
			}
		}
	}
	snap := queryPromSnapshot(hc, promURL)
	return int64(snap.RedisMemBytes)
}

func cleanupPGRampData(sqlStmt string) {
	_ = exec.Command("kubectl", "exec", "-n", "agent-orca-system", "postgres-1", "--",
		"psql", "-U", "postgres", "-d", "agentorca", "-c", sqlStmt).Run()
}

func renderRampComparison(basePath, candPath string) string {
	var base, cand RampReport
	readJSON(basePath, &base)
	readJSON(candPath, &cand)

	var b strings.Builder
	fmt.Fprintf(&b, "# agent-orca Breaking-Point A/B Ramp Report (Suites S1 & S3)\n\n")
	fmt.Fprintf(&b, "- **Baseline (`v0.19.0`):** `%s` (%s)\n", base.Label, base.Timestamp.Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Candidate (`5877ed2b`):** `%s` (%s)\n\n", cand.Label, cand.Timestamp.Format(time.RFC3339))

	fmt.Fprintf(&b, "## Breaking-Point Summary\n\n")
	fmt.Fprintf(&b, "- **%s S1 Break Point:** `%s`\n", base.Label, base.S1BreakPoint)
	fmt.Fprintf(&b, "- **%s S1 Break Point:** `%s`\n\n", cand.Label, cand.S1BreakPoint)

	fmt.Fprintf(&b, "## Suite S1: Step-Load Concurrency Ramp (`20 -> 50 -> 100 -> 200 -> 400`)\n\n")
	fmt.Fprintf(&b, "### %s (`etcd` CRD path)\n\n", base.Label)
	fmt.Fprintf(&b, "| Concurrency | Turns | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Err %% | CRDs Created | `etcd` fsync p99 (ms) | Tripped |\n")
	fmt.Fprintf(&b, "| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |\n")
	for _, s := range base.S1Steps {
		fmt.Fprintf(&b, "| %d | %d | %.2f | %.2f | %.2f | %.2f | %.2f%% | %d | %.2f | %v %s |\n",
			s.Concurrency, s.TotalOps, s.Stats.RPS, s.Stats.P50Ms, s.Stats.P95Ms, s.Stats.P99Ms,
			s.ErrorRatePct, s.CRDsCreated, s.PromAfter.EtcdFsyncP99Ms, s.Tripped, s.TripReason)
	}

	fmt.Fprintf(&b, "\n### %s (PostgreSQL `ExecutionStore`)\n\n", cand.Label)
	fmt.Fprintf(&b, "| Concurrency | Turns | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Err %% | CRDs Created | PG Runs | `etcd` fsync p99 (ms) | Tripped |\n")
	fmt.Fprintf(&b, "| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |\n")
	for _, s := range cand.S1Steps {
		fmt.Fprintf(&b, "| %d | %d | %.2f | %.2f | %.2f | %.2f | %.2f%% | %d | %d | %.2f | %v %s |\n",
			s.Concurrency, s.TotalOps, s.Stats.RPS, s.Stats.P50Ms, s.Stats.P95Ms, s.Stats.P99Ms,
			s.ErrorRatePct, s.CRDsCreated, s.PGRunsCreated, s.PromAfter.EtcdFsyncP99Ms, s.Tripped, s.TripReason)
	}

	fmt.Fprintf(&b, "\n## Suite S3a: Checkpoint Payload Ramp (`10 KB -> 2 MB`, 20 workers × 5 saves)\n\n")
	fmt.Fprintf(&b, "| Payload | Backend | Ops | Throughput (rps) | Bandwidth (MB/s) | p50 (ms) | p95 (ms) | p99 (ms) | Footprint (MB) | Tripped |\n")
	fmt.Fprintf(&b, "| ---: | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |\n")
	for _, s := range base.S3Payloads {
		fmt.Fprintf(&b, "| %d KB | %s (%s) | %d | %.2f | %.2f | %.2f | %.2f | %.2f | %.2f | %v %s |\n",
			s.PayloadKB, s.Backend, base.Label, s.Stats.Count, s.Stats.RPS, s.ThroughputMBs,
			s.Stats.P50Ms, s.Stats.P95Ms, s.Stats.P99Ms, float64(s.StorageBytesAfter)/(1024*1024), s.Tripped, s.TripReason)
	}
	for _, s := range cand.S3Payloads {
		fmt.Fprintf(&b, "| %d KB | %s (%s) | %d | %.2f | %.2f | %.2f | %.2f | %.2f | %.2f | %v %s |\n",
			s.PayloadKB, s.Backend, cand.Label, s.Stats.Count, s.Stats.RPS, s.ThroughputMBs,
			s.Stats.P50Ms, s.Stats.P95Ms, s.Stats.P99Ms, float64(s.StorageBytesAfter)/(1024*1024), s.Tripped, s.TripReason)
	}

	if len(cand.S3Contention) > 0 {
		fmt.Fprintf(&b, "\n## Suite S3b: PostgreSQL `RecordSpend` Lock Contention (`same_run` vs. `distinct_runs`)\n\n")
		fmt.Fprintf(&b, "| Mode | Writers | Ops | Throughput (rps) | p50 (ms) | p95 (ms) | p99 (ms) | Errors | Deadlocks |\n")
		fmt.Fprintf(&b, "| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
		for _, s := range cand.S3Contention {
			fmt.Fprintf(&b, "| %s | %d | %d | %.2f | %.2f | %.2f | %.2f | %d | %d |\n",
				s.Mode, s.Writers, s.Stats.Count, s.Stats.RPS, s.Stats.P50Ms, s.Stats.P95Ms, s.Stats.P99Ms, s.Stats.Errors, s.Deadlocks)
		}
	}

	return b.String()
}
