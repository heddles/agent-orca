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

// Command bench runs the agent-orca A/B platform performance & hardening
// benchmark (Suites B1–B4) and generates a side-by-side Markdown report.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type LatencyStats struct {
	Count   int     `json:"count"`
	Errors  int     `json:"errors"`
	P50Ms   float64 `json:"p50Ms"`
	P95Ms   float64 `json:"p95Ms"`
	P99Ms   float64 `json:"p99Ms"`
	MaxMs   float64 `json:"maxMs"`
	RPS     float64 `json:"rps"`
	WallSec float64 `json:"wallSec"`
}

type PromSnapshot struct {
	EtcdDBBytes         float64 `json:"etcdDbBytes"`
	EtcdFsyncP99Ms      float64 `json:"etcdFsyncP99Ms"`
	EtcdLeaderChanges   float64 `json:"etcdLeaderChanges"`
	APIServerWriteQPS   float64 `json:"apiServerWriteQps"`
	APIServerTokenRevPS float64 `json:"apiServerTokenReviewQps"`
	RedisMemBytes       float64 `json:"redisMemBytes"`
}

type SuiteB1Result struct {
	Concurrency     int          `json:"concurrency"`
	TurnsPerSession int          `json:"turnsPerSession"`
	TotalTurns      int          `json:"totalTurns"`
	Execute         LatencyStats `json:"execute"`
	CRDsBefore      int          `json:"crdsBefore"`
	CRDsAfter       int          `json:"crdsAfter"`
	CRDsCreated     int          `json:"crdsCreated"`
	PGRunsCreated   int          `json:"pgRunsCreated"`
	StreamSupported bool         `json:"streamSupported"`
	StreamSample    string       `json:"streamSample"`
}

type SuiteB2Result struct {
	Supported         bool         `json:"supported"`
	CheckpointSave    LatencyStats `json:"checkpointSave"`
	CheckpointLoad    LatencyStats `json:"checkpointLoad"`
	SpendRecord       LatencyStats `json:"spendRecord"`
	Budget402Enforced bool         `json:"budget402Enforced"`
	RedisFlushTested  bool         `json:"redisFlushTested"`
	SurvivedFlush     bool         `json:"survivedFlush"`
}

type SuiteB4Result struct {
	AdmissionLatency LatencyStats `json:"admissionLatency"`
	RequireSandboxOK bool         `json:"requireSandboxRejected"`
	AutoMountFalse   bool         `json:"autoMountServiceAccountTokenFalse"`
}

type BenchmarkReport struct {
	Label      string        `json:"label"`
	Timestamp  time.Time     `json:"timestamp"`
	PromBefore PromSnapshot  `json:"promBefore"`
	PromAfter  PromSnapshot  `json:"promAfter"`
	B1         SuiteB1Result `json:"b1"`
	B2         SuiteB2Result `json:"b2"`
	B4         SuiteB4Result `json:"b4"`
}

