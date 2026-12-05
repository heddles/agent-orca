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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/heddles/agent-orca/internal/compute"
)

// ControlPlaneServer serves the dedicated mTLS binding listener on model-router
// (isolated from the agent container's :8080 endpoint) so the operator can push
// SidecarBinding payloads into generic warm-pool pods after Allocate().
type ControlPlaneServer struct {
	mu      sync.RWMutex
	binding *compute.SidecarBinding
	onBind  func(compute.SidecarBinding) error
}

// NewControlPlaneServer creates a ControlPlaneServer. onBind is invoked
// synchronously before acknowledging POST /v1/bind.
func NewControlPlaneServer(onBind func(compute.SidecarBinding) error) *ControlPlaneServer {
	return &ControlPlaneServer{onBind: onBind}
}

// ActiveBinding returns a copy of the currently bound SidecarBinding, or nil if unbound.
func (c *ControlPlaneServer) ActiveBinding() *compute.SidecarBinding {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.binding == nil {
		return nil
	}
	cp := *c.binding
	return &cp
}

// Handler returns the HTTP handler for the dedicated control-plane port.
func (c *ControlPlaneServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/bind", c.handleBind)
	mux.HandleFunc("/v1/binding/status", c.handleStatus)
	return mux
}

func (c *ControlPlaneServer) handleBind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	var b compute.SidecarBinding
	if err := json.Unmarshal(body, &b); err != nil {
		http.Error(w, fmt.Sprintf("invalid binding JSON: %v", err), http.StatusBadRequest)
		return
	}
	if b.RunID == "" || b.Namespace == "" || b.AgentName == "" {
		http.Error(w, "runId, namespace, and agentName are required", http.StatusBadRequest)
		return
	}
	if !b.ExpiresAt.IsZero() && time.Now().UTC().After(b.ExpiresAt) {
		http.Error(w, "binding token already expired", http.StatusForbidden)
		return
	}
	if c.onBind != nil {
		if err := c.onBind(b); err != nil {
			http.Error(w, fmt.Sprintf("applying binding: %v", err), http.StatusConflict)
			return
		}
	}
	c.mu.Lock()
	c.binding = &b
	c.mu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

func (c *ControlPlaneServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	b := c.ActiveBinding()
	w.Header().Set("Content-Type", "application/json")
	if b == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"bound": false})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"bound":     true,
		"runId":     b.RunID,
		"sessionId": b.SessionID,
		"tenantId":  b.TenantID,
	})
}

// NewControlPlaneTLSConfig builds a strict mTLS tls.Config requiring client
// certificates signed by clientCAPath (the operator's control-plane CA).
func NewControlPlaneTLSConfig(certPath, keyPath, clientCAPath string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("loading control-plane keypair: %w", err)
	}
	caPEM, err := os.ReadFile(clientCAPath)
	if err != nil {
		return nil, fmt.Errorf("reading control-plane client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parsing control-plane client CA PEM")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}, nil
}

// ControlPlaneTLSConfigFromEnv reads optional control-plane mTLS settings from
// environment variables (CONTROL_PLANE_ADDR, CONTROL_PLANE_TLS_CERT,
// CONTROL_PLANE_TLS_KEY, CONTROL_PLANE_CLIENT_CA). Returns enabled=false when
// no TLS cert/key/CA is configured.
func ControlPlaneTLSConfigFromEnv() (addr string, tlsCfg *tls.Config, enabled bool, err error) {
	certPath := os.Getenv("CONTROL_PLANE_TLS_CERT")
	keyPath := os.Getenv("CONTROL_PLANE_TLS_KEY")
	caPath := os.Getenv("CONTROL_PLANE_CLIENT_CA")
	if certPath == "" && keyPath == "" && caPath == "" {
		return "", nil, false, nil
	}
	if certPath == "" || keyPath == "" || caPath == "" {
		return "", nil, false, fmt.Errorf("CONTROL_PLANE_TLS_CERT, CONTROL_PLANE_TLS_KEY, and CONTROL_PLANE_CLIENT_CA must all be set")
	}
	addr = os.Getenv("CONTROL_PLANE_ADDR")
	if addr == "" {
		addr = fmt.Sprintf(":%d", compute.DefaultControlPort)
	}
	tlsCfg, err = NewControlPlaneTLSConfig(certPath, keyPath, caPath)
	if err != nil {
		return "", nil, false, err
	}
	return addr, tlsCfg, true, nil
}
