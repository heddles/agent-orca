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

package security

import (
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// EgressPolicyModeEnv selects the cluster egress hardening rollout mode:
	// "audit" (default — log & count violations) or "enforce" (block direct
	// port-443/6443/metadata egress from agent containers and reject disallowed hosts).
	EgressPolicyModeEnv = "EGRESS_POLICY_MODE"

	EgressModeAudit   = "audit"
	EgressModeEnforce = "enforce"

	// CloudMetadataCIDR is the IMDS link-local IP blocked in strict egress mode.
	CloudMetadataCIDR = "169.254.169.254/32"
)

var (
	egressMode atomic.Value // stores string ("audit" or "enforce")

	egressPolicyViolations = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agentorca_egress_policy_violations_total",
			Help: "Number of egress and sandbox policy violations observed or blocked.",
		},
		[]string{"rule", "namespace", "mode"},
	)
)

func init() {
	egressMode.Store(EgressModeAudit)
	ctrlmetrics.Registry.MustRegister(egressPolicyViolations)
}

// SetEgressMode sets the process-wide egress policy mode ("audit" or "enforce").
func SetEgressMode(mode string) {
	if strings.EqualFold(strings.TrimSpace(mode), EgressModeEnforce) {
		egressMode.Store(EgressModeEnforce)
		return
	}
	egressMode.Store(EgressModeAudit)
}

// SetEgressModeFromEnv reads EGRESS_POLICY_MODE and applies it.
func SetEgressModeFromEnv() {
	SetEgressMode(os.Getenv(EgressPolicyModeEnv))
}

// CurrentEgressMode returns "audit" or "enforce".
func CurrentEgressMode() string {
	if v, ok := egressMode.Load().(string); ok && v != "" {
		return v
	}
	return EgressModeAudit
}

// EgressPolicyEnforcing reports whether egress hardening is in enforce mode.
func EgressPolicyEnforcing() bool {
	return CurrentEgressMode() == EgressModeEnforce
}

// RecordEgressViolation increments agentorca_egress_policy_violations_total,
// logs a structured warning, and returns true when the current mode is enforce.
func RecordEgressViolation(rule, namespace, name, detail string) bool {
	mode := CurrentEgressMode()
	egressPolicyViolations.WithLabelValues(rule, namespace, mode).Inc()
	slog.Warn("egress policy violation",
		"rule", rule,
		"namespace", namespace,
		"name", name,
		"mode", mode,
		"detail", detail,
	)
	return mode == EgressModeEnforce
}

// CheckAllowedHost reports whether target (hostname or host:port) matches any
// entry in allowedHosts. Supports exact host, exact host:port, and leading
// wildcard subdomain patterns ("*.example.com" or "*.example.com:443").
// An empty allowedHosts slice returns false (deny by default in L7 allowlist mode).
func CheckAllowedHost(target string, allowedHosts []string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" || len(allowedHosts) == 0 {
		return false
	}
	targetHost, targetPort := splitHostPortLoose(target)
	if targetHost == "" {
		return false
	}

	for _, raw := range allowedHosts {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		entryHost, entryPort := splitHostPortLoose(entry)
		if entryPort != "" && targetPort != "" && entryPort != targetPort {
			continue
		}
		if entryPort != "" && targetPort == "" {
			continue
		}
		if strings.HasPrefix(entryHost, "*.") {
			suffix := entryHost[1:] // ".example.com"
			if strings.HasSuffix(targetHost, suffix) && len(targetHost) > len(suffix) {
				return true
			}
			continue
		}
		if targetHost == entryHost {
			return true
		}
	}
	return false
}

func splitHostPortLoose(s string) (host, port string) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return h, p
	}
	return s, ""
}
