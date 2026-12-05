//go:build e2e
// +build e2e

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

package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/heddles/agent-orca/test/utils"
)

func hardeningE2E() bool { return os.Getenv("HARDENING_E2E") == "true" }

var _ = Describe("Production hardening", Label("hardening", "full-e2e"), Ordered, func() {
	const (
		ns              = "agent-orca-system"
		uiLocalPort     = 19183
		intLocalPort    = 19182
		testAgentName   = "e2e-hardening-agent"
		testDeployName  = "e2e-hardening-chat"
		testTenantNS    = "e2e-hardening-sandbox-ns"
		testTenantName  = "e2e-hardening-tenant"
		unsandboxedName = "e2e-unsandboxed-agent"
	)

	BeforeAll(func() {
		if !hardeningE2E() {
			Skip("requires HARDENING_E2E=true (PostgreSQL + Redis + operator cluster)")
		}
		waitForCRDReady("agents.agentorca.agentorca.io")
		waitForCRDReady("agentdeployments.agentorca.agentorca.io")
		waitForCRDReady("tenantconfigs.agentorca.agentorca.io")

		Expect(applyYAML(fmt.Sprintf(`
apiVersion: agentorca.agentorca.io/v1alpha1
kind: Agent
metadata:
  name: %s
  namespace: %s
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
  name: %s
  namespace: %s
spec:
  agentRef: %s
  inputSource:
    type: chat
  replicas: 0
  warmPoolSize: 0
`, testAgentName, ns, testDeployName, ns, testAgentName))).To(Succeed())
	})

	AfterAll(func() {
		if !hardeningE2E() {
			return
		}
		deleteResource("agentdeployment", testDeployName, ns)
		deleteResource("agent", testAgentName, ns)
		deleteResource("agent", unsandboxedName, testTenantNS)
		deleteResource("tenantconfig", testTenantName, ns)
		_, _ = utils.Run(exec.Command("kubectl", "delete", "namespace", testTenantNS, "--ignore-not-found"))
	})

	It("executes deployment chat runs in PostgreSQL without creating AgentRun CRDs in etcd", func() {
		cleanupPF := portForward(ns, "svc/agent-orca-internal-api", uiLocalPort, 8083)
		defer cleanupPF()

		beforeOut, err := utils.Run(exec.Command(
			"kubectl", "get", "agentruns", "-n", ns,
			"-l", "agentorca.io/deployment="+testDeployName, "--no-headers",
		))
		Expect(err).NotTo(HaveOccurred())
		beforeLines := countNonEmptyLines(beforeOut)

		sessionID := fmt.Sprintf("e2e-hardening-sess-%d", time.Now().UnixNano())
		payload := fmt.Sprintf(`{"input":"hardening e2e turn","sessionId":%q}`, sessionID)
		req, err := http.NewRequest(
			http.MethodPost,
			fmt.Sprintf("http://127.0.0.1:%d/api/deployments/%s/%s/execute", uiLocalPort, ns, testDeployName),
			strings.NewReader(payload),
		)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		if tok := os.Getenv("E2E_UI_TOKEN"); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}

		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		Expect(resp.StatusCode).To(Equal(http.StatusOK), "execute body: %s", string(body))

		var execResp struct {
			RunName string `json:"runName"`
		}
		Expect(json.Unmarshal(body, &execResp)).To(Succeed())
		Expect(execResp.RunName).NotTo(BeEmpty())

		afterOut, err := utils.Run(exec.Command(
			"kubectl", "get", "agentruns", "-n", ns,
			"-l", "agentorca.io/deployment="+testDeployName, "--no-headers",
		))
		Expect(err).NotTo(HaveOccurred())
		Expect(countNonEmptyLines(afterOut)).To(Equal(beforeLines),
			"PostgreSQL-backed deployment chat must create 0 AgentRun CRDs in etcd")
	})

	It("persists checkpoints and enforces HTTP 402 spend budgets via Internal API", func() {
		routerToken := os.Getenv("E2E_ROUTER_TOKEN")
		if routerToken == "" {
			Skip("requires E2E_ROUTER_TOKEN (projected SA token with audience agentorca/model-router)")
		}
		cleanupPF := portForward(ns, "svc/agent-orca-internal-api", intLocalPort, 8082)
		defer cleanupPF()

		hc := &http.Client{Timeout: 15 * time.Second}
		runID := fmt.Sprintf("e2e-hardening-run-%d", time.Now().UnixNano())
		sessionID := fmt.Sprintf("e2e-hardening-cp-%d", time.Now().UnixNano())
		blob := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("e2e-checkpoint-"), 64))

		// 1. Save checkpoint.
		cpBody := fmt.Sprintf(
			`{"runId":%q,"sessionId":%q,"messagesZstd":%q,"contextTokens":512}`,
			runID, sessionID, blob,
		)
		cpReq, err := http.NewRequest(
			http.MethodPost,
			fmt.Sprintf("http://127.0.0.1:%d/agentrun/%s/%s/checkpoint", intLocalPort, ns, runID),
			strings.NewReader(cpBody),
		)
		Expect(err).NotTo(HaveOccurred())
		cpReq.Header.Set("Content-Type", "application/json")
		cpReq.Header.Set("Authorization", "Bearer "+routerToken)
		cpResp, err := hc.Do(cpReq)
		Expect(err).NotTo(HaveOccurred())
		_ = cpResp.Body.Close()
		Expect(cpResp.StatusCode).To(BeElementOf(http.StatusOK, http.StatusCreated))

		// 2. Load checkpoint back.
		loadReq, err := http.NewRequest(
			http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:%d/agentrun/%s/%s/checkpoint?sessionId=%s", intLocalPort, ns, runID, sessionID),
			nil,
		)
		Expect(err).NotTo(HaveOccurred())
		loadReq.Header.Set("Authorization", "Bearer "+routerToken)
		loadResp, err := hc.Do(loadReq)
		Expect(err).NotTo(HaveOccurred())
		loadRaw, _ := io.ReadAll(io.LimitReader(loadResp.Body, 8192))
		_ = loadResp.Body.Close()
		Expect(loadResp.StatusCode).To(Equal(http.StatusOK))
		Expect(string(loadRaw)).To(ContainSubstring(blob))

		// 3. Enforce HTTP 402 on over-budget spend.
		overBody := fmt.Sprintf(
			`{"sessionId":%q,"costUSD":5.0,"idempotencyKey":"%s:over","maxBudgetUSD":1.0}`,
			sessionID, runID,
		)
		overReq, err := http.NewRequest(
			http.MethodPost,
			fmt.Sprintf("http://127.0.0.1:%d/agentrun/%s/%s/spend", intLocalPort, ns, runID),
			strings.NewReader(overBody),
		)
		Expect(err).NotTo(HaveOccurred())
		overReq.Header.Set("Content-Type", "application/json")
		overReq.Header.Set("Authorization", "Bearer "+routerToken)
		overResp, err := hc.Do(overReq)
		Expect(err).NotTo(HaveOccurred())
		_ = overResp.Body.Close()
		Expect(overResp.StatusCode).To(Equal(http.StatusPaymentRequired))
	})

	It("rejects unsandboxed Agents when TenantConfig sets requireSandbox: true", func() {
		Expect(applyYAML(fmt.Sprintf(`
apiVersion: v1
kind: Namespace
metadata:
  name: %s
---
apiVersion: agentorca.agentorca.io/v1alpha1
kind: TenantConfig
metadata:
  name: %s
  namespace: %s
spec:
  allowedNamespaces:
    - %s
  requireSandbox: true
`, testTenantNS, testTenantName, ns, testTenantNS))).To(Succeed())

		cmd := exec.Command("kubectl", "apply", "--dry-run=server", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: agentorca.agentorca.io/v1alpha1
kind: Agent
metadata:
  name: %s
  namespace: %s
spec:
  modelSelectorRef: openrouter
  runtime:
    ociRef: ghcr.io/heddles/agent-orca/openai-reference:latest
`, unsandboxedName, testTenantNS))
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred(), "expected requireSandbox admission rejection, got output: %s", out)
		Expect(strings.ToLower(out)).To(ContainSubstring("sandbox"))
	})
})

func countNonEmptyLines(s string) int {
	n := 0
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}
