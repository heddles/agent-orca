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
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/apiserver"
	"github.com/heddles/agent-orca/internal/compute"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/router"
	"github.com/heddles/agent-orca/internal/state"
)

// StressReport captures the extended breaking-point suites (S4, S5, S6).
type StressReport struct {
	Label     string        `json:"label"`
	Timestamp time.Time     `json:"timestamp"`
	S4Bind    []S4BindStep  `json:"s4Bind"`
	S5SSE     []S5SSEStep   `json:"s5SSE"`
	S5BreakPt string        `json:"s5BreakPoint"`
	S6Chaos   S6ChaosResult `json:"s6Chaos"`
}

// S4BindStep captures mTLS /v1/bind + IdleReclaimer churn at a given concurrency.
type S4BindStep struct {
	Mode          string       `json:"mode"` // "mtls_pooled" | "mtls_cold_handshake"
	Concurrency   int          `json:"concurrency"`
	OpsPerWorker  int          `json:"opsPerWorker"`
	BindStats     LatencyStats `json:"bindStats"`
	ReclaimedPods int          `json:"reclaimedPods"`
	ErrorRatePct  float64      `json:"errorRatePct"`
	Tripped       bool         `json:"tripped"`
	TripReason    string       `json:"tripReason,omitempty"`
}

// S5SSEStep captures live Redis + PostgreSQL SSE fanout performance.
type S5SSEStep struct {
	Concurrency    int          `json:"concurrency"`
	CompleteStats  LatencyStats `json:"completeStats"`
	TTFTStats      LatencyStats `json:"ttftStats"`
	TokensReceived int64        `json:"tokensReceived"`
	ErrorRatePct   float64      `json:"errorRatePct"`
	RedisMemAfter  int64        `json:"redisMemAfter"`
	Tripped        bool         `json:"tripped"`
	TripReason     string       `json:"tripReason,omitempty"`
}

// S6ChaosResult captures durability and recovery metrics under fault injection.
type S6ChaosResult struct {
	SessionsTotal       int          `json:"sessionsTotal"`
	CheckpointsSaved    int          `json:"checkpointsSaved"`
	CheckpointsSurvived int          `json:"checkpointsSurvived"`
	SpendExpectedUSD    float64      `json:"spendExpectedUSD"`
	SpendActualUSD      float64      `json:"spendActualUSD"`
	PodsReclaimed       int          `json:"podsReclaimed"`
	RecoveryStats       LatencyStats `json:"recoveryStats"`
	RedisKeysPurged     int          `json:"redisKeysPurged"`
}

func runAllStress(label, promURL, ns, deploy, pgDSN, redisURL, tenantID string) StressReport {
	hc := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        128,
			MaxIdleConnsPerHost: 128,
		},
	}

	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))
	defer slog.SetDefault(prevLogger)

	fmt.Printf("=== [%s] Suite S4: mTLS /v1/bind & IdleReclaimer Churn Ramp ===\n", label)
	s4 := runRampS4BindAndReclaim(ns, tenantID)

	var s5 []S5SSEStep
	s5Break := "skipped (requires -pg-dsn and -redis-url)"
	if pgDSN != "" && redisURL != "" {
		fmt.Printf("=== [%s] Suite S5: High-Fanout Live SSE Streaming Ramp ===\n", label)
		s5, s5Break = runRampS5SSEFanout(hc, promURL, ns, deploy, pgDSN, redisURL, tenantID)
	}

	var s6 S6ChaosResult
	if pgDSN != "" && redisURL != "" {
		fmt.Printf("=== [%s] Suite S6: Chaos Recovery Under Load (Redis Eviction + Pod Reclamation) ===\n", label)
		s6 = runRampS6ChaosRecovery(pgDSN, redisURL, tenantID)
	}

	return StressReport{
		Label:     label,
		Timestamp: time.Now().UTC(),
		S4Bind:    s4,
		S5SSE:     s5,
		S5BreakPt: s5Break,
		S6Chaos:   s6,
	}
}