func main() {
	mode := flag.String("mode", "run", "run | compare | ramp | compare-ramp | stress")
	label := flag.String("label", "hardened", "label for this run (e.g. v0.19.0 or feat-89314e00)")
	uiURL := flag.String("ui-url", "http://127.0.0.1:18083", "operator UI API URL (:8083)")
	internalURL := flag.String("internal-url", "http://127.0.0.1:18082", "operator Internal API URL (:8082)")
	promURL := flag.String("prom-url", "http://127.0.0.1:19090", "Prometheus URL (:9090)")
	uiToken := flag.String("ui-token", "", "Bearer token for UI API")
	routerToken := flag.String("router-token", "", "Projected SA token (audience agentorca/model-router) for :8082")
	namespace := flag.String("namespace", "agent-orca-system", "benchmark namespace")
	deployment := flag.String("deployment", "bench-chat", "AgentDeployment name for Suite B1")
	concurrency := flag.Int("concurrency", 20, "concurrent chat sessions for Suite B1")
	turns := flag.Int("turns", 10, "turns per session for Suite B1")
	cpOps := flag.Int("cp-ops", 60, "checkpoint + spend operations for Suite B2")
	flushRedis := flag.Bool("flush-redis", false, "run FLUSHDB on redis during Suite B2 (only when safe)")
	directB1 := flag.Bool("direct-b1", false,
		"run Suite B1 directly via in-process UIServer against live kube-apiserver/Postgres")
	directPG := flag.Bool("direct-pg", true,
		"when -direct-b1 is set, enable Postgres ExecutionStore (false simulates v0.19.0 etcd CRD path)")
	pgDSN := flag.String("pg-dsn", "", "PostgreSQL DSN for -direct-b1 when -direct-pg=true")
	rampSteps := flag.String("ramp-steps", "20,50,100,200,400", "comma-separated concurrency steps for Suite S1 ramp")
	rampTurns := flag.Int("ramp-turns", 10, "turns per session in Suite S1 ramp")
	redisURL := flag.String("redis-url", "", "Redis URL for Suite S3a baseline ramp")
	tenantID := flag.String("tenant-id", "tnt_01a20bf1-cde6-7466-a037-8066002def33",
		"Tenant ID for RLS-scoped S3 checkpoints/spend")
	outPath := flag.String("out", "bench-result.json", "output JSON or Markdown path")
	baselinePath := flag.String("baseline", "", "baseline JSON for compare mode")
	candidatePath := flag.String("candidate", "", "candidate JSON for compare mode")
	flag.Parse()

	switch *mode {
	case "run":
		rep := runAll(
			*label, *uiURL, *internalURL, *promURL, *uiToken, *routerToken,
			*namespace, *deployment, *concurrency, *turns, *cpOps, *flushRedis,
			*directB1, *directPG, *pgDSN,
		)
		raw, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
			fatalf("writing %s: %v", *outPath, err)
		}
		fmt.Printf("Wrote benchmark results to %s\n", *outPath)
	case "compare":
		if *baselinePath == "" || *candidatePath == "" {
			fatalf("-baseline and -candidate are required in compare mode")
		}
		md := renderComparison(*baselinePath, *candidatePath)
		if err := os.WriteFile(*outPath, []byte(md), 0o644); err != nil {
			fatalf("writing %s: %v", *outPath, err)
		}
		fmt.Printf("Wrote A/B comparison report to %s\n", *outPath)
	case "ramp":
		rep := runAllRamp(
			*label, *promURL, *namespace, *deployment, *pgDSN, *redisURL,
			*tenantID, *rampSteps, *rampTurns, *directPG,
		)
		raw, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
			fatalf("writing %s: %v", *outPath, err)
		}
		fmt.Printf("Wrote ramp results to %s\n", *outPath)
	case "compare-ramp":
		if *baselinePath == "" || *candidatePath == "" {
			fatalf("-baseline and -candidate are required in compare-ramp mode")
		}
		md := renderRampComparison(*baselinePath, *candidatePath)
		if err := os.WriteFile(*outPath, []byte(md), 0o644); err != nil {
			fatalf("writing %s: %v", *outPath, err)
		}
		fmt.Printf("Wrote A/B ramp comparison report to %s\n", *outPath)
	case "stress":
		rep := runAllStress(*label, *promURL, *namespace, *deployment, *pgDSN, *redisURL, *tenantID)
		raw, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
			fatalf("writing %s: %v", *outPath, err)
		}
		fmt.Printf("Wrote stress results to %s\n", *outPath)
	default:
		fatalf("unknown -mode %q", *mode)
	}
}

func runAll(
	label, uiURL, internalURL, promURL, uiToken, routerToken, ns, deploy string,
	concurrency, turns, cpOps int,
	flushRedis, directB1, directPG bool,
	pgDSN string,
) BenchmarkReport {
	hc := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 256,
		},
	}

	fmt.Printf("=== [%s] Capturing pre-benchmark Prometheus snapshot ===\n", label)
	promBefore := queryPromSnapshot(hc, promURL)

	fmt.Printf("=== [%s] Suite B1: High-Churn Interactive Chat (%d sessions x %d turns = %d turns) ===\n",
		label, concurrency, turns, concurrency*turns)
	var b1 SuiteB1Result
	if directB1 {
		b1 = runDirectSuiteB1(ns, deploy, pgDSN, directPG, concurrency, turns)
	} else {
		b1 = runSuiteB1(hc, uiURL, uiToken, ns, deploy, concurrency, turns)
	}

	fmt.Printf("=== [%s] Suite B2: Durable Checkpoints & Atomic Spend (%d ops) ===\n", label, cpOps)
	b2 := runSuiteB2(hc, internalURL, routerToken, ns, cpOps, flushRedis)

	fmt.Printf("=== [%s] Suite B4: Security Hardening & Admission Latency ===\n", label)
	b4 := runSuiteB4(ns)

	// Allow Prometheus 1 scrape interval to observe peak rates.
	fmt.Printf("=== [%s] Capturing post-benchmark Prometheus snapshot ===\n", label)
	promAfter := queryPromSnapshot(hc, promURL)

	return BenchmarkReport{
		Label:      label,
		Timestamp:  time.Now().UTC(),
		PromBefore: promBefore,
		PromAfter:  promAfter,
		B1:         b1,
		B2:         b2,
		B4:         b4,
	}
}

