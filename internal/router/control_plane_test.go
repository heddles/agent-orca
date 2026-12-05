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

package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/compute"
)

func TestControlPlaneServer_BindAndStatus(t *testing.T) {
	var applied compute.SidecarBinding
	cp := NewControlPlaneServer(func(b compute.SidecarBinding) error {
		applied = b
		return nil
	})
	h := cp.Handler()

	// Unbound initially.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/binding/status", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"bound":false`)) {
		t.Fatalf("initial status = (%d, %s)", rec.Code, rec.Body.String())
	}

	// Expired binding rejected with 403.
	expiredBody, _ := json.Marshal(compute.SidecarBinding{
		RunID:     "run-exp",
		Namespace: "ns-a",
		AgentName: "bot",
		ExpiresAt: time.Now().Add(-time.Minute),
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/bind", bytes.NewReader(expiredBody)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expired bind status = %d, want 403", rec.Code)
	}

	// Valid binding succeeds with 204 and updates status.
	const (
		testBindRunID     = "run-1"
		testBindSessionID = "sess-1"
	)
	validBody, _ := json.Marshal(compute.SidecarBinding{
		RunID:              testBindRunID,
		SessionID:          testBindSessionID,
		TenantID:           "tnt_01960000-0000-7000-8000-000000000001",
		Namespace:          "ns-a",
		AgentName:          "bot",
		AllowedEgressHosts: []string{"api.github.com:443"},
		ExpiresAt:          time.Now().Add(10 * time.Minute),
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/bind", bytes.NewReader(validBody)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid bind status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if applied.RunID != testBindRunID || cp.ActiveBinding().SessionID != testBindSessionID {
		t.Fatalf("binding not applied: applied=%+v active=%+v", applied, cp.ActiveBinding())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/binding/status", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"bound":true`)) {
		t.Fatalf("bound status = (%d, %s)", rec.Code, rec.Body.String())
	}
}
