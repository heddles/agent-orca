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

package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func overrideConnectTiming(t *testing.T, attemptTimeout, retryDelay time.Duration, maxRetries int) {
	t.Helper()
	origTimeout := connectAttemptTimeout
	origDelay := connectRetryDelay
	origRetries := connectMaxRetries
	connectAttemptTimeout = attemptTimeout
	connectRetryDelay = retryDelay
	connectMaxRetries = maxRetries
	t.Cleanup(func() {
		connectAttemptTimeout = origTimeout
		connectRetryDelay = origDelay
		connectMaxRetries = origRetries
	})
}

func TestNew_HTTPConnectTimeoutIsBoundedAndActionable(t *testing.T) {
	overrideConnectTiming(t, 60*time.Millisecond, 10*time.Millisecond, 2)

	release := make(chan struct{})
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	start := time.Now()
	client := New(context.Background(), []ServerConfig{{
		Name:      "k8s-builder",
		Transport: TransportHTTP,
		URL:       srv.URL,
	}})
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("New took %v; expected bounded connect timeout", elapsed)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3 (1 initial + 2 retries)", got)
	}
	srvErr := client.ServerError("k8s-builder")
	if srvErr == nil {
		t.Fatal("ServerError(k8s-builder) = nil, want recorded timeout error")
	}
	for _, want := range []string{"k8s-builder", "timed out", "NetworkPolicy"} {
		if !strings.Contains(srvErr.Error(), want) {
			t.Errorf("ServerError = %q, want substring %q", srvErr.Error(), want)
		}
	}

	_, callErr := client.Call(context.Background(), "k8s-builder:list_pods", "{}")
	if callErr == nil {
		t.Fatal("Call returned nil error for unreachable server")
	}
	for _, want := range []string{"k8s-builder", "unreachable", "timed out"} {
		if !strings.Contains(callErr.Error(), want) {
			t.Errorf("Call error = %q, want substring %q", callErr.Error(), want)
		}
	}
}

func TestNew_RetryStopsOnContextCancel(t *testing.T) {
	overrideConnectTiming(t, 50*time.Millisecond, 5*time.Second, 5)

	ctx, cancel := context.WithCancel(context.Background())
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	start := time.Now()
	_ = New(ctx, []ServerConfig{{
		Name:      "flaky",
		Transport: TransportHTTP,
		URL:       srv.URL,
	}})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("canceled context still waited %v", elapsed)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1 after context cancel", got)
	}
}
