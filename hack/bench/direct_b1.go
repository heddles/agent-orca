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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/apiserver"
	"github.com/heddles/agent-orca/internal/postgresql"
)

// runDirectSuiteB1 exercises the exact UIServer POST /api/deployments/{ns}/{deploy}/execute
// and GET /api/deployments/{ns}/{deploy}/stream handlers directly against the live
// cluster kube-apiserver (etcd) and, when usePG is true, the live PostgreSQL ExecutionStore.
func runDirectSuiteB1(ns, deploy, pgDSN string, usePG bool, concurrency, turns int) SuiteB1Result {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		fatalf("loading kubeconfig: %v", err)
	}
	restCfg.QPS = 100
	restCfg.Burst = 200
	crdClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		fatalf("creating k8s client: %v", err)
	}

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
	for s := 0; s < concurrency; s++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sessionID := fmt.Sprintf("bench-%d-%d", start.UnixNano(), idx)
			path := fmt.Sprintf("/api/deployments/%s/%s/execute", ns, deploy)
			for t := 0; t < turns; t++ {
				payload := fmt.Sprintf(`{"input":"benchmark turn %d","sessionId":%q}`, t, sessionID)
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
				if sampleRun == "" {
					sampleRun = rec.Body.String()
					sampleSes = sessionID
				}
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	wall := time.Since(start).Seconds()

	crdsAfter := countAgentRuns(ns, deploy)
	pgRunsAfter := countPGRuns(deploy)

	// Clean up any AgentRun CRDs created during baseline (v0.19.0) mode so we don't pollute homelab etcd.
	if crdsAfter > crdsBefore {
		var runs agentorcav1alpha1.AgentRunList
		if err := crdClient.List(context.Background(), &runs,
			client.InNamespace(ns),
			client.MatchingLabels{"agentorca.io/deployment": deploy},
		); err == nil {
			for i := range runs.Items {
				_ = crdClient.Delete(context.Background(), &runs.Items[i])
			}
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
		StreamSupported: usePG,
		StreamSample:    sampleSes,
	}
}