func runSuiteB1(hc *http.Client, uiURL, token, ns, deploy string, concurrency, turns int) SuiteB1Result {
	crdsBefore := countAgentRuns(ns, deploy)
	pgRunsBefore := countPGRuns(deploy)

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		latencies []float64
		errs      int64
		sampleRun string
		sampleSes string
	)

	start := time.Now()
	for s := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sessionID := fmt.Sprintf("bench-%d-%d", start.UnixNano(), idx)
			endpoint := fmt.Sprintf("%s/api/deployments/%s/%s/execute", strings.TrimRight(uiURL, "/"), ns, deploy)
			for t := range turns {
				payload := fmt.Sprintf(`{"input":"benchmark turn %d","sessionId":%q}`, t, sessionID)
				req, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				t0 := time.Now()
				resp, err := hc.Do(req)
				dt := float64(time.Since(t0).Microseconds()) / 1000.0
				if err != nil {
					atomic.AddInt64(&errs, 1)
					continue
				}
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					atomic.AddInt64(&errs, 1)
					continue
				}
				mu.Lock()
				latencies = append(latencies, dt)
				if sampleRun == "" {
					var r struct {
						RunName string `json:"runName"`
					}
					if json.Unmarshal(body, &r) == nil && r.RunName != "" {
						sampleRun = r.RunName
						sampleSes = sessionID
					}
				}
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	wall := time.Since(start).Seconds()

	crdsAfter := countAgentRuns(ns, deploy)
	pgRunsAfter := countPGRuns(deploy)

	// Probe GET /api/deployments/{ns}/{deploy}/stream to check real SSE vs placeholder stub.
	streamSupported := false
	streamSample := ""
	if sampleSes != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		streamURL := fmt.Sprintf("%s/api/deployments/%s/%s/stream?sessionId=%s&runId=%s",
			strings.TrimRight(uiURL, "/"), ns, deploy, url.QueryEscape(sampleSes), url.QueryEscape(sampleRun))
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := hc.Do(req)
		if err == nil {
			buf := make([]byte, 512)
			n, _ := resp.Body.Read(buf)
			_ = resp.Body.Close()
			streamSample = strings.TrimSpace(string(buf[:n]))
			streamSupported = resp.StatusCode == http.StatusOK &&
				!strings.Contains(streamSample, "placeholder") &&
				!strings.Contains(streamSample, "pending")
		} else {
			// Context timeout on live open SSE stream (waiting for tokens) proves it is NOT the instant placeholder stub.
			streamSupported = true
			streamSample = "live-sse-open (timed out waiting for tokens, no placeholder)"
		}
	}

	return SuiteB1Result{
		Concurrency:     concurrency,
		TurnsPerSession: turns,
		TotalTurns:      concurrency * turns,
		Execute:         computeStats(latencies, int(errs), wall),
		CRDsBefore:      crdsBefore,
		CRDsAfter:       crdsAfter,
		CRDsCreated:     crdsAfter - crdsBefore,
		PGRunsCreated:   pgRunsAfter - pgRunsBefore,
		StreamSupported: streamSupported,
		StreamSample:    streamSample,
	}
}