func generateBenchMTLS(dir string) (caPath, srvCert, srvKey, cliCert, cliKey string) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		fatalf("generate bench CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "bench-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(2 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		fatalf("create bench CA cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPath = filepath.Join(dir, "ca.crt")
	writeBenchPEM(caPath, "CERTIFICATE", caDER)

	issue := func(name string, serial int64, isServer bool) (string, string) {
		k, genErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if genErr != nil {
			fatalf("generate %s key: %v", name, genErr)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(2 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
		}
		if isServer {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, certErr := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if certErr != nil {
			fatalf("create %s cert: %v", name, certErr)
		}
		kDER, _ := x509.MarshalECPrivateKey(k)
		cp := filepath.Join(dir, name+".crt")
		kp := filepath.Join(dir, name+".key")
		writeBenchPEM(cp, "CERTIFICATE", der)
		writeBenchPEM(kp, "EC PRIVATE KEY", kDER)
		return cp, kp
	}
	srvCert, srvKey = issue("server", 2, true)
	cliCert, cliKey = issue("client", 3, false)
	return caPath, srvCert, srvKey, cliCert, cliKey
}

func writeBenchPEM(path, blockType string, der []byte) {
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
		fatalf("write %s: %v", path, err)
	}
}

type noopReleaseBackend struct {
	released atomic.Int64
}

func (n *noopReleaseBackend) Type() compute.BackendType { return compute.BackendTypeSandboxPool }
func (n *noopReleaseBackend) Capabilities() compute.BackendCapabilities {
	return compute.BackendCapabilities{SupportsWarmPool: true, SupportsSuspend: false, RequiresSandbox: true}
}
func (n *noopReleaseBackend) Allocate(context.Context, compute.AllocationRequest) (*compute.Allocation, error) {
	return nil, nil
}
func (n *noopReleaseBackend) Bind(context.Context, string, compute.SidecarBinding) error { return nil }
func (n *noopReleaseBackend) Inspect(context.Context, string) (*compute.Allocation, error) {
	return nil, nil
}
func (n *noopReleaseBackend) Suspend(context.Context, string) error {
	return compute.ErrSuspendUnsupported
}
func (n *noopReleaseBackend) Resume(context.Context, string) (*compute.Allocation, error) {
	return nil, compute.ErrSuspendUnsupported
}
func (n *noopReleaseBackend) Release(context.Context, string) error {
	n.released.Add(1)
	return nil
}

func runRampS4BindAndReclaim(ns, tenantID string) []S4BindStep {
	dir, err := os.MkdirTemp("", "orca-bench-mtls-*")
	if err != nil {
		fatalf("mkdtemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	caPath, srvCert, srvKey, cliCert, cliKey := generateBenchMTLS(dir)
	srvTLS, err := router.NewControlPlaneTLSConfig(srvCert, srvKey, caPath)
	if err != nil {
		fatalf("control plane tls: %v", err)
	}

	cp := router.NewControlPlaneServer(func(compute.SidecarBinding) error { return nil })
	ts := httptest.NewUnstartedServer(cp.Handler())
	ts.TLS = srvTLS
	ts.StartTLS()
	defer ts.Close()

	steps := []int{10, 50, 100, 250, 500}
	const opsPerWorker = 5
	out := make([]S4BindStep, 0, len(steps)*2)

	for _, mode := range []string{"mtls_pooled", "mtls_cold_handshake"} {
		hc, err := compute.NewControlPlaneHTTPClient(cliCert, cliKey, caPath)
		if err != nil {
			fatalf("control plane client: %v", err)
		}
		if mode == "mtls_cold_handshake" {
			tr := hc.Transport.(*http.Transport).Clone()
			tr.DisableKeepAlives = true
			tr.TLSClientConfig = &tls.Config{
				MinVersion:   tls.VersionTLS13,
				Certificates: tr.TLSClientConfig.Certificates,
				RootCAs:      tr.TLSClientConfig.RootCAs,
			}
			hc = &http.Client{Timeout: 10 * time.Second, Transport: tr}
		}
		binder := compute.HTTPBinder(hc)

		for _, conc := range steps {
			reclaimer := compute.NewIdleReclaimer()
			backend := &noopReleaseBackend{}
			var (
				wg   sync.WaitGroup
				mu   sync.Mutex
				lats []float64
				errs int64
			)
			start := time.Now()
			for w := range conc {
				wg.Add(1)
				go func(wIdx int) {
					defer wg.Done()
					for op := range opsPerWorker {
						sid := fmt.Sprintf("s4-%s-%d-%d-%d", mode, conc, wIdx, op)
						t0 := time.Now()
						bErr := binder(context.Background(), ts.URL, compute.SidecarBinding{
							RunID:     fmt.Sprintf("run-%s", sid),
							SessionID: sid,
							TenantID:  tenantID,
							Namespace: ns,
							AgentName: "bench-agent",
							ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
						})
						dt := float64(time.Since(t0).Microseconds()) / 1000.0
						if bErr != nil {
							atomic.AddInt64(&errs, 1)
							continue
						}
						reclaimer.Track(sid, ns+"/pod-"+sid, backend, time.Nanosecond)
						mu.Lock()
						lats = append(lats, dt)
						mu.Unlock()
					}
				}(w)
			}
			wg.Wait()
			reclaimed := reclaimer.ReapOnce(context.Background())
			wall := time.Since(start).Seconds()
			stats := computeStats(lats, int(errs), wall)
			total := conc * opsPerWorker
			errRate := round2(float64(errs) * 100.0 / float64(total))
			tripped := errRate > rampMaxErrorRatePct || stats.P99Ms > rampMaxP99Ms
			reason := ""
			if errRate > rampMaxErrorRatePct {
				reason = fmt.Sprintf("err %.2f%% > %.1f%%", errRate, rampMaxErrorRatePct)
			} else if stats.P99Ms > rampMaxP99Ms {
				reason = fmt.Sprintf("p99 %.2fms > %.0fms", stats.P99Ms, rampMaxP99Ms)
			}

			out = append(out, S4BindStep{
				Mode:          mode,
				Concurrency:   conc,
				OpsPerWorker:  opsPerWorker,
				BindStats:     stats,
				ReclaimedPods: reclaimed,
				ErrorRatePct:  errRate,
				Tripped:       tripped,
				TripReason:    reason,
			})
			fmt.Printf("  [S4 %s c=%d] rps=%.2f p50=%.2fms p95=%.2fms p99=%.2fms err=%.2f%% reclaimed=%d tripped=%v\n",
				mode, conc, stats.RPS, stats.P50Ms, stats.P95Ms, stats.P99Ms, errRate, reclaimed, tripped)
			if tripped {
				break
			}
		}
	}
	return out
}

func runRampS5SSEFanout(
	hc *http.Client, promURL, ns, deploy, pgDSN, redisURL, tenantID string,
) ([]S5SSEStep, string) {
	pgStore, err := postgresql.NewStore(pgDSN)
	if err != nil {
		fatalf("S5 postgres connect: %v", err)
	}
	defer func() { _ = pgStore.Close() }()

	st, err := state.NewStoreFromConfig(state.Config{Backend: "redis", RedisURL: redisURL})
	if err != nil {
		fatalf("S5 redis connect: %v", err)
	}
	defer func() { _ = st.Close() }()

	opts, err := state.ParseRedisURL(redisURL)
	if err != nil {
		fatalf("S5 parse redis url: %v", err)
	}
	rClient := redis.NewClient(opts)
	defer func() { _ = rClient.Close() }()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)
	dep := &agentorcav1alpha1.AgentDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: deploy, Namespace: ns},
		Spec:       agentorcav1alpha1.AgentDeploymentSpec{AgentRef: "bench-noop", WarmPoolSize: 0},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dep).Build()

	ui := apiserver.NewUIServer(nil, fakeClient, true, st, false, nil, pgStore, nil)
	ts := httptest.NewServer(ui.Handler())
	defer ts.Close()

	streamHC := &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        600,
			MaxIdleConnsPerHost: 600,
		},
	}

	execStore := pgStore.ExecutionStore()
	tctx := postgresql.WithTenant(context.Background(), tenantID)

	steps := []int{25, 100, 250, 500}
	out := make([]S5SSEStep, 0, len(steps))
	breakPt := "none (all SSE fanout steps passed)"

	for _, conc := range steps {
		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			compLats []float64
			ttftLats []float64
			errs     int64
			tokTotal int64
		)
		start := time.Now()
		for i := range conc {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sid := fmt.Sprintf("s5-sess-%d-%d-%d", conc, start.UnixNano(), idx)
				run, cErr := execStore.CreateRun(tctx, execution.CreateRunParams{
					Namespace:      ns,
					AgentName:      "bench-noop",
					Source:         execution.RunSourceDeploymentAPI,
					DeploymentName: deploy,
					SessionID:      sid,
					InputPayload:   []byte("stream bench"),
				})
				if cErr != nil {
					atomic.AddInt64(&errs, 1)
					return
				}
				running, trErr := execStore.TransitionRun(tctx, execution.RunTransition{
					RunID:           run.ID,
					ExpectedVersion: run.Version,
					ToStatus:        execution.RunStatusRunning,
				})
				if trErr != nil {
					atomic.AddInt64(&errs, 1)
					return
				}

				streamURL := fmt.Sprintf("%s/api/deployments/%s/%s/stream?sessionId=%s&runId=%s",
					ts.URL, ns, deploy, url.QueryEscape(sid), url.QueryEscape(run.ID))

				t0 := time.Now()
				// Publish token burst + terminal sentinel shortly after opening stream.
				go func() {
					time.Sleep(15 * time.Millisecond)
					streamKey := fmt.Sprintf("tokens:%s:%s", ns, run.ID)
					for tk := range 5 {
						_ = st.SaveToken(context.Background(), streamKey, fmt.Sprintf("tok-%d ", tk))
					}
					_, _ = execStore.TransitionRun(tctx, execution.RunTransition{
						RunID:           run.ID,
						ExpectedVersion: running.Version,
						ToStatus:        execution.RunStatusSucceeded,
						OutputPayload:   []byte("tok-0 tok-1 tok-2 tok-3 tok-4 "),
					})
					_ = st.SaveToken(context.Background(), streamKey, "\x00"+`{"type":"__terminal__"}`)
				}()

				resp, reqErr := streamHC.Get(streamURL)
				if reqErr != nil || resp.StatusCode != http.StatusOK {
					atomic.AddInt64(&errs, 1)
					if resp != nil {
						_ = resp.Body.Close()
					}
					return
				}
				scanner := bufio.NewScanner(resp.Body)
				gotFirst := false
				gotFinal := false
				var ttftMs float64
				var seenToks int64
				for scanner.Scan() {
					line := scanner.Text()
					if !strings.HasPrefix(line, "data:") {
						continue
					}
					if !gotFirst {
						gotFirst = true
						ttftMs = float64(time.Since(t0).Microseconds()) / 1000.0
					}
					if strings.Contains(line, `"type":"token"`) {
						seenToks++
					}
					if strings.Contains(line, `"type":"finalOutput"`) {
						gotFinal = true
						break
					}
				}
				_ = resp.Body.Close()
				compMs := float64(time.Since(t0).Microseconds()) / 1000.0
				if !gotFinal {
					atomic.AddInt64(&errs, 1)
					return
				}
				atomic.AddInt64(&tokTotal, seenToks)
				mu.Lock()
				compLats = append(compLats, compMs)
				if gotFirst {
					ttftLats = append(ttftLats, ttftMs)
				}
				mu.Unlock()
			}(i)
		}
		wg.Wait()
		wall := time.Since(start).Seconds()
		memAfter := currentRedisUsedBytes(rClient, hc, promURL)

		// Clean up S5 runs/sessions in PG.
		cleanupPGRampData("DELETE FROM runs WHERE session_id LIKE 's5-sess-%'; " +
			"DELETE FROM sessions WHERE id LIKE 's5-sess-%';")

		compStats := computeStats(compLats, int(errs), wall)
		ttftStats := computeStats(ttftLats, int(errs), wall)
		errRate := round2(float64(errs) * 100.0 / float64(conc))
		tripped := errRate > rampMaxErrorRatePct || compStats.P99Ms > 5000.0 || memAfter > rampMaxRedisBytes
		reason := ""
		if errRate > rampMaxErrorRatePct {
			reason = fmt.Sprintf("err %.2f%% > %.1f%%", errRate, rampMaxErrorRatePct)
		} else if compStats.P99Ms > 5000.0 {
			reason = fmt.Sprintf("p99 %.2fms > 5000ms", compStats.P99Ms)
		} else if memAfter > rampMaxRedisBytes {
			reason = fmt.Sprintf("redis mem %.1fMB > 250MB", float64(memAfter)/(1024*1024))
		}

		out = append(out, S5SSEStep{
			Concurrency:    conc,
			CompleteStats:  compStats,
			TTFTStats:      ttftStats,
			TokensReceived: tokTotal,
			ErrorRatePct:   errRate,
			RedisMemAfter:  memAfter,
			Tripped:        tripped,
			TripReason:     reason,
		})
		fmt.Printf("  [S5 SSE c=%d] rps=%.2f ttft_p99=%.2fms comp_p99=%.2fms err=%.2f%% toks=%d mem=%.1fMB tripped=%v\n",
			conc, compStats.RPS, ttftStats.P99Ms, compStats.P99Ms, errRate, tokTotal,
			float64(memAfter)/(1024*1024), tripped)
		if tripped {
			breakPt = fmt.Sprintf("c=%d (%s)", conc, reason)
			break
		}
	}
	return out, breakPt
}