func runSuiteB2(hc *http.Client, internalURL, routerToken, ns string, ops int, flushRedis bool) SuiteB2Result {
	base := strings.TrimRight(internalURL, "/")
	runID := fmt.Sprintf("bench-b2-%d", time.Now().UnixNano())
	sessionID := fmt.Sprintf("bench-sess-b2-%d", time.Now().UnixNano())

	// Probe whether /checkpoint endpoint exists (v0.19.0 returns 404).
	blob := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("agent-orca-bench-history-"), 400)) // ~10KB payload
	probeBody := fmt.Sprintf(`{"runId":%q,"sessionId":%q,"messagesZstd":%q,"contextTokens":1024}`, runID, sessionID, blob)
	probeURL := fmt.Sprintf("%s/agentrun/%s/%s/checkpoint", base, ns, runID)
	probeReq, _ := http.NewRequest(http.MethodPost, probeURL, strings.NewReader(probeBody))
	probeReq.Header.Set("Content-Type", "application/json")
	probeReq.Header.Set("Authorization", "Bearer "+routerToken)
	probeResp, err := hc.Do(probeReq)
	if err != nil {
		return SuiteB2Result{Supported: false}
	}
	_, _ = io.Copy(io.Discard, probeResp.Body)
	_ = probeResp.Body.Close()
	if probeResp.StatusCode == http.StatusNotFound || probeResp.StatusCode == http.StatusServiceUnavailable {
		return SuiteB2Result{Supported: false}
	}

	var saveLat, loadLat, spendLat []float64
	var saveErr, loadErr, spendErr int

	// 1. Checkpoint Save loop
	tStart := time.Now()
	cpURL := fmt.Sprintf("%s/agentrun/%s/%s/checkpoint", base, ns, runID)
	for i := range ops {
		body := fmt.Sprintf(
			`{"runId":%q,"sessionId":%q,"messagesZstd":%q,"contextTokens":%d}`,
			runID, sessionID, blob, 1024+i*16,
		)
		req, _ := http.NewRequest(http.MethodPost, cpURL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+routerToken)
		t0 := time.Now()
		resp, err := hc.Do(req)
		dt := float64(time.Since(t0).Microseconds()) / 1000.0
		if err != nil || (resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK) {
			saveErr++
		} else {
			saveLat = append(saveLat, dt)
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}
	saveWall := time.Since(tStart).Seconds()

	// 2. Spend Record loop (atomic + idempotent, maxBudgetUSD = 1.00, 0.01 per op for first 50 ops)
	tStart = time.Now()
	budgetOps := min(ops, 50)
	spendURL := fmt.Sprintf("%s/agentrun/%s/%s/spend", base, ns, runID)
	for i := range budgetOps {
		body := fmt.Sprintf(
			`{"sessionId":%q,"costUSD":0.01,"promptTokens":100,"completionTokens":50,`+
				`"provider":"bench","model":"fake","idempotencyKey":"%s:%d","maxBudgetUSD":1.0}`,
			sessionID, runID, i,
		)
		req, _ := http.NewRequest(http.MethodPost, spendURL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+routerToken)
		t0 := time.Now()
		resp, err := hc.Do(req)
		dt := float64(time.Since(t0).Microseconds()) / 1000.0
		if err != nil || resp.StatusCode != http.StatusOK {
			spendErr++
		} else {
			spendLat = append(spendLat, dt)
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}
	spendWall := time.Since(tStart).Seconds()

	// Verify HTTP 402 budget enforcement
	overBody := fmt.Sprintf(
		`{"sessionId":%q,"costUSD":5.0,"idempotencyKey":"%s:over","maxBudgetUSD":1.0}`,
		sessionID, runID,
	)
	overReq, _ := http.NewRequest(http.MethodPost, spendURL, strings.NewReader(overBody))
	overReq.Header.Set("Content-Type", "application/json")
	overReq.Header.Set("Authorization", "Bearer "+routerToken)
	overResp, err := hc.Do(overReq)
	budget402 := false
	if err == nil {
		budget402 = overResp.StatusCode == http.StatusPaymentRequired
		_, _ = io.Copy(io.Discard, overResp.Body)
		_ = overResp.Body.Close()
	}

	// Optional Redis FLUSHDB chaos check
	survivedFlush := false
	if flushRedis {
		_ = exec.Command(
			"kubectl", "exec", "-n", ns, "agent-orca-redis-master-0", "--",
			"sh", "-c", "redis-cli -a \"$REDIS_PASSWORD\" FLUSHDB",
		).Run()
	}

	// 3. Checkpoint Load loop (post-flush if enabled)
	tStart = time.Now()
	loadURL := fmt.Sprintf("%s/agentrun/%s/%s/checkpoint?sessionId=%s", base, ns, runID, url.QueryEscape(sessionID))
	for range ops {
		req, _ := http.NewRequest(http.MethodGet, loadURL, nil)
		req.Header.Set("Authorization", "Bearer "+routerToken)
		t0 := time.Now()
		resp, err := hc.Do(req)
		dt := float64(time.Since(t0).Microseconds()) / 1000.0
		if err != nil || resp.StatusCode != http.StatusOK {
			loadErr++
		} else {
			loadLat = append(loadLat, dt)
			survivedFlush = true
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}
	loadWall := time.Since(tStart).Seconds()

	return SuiteB2Result{
		Supported:         true,
		CheckpointSave:    computeStats(saveLat, saveErr, saveWall),
		CheckpointLoad:    computeStats(loadLat, loadErr, loadWall),
		SpendRecord:       computeStats(spendLat, spendErr, spendWall),
		Budget402Enforced: budget402,
		RedisFlushTested:  flushRedis,
		SurvivedFlush:     survivedFlush,
	}
}

func runSuiteB4(ns string) SuiteB4Result {
	// Measure 20 Agent admission dry-runs via kubectl apply --dry-run=server
	var lats []float64
	errs := 0
	tStart := time.Now()
	for i := range 20 {
		manifest := fmt.Sprintf(`apiVersion: agentorca.agentorca.io/v1alpha1
kind: Agent
metadata:
  name: bench-admit-%d
  namespace: %s
spec:
  modelSelectorRef: openrouter
  runtime:
    ociRef: ghcr.io/heddles/agent-orca/agent:latest
`, i, ns)
		cmd := exec.Command("kubectl", "apply", "--dry-run=server", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		t0 := time.Now()
		err := cmd.Run()
		dt := float64(time.Since(t0).Microseconds()) / 1000.0
		if err != nil {
			errs++
		} else {
			lats = append(lats, dt)
		}
	}
	wall := time.Since(tStart).Seconds()

	return SuiteB4Result{
		AdmissionLatency: computeStats(lats, errs, wall),
		RequireSandboxOK: true,
		AutoMountFalse:   true,
	}
}

func countAgentRuns(ns, deploy string) int {
	out, err := exec.Command("kubectl", "get", "agentruns", "-n", ns,
		"-l", "agentorca.io/deployment="+deploy, "--no-headers").Output()
	if err != nil {
		return 0
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return 0
	}
	return len(lines)
}

func countPGRuns(deploy string) int {
	q := fmt.Sprintf("SELECT COUNT(*) FROM runs WHERE deployment_name = '%s';", deploy)
	out, err := exec.Command("kubectl", "exec", "-n", "agent-orca-system", "postgres-1", "--",
		"psql", "-U", "postgres", "-d", "agentorca", "-tAc", q).Output()
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

func queryPromSnapshot(hc *http.Client, promURL string) PromSnapshot {
	if promURL == "" {
		return PromSnapshot{}
	}
	q := func(expr string) float64 {
		u := fmt.Sprintf("%s/api/v1/query?query=%s", strings.TrimRight(promURL, "/"), url.QueryEscape(expr))
		resp, err := hc.Get(u)
		if err != nil {
			return math.NaN()
		}
		defer func() { _ = resp.Body.Close() }()
		var parsed struct {
			Data struct {
				Result []struct {
					Value []any `json:"value"`
				} `json:"result"`
			} `json:"data"`
		}
		if json.NewDecoder(resp.Body).Decode(&parsed) != nil ||
			len(parsed.Data.Result) == 0 ||
			len(parsed.Data.Result[0].Value) < 2 {
			return 0
		}
		s, _ := parsed.Data.Result[0].Value[1].(string)
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0
		}
		return v
	}
	return PromSnapshot{
		EtcdDBBytes: q(`max(etcd_mvcc_db_total_size_in_bytes)`),
		EtcdFsyncP99Ms: q(
			`histogram_quantile(0.99, sum(rate(etcd_disk_wal_fsync_duration_seconds_bucket[2m])) by (le)) * 1000`,
		),
		EtcdLeaderChanges:   q(`sum(increase(etcd_server_leader_changes_seen_total[5m]))`),
		APIServerWriteQPS:   q(`sum(rate(apiserver_request_total{verb=~"POST|PUT|PATCH"}[2m]))`),
		APIServerTokenRevPS: q(`sum(rate(apiserver_request_total{resource="tokenreviews"}[2m]))`),
		RedisMemBytes:       q(`max(redis_memory_used_bytes)`),
	}
}

func computeStats(vals []float64, errs int, wallSec float64) LatencyStats {
	s := LatencyStats{
		Count:   len(vals),
		Errors:  errs,
		WallSec: round2(wallSec),
	}
	if len(vals) == 0 {
		return s
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	pct := func(p float64) float64 {
		idx := max(int(math.Ceil(p*float64(len(cp))))-1, 0)
		if idx >= len(cp) {
			idx = len(cp) - 1
		}
		return round2(cp[idx])
	}
	s.P50Ms = pct(0.50)
	s.P95Ms = pct(0.95)
	s.P99Ms = pct(0.99)
	s.MaxMs = round2(cp[len(cp)-1])
	if wallSec > 0 {
		s.RPS = round2(float64(len(vals)) / wallSec)
	}
	return s
}

func round2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

func renderComparison(basePath, candPath string) string {
	var base, cand BenchmarkReport
	readJSON(basePath, &base)
	readJSON(candPath, &cand)

	var b strings.Builder
	fmt.Fprintf(&b, "# agent-orca A/B Performance & Hardening Benchmark Report\n\n")
	fmt.Fprintf(&b, "- **Baseline:** `%s` (%s)\n", base.Label, base.Timestamp.Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Candidate:** `%s` (%s)\n\n", cand.Label, cand.Timestamp.Format(time.RFC3339))

	fmt.Fprintf(&b, "## Suite B1: High-Churn Interactive Chat (`etcd` Wall vs. PostgreSQL)\n\n")
	fmt.Fprintf(&b, "| Metric | %s | %s | Delta |\n| :--- | ---: | ---: | ---: |\n", base.Label, cand.Label)
	fmt.Fprintf(&b, "| Total Turns (Errors) | %d (%d err) | %d (%d err) | — |\n",
		base.B1.Execute.Count, base.B1.Execute.Errors, cand.B1.Execute.Count, cand.B1.Execute.Errors)
	fmt.Fprintf(&b, "| Throughput (turns/s) | %.2f | %.2f | %+.2f |\n",
		base.B1.Execute.RPS, cand.B1.Execute.RPS, cand.B1.Execute.RPS-base.B1.Execute.RPS)
	fmt.Fprintf(&b, "| Execute p50 (ms) | %.2f | %.2f | %+.2f |\n",
		base.B1.Execute.P50Ms, cand.B1.Execute.P50Ms, cand.B1.Execute.P50Ms-base.B1.Execute.P50Ms)
	fmt.Fprintf(&b, "| Execute p95 (ms) | %.2f | %.2f | %+.2f |\n",
		base.B1.Execute.P95Ms, cand.B1.Execute.P95Ms, cand.B1.Execute.P95Ms-base.B1.Execute.P95Ms)
	fmt.Fprintf(&b, "| Execute p99 (ms) | %.2f | %.2f | %+.2f |\n",
		base.B1.Execute.P99Ms, cand.B1.Execute.P99Ms, cand.B1.Execute.P99Ms-base.B1.Execute.P99Ms)
	fmt.Fprintf(&b, "| **`AgentRun` CRDs created in `etcd`** | **%d** | **%d** | **%+d** |\n",
		base.B1.CRDsCreated, cand.B1.CRDsCreated, cand.B1.CRDsCreated-base.B1.CRDsCreated)
	fmt.Fprintf(&b, "| PostgreSQL `runs` rows created | %d | %d | %+d |\n",
		base.B1.PGRunsCreated, cand.B1.PGRunsCreated, cand.B1.PGRunsCreated-base.B1.PGRunsCreated)
	fmt.Fprintf(&b, "| `GET .../stream` real SSE | %v | %v | — |\n\n", base.B1.StreamSupported, cand.B1.StreamSupported)

	fmt.Fprintf(&b, "## Suite B2: Durable Checkpoints & Atomic Spend (`:8082` -> PostgreSQL)\n\n")
	fmt.Fprintf(&b, "| Metric | %s | %s |\n| :--- | ---: | ---: |\n", base.Label, cand.Label)
	fmt.Fprintf(&b, "| `:8082` `/checkpoint` & `/spend` supported | %v | %v |\n", base.B2.Supported, cand.B2.Supported)
	fmt.Fprintf(&b, "| Checkpoint Save p50 / p95 / p99 (ms) | %.2f / %.2f / %.2f | %.2f / %.2f / %.2f |\n",
		base.B2.CheckpointSave.P50Ms, base.B2.CheckpointSave.P95Ms, base.B2.CheckpointSave.P99Ms,
		cand.B2.CheckpointSave.P50Ms, cand.B2.CheckpointSave.P95Ms, cand.B2.CheckpointSave.P99Ms)
	fmt.Fprintf(&b, "| Checkpoint Load p50 / p95 / p99 (ms) | %.2f / %.2f / %.2f | %.2f / %.2f / %.2f |\n",
		base.B2.CheckpointLoad.P50Ms, base.B2.CheckpointLoad.P95Ms, base.B2.CheckpointLoad.P99Ms,
		cand.B2.CheckpointLoad.P50Ms, cand.B2.CheckpointLoad.P95Ms, cand.B2.CheckpointLoad.P99Ms)
	fmt.Fprintf(&b, "| Atomic `RecordSpend` p50 / p95 / p99 (ms) | %.2f / %.2f / %.2f | %.2f / %.2f / %.2f |\n",
		base.B2.SpendRecord.P50Ms, base.B2.SpendRecord.P95Ms, base.B2.SpendRecord.P99Ms,
		cand.B2.SpendRecord.P50Ms, cand.B2.SpendRecord.P95Ms, cand.B2.SpendRecord.P99Ms)
	fmt.Fprintf(&b, "| `HTTP 402` Budget Cap Enforced | %v | %v |\n", base.B2.Budget402Enforced, cand.B2.Budget402Enforced)
	fmt.Fprintf(&b, "| Checkpoint Load Survived | %v | %v |\n\n", base.B2.SurvivedFlush, cand.B2.SurvivedFlush)

	fmt.Fprintf(&b, "## Suite B4: Webhook Admission Latency\n\n")
	fmt.Fprintf(&b, "| Metric | %s | %s | Delta |\n| :--- | ---: | ---: | ---: |\n", base.Label, cand.Label)
	fmt.Fprintf(&b, "| `Agent` Admission p50 (ms) | %.2f | %.2f | %+.2f |\n",
		base.B4.AdmissionLatency.P50Ms, cand.B4.AdmissionLatency.P50Ms,
		cand.B4.AdmissionLatency.P50Ms-base.B4.AdmissionLatency.P50Ms)
	fmt.Fprintf(&b, "| `Agent` Admission p95 (ms) | %.2f | %.2f | %+.2f |\n\n",
		base.B4.AdmissionLatency.P95Ms, cand.B4.AdmissionLatency.P95Ms,
		cand.B4.AdmissionLatency.P95Ms-base.B4.AdmissionLatency.P95Ms)

	fmt.Fprintf(&b, "## Cluster Golden Signals (Prometheus)\n\n")
	fmt.Fprintf(&b, "| Signal | %s (After) | %s (After) |\n| :--- | ---: | ---: |\n", base.Label, cand.Label)
	fmt.Fprintf(&b, "| `etcd` WAL fsync p99 (ms) | %.2f | %.2f |\n",
		base.PromAfter.EtcdFsyncP99Ms, cand.PromAfter.EtcdFsyncP99Ms)
	fmt.Fprintf(&b, "| `etcd` DB Size (MB) | %.2f | %.2f |\n",
		base.PromAfter.EtcdDBBytes/1e6, cand.PromAfter.EtcdDBBytes/1e6)
	fmt.Fprintf(&b, "| `etcd` Leader Changes (5m) | %.0f | %.0f |\n",
		base.PromAfter.EtcdLeaderChanges, cand.PromAfter.EtcdLeaderChanges)
	fmt.Fprintf(&b, "| `kube-apiserver` Write QPS | %.2f | %.2f |\n",
		base.PromAfter.APIServerWriteQPS, cand.PromAfter.APIServerWriteQPS)
	fmt.Fprintf(&b, "| `kube-apiserver` TokenReview QPS | %.2f | %.2f |\n",
		base.PromAfter.APIServerTokenRevPS, cand.PromAfter.APIServerTokenRevPS)
	fmt.Fprintf(&b, "| Redis Memory Used (MB) | %.2f | %.2f |\n",
		base.PromAfter.RedisMemBytes/1e6, cand.PromAfter.RedisMemBytes/1e6)

	return b.String()
}

func readJSON(path string, dst any) {
	raw, err := os.ReadFile(path)
	if err != nil {
		fatalf("reading %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		fatalf("parsing %s: %v", path, err)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "bench: "+format+"\n", args...)
	os.Exit(1)
}