func runRampS6ChaosRecovery(pgDSN, redisURL, tenantID string) S6ChaosResult {
	pgStore, err := postgresql.NewStore(pgDSN)
	if err != nil {
		fatalf("S6 postgres connect: %v", err)
	}
	defer func() { _ = pgStore.Close() }()

	st, err := state.NewStoreFromConfig(state.Config{Backend: "redis", RedisURL: redisURL})
	if err != nil {
		fatalf("S6 redis connect: %v", err)
	}
	defer func() { _ = st.Close() }()

	execStore := pgStore.ExecutionStore()
	ctx := postgresql.WithTenant(context.Background(), tenantID)

	const sessions = 50
	const spendPerSession = 0.05
	batchID := time.Now().UnixNano()
	payload := makeDeterministicBytes(32 * 1024)

	reclaimer := compute.NewIdleReclaimer()
	backend := &noopReleaseBackend{}
	saved := 0

	// Phase 1: Seed 50 active sessions with Postgres checkpoints, Postgres spend,
	// Redis ephemeral KV cache, and tracked pod allocations.
	for i := range sessions {
		sid := fmt.Sprintf("s6-chaos-%d-%d", batchID, i)
		runID := fmt.Sprintf("s6-run-%d-%d", batchID, i)
		if _, err := execStore.SaveCheckpoint(ctx, execution.Checkpoint{
			RunID:         runID,
			SessionID:     sid,
			MessagesZstd:  payload,
			ContextTokens: 4096,
		}); err == nil {
			saved++
		}
		_, _ = execStore.RecordSpend(ctx, execution.SpendDelta{
			RunID:          runID,
			SessionID:      sid,
			CostUSD:        spendPerSession,
			PromptTokens:   200,
			IdempotencyKey: fmt.Sprintf("s6:%d:%d", batchID, i),
		}, 10.0)
		_ = st.SaveKV(context.Background(), "bench-chaos", sid, payload, 5*time.Minute)
		reclaimer.Track(sid, "agent-orca-system/pod-"+sid, backend, time.Nanosecond)
	}

	// Phase 2: Inject chaos — purge all bench-chaos Redis keys + reclaim all pods.
	purged := 0
	if keys, err := st.ListKV(context.Background(), "bench-chaos"); err == nil {
		for _, k := range keys {
			if st.DeleteKV(context.Background(), "bench-chaos", k) == nil {
				purged++
			}
		}
	}
	reclaimed := reclaimer.ReapOnce(context.Background())

	// Phase 3: Measure recovery — reload every session's latest checkpoint & spend from PG.
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		recLats  []float64
		recErrs  int64
		survived int64
		spendSum float64
	)
	tStart := time.Now()
	for i := range sessions {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sid := fmt.Sprintf("s6-chaos-%d-%d", batchID, idx)
			t0 := time.Now()
			cp, cpErr := execStore.LoadLatestCheckpoint(ctx, sid)
			sp, spErr := execStore.GetSessionSpend(ctx, sid)
			dt := float64(time.Since(t0).Microseconds()) / 1000.0
			if cpErr != nil || spErr != nil || len(cp.MessagesZstd) != len(payload) {
				atomic.AddInt64(&recErrs, 1)
				return
			}
			atomic.AddInt64(&survived, 1)
			mu.Lock()
			recLats = append(recLats, dt)
			spendSum += sp.TotalCostUSD
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	wall := time.Since(tStart).Seconds()

	cleanupPGRampData("DELETE FROM run_checkpoints WHERE session_id LIKE 's6-chaos-%'; " +
		"DELETE FROM run_spend WHERE run_id LIKE 's6-run-%'; " +
		"DELETE FROM run_spend_events WHERE run_id LIKE 's6-run-%';")

	res := S6ChaosResult{
		SessionsTotal:       sessions,
		CheckpointsSaved:    saved,
		CheckpointsSurvived: int(survived),
		SpendExpectedUSD:    round2(float64(sessions) * spendPerSession),
		SpendActualUSD:      round2(spendSum),
		PodsReclaimed:       reclaimed,
		RecoveryStats:       computeStats(recLats, int(recErrs), wall),
		RedisKeysPurged:     purged,
	}
	fmt.Printf("  [S6 Chaos] survived=%d/%d spend=$%.2f/$%.2f reclaimed=%d purged_redis=%d rec_p99=%.2fms\n",
		res.CheckpointsSurvived, res.CheckpointsSaved, res.SpendActualUSD, res.SpendExpectedUSD,
		res.PodsReclaimed, res.RedisKeysPurged, res.RecoveryStats.P99Ms)
	return res
}
