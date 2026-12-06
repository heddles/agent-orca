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

package webhook

import (
	"fmt"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

// isOperatorUser reports whether user is the operator's ServiceAccount. With no
// operator namespace configured nobody qualifies (fail closed).
func isOperatorUser(operatorNamespace, operatorServiceAccount, user string) bool {
	if operatorNamespace == "" {
		return false
	}
	prefix := "system:serviceaccount:" + operatorNamespace + ":"
	if operatorServiceAccount != "" {
		return user == prefix+operatorServiceAccount
	}
	return strings.HasPrefix(user, prefix)
}

// validateAgentRunBoard rejects any writer other than the operator setting or
// changing spec.board. A board binding grants a run its board's sandbox and
// history, so only the wake dispatcher may assign it.
func validateAgentRunBoard(run, old *agentorcav1alpha1.AgentRun, user string, isOperator bool) error {
	var oldBoard *agentorcav1alpha1.AgentRunBoardRef
	if old != nil {
		oldBoard = old.Spec.Board
	}
	if reflect.DeepEqual(run.Spec.Board, oldBoard) {
		return nil
	}
	if !isOperator {
		return fmt.Errorf("spec.board is set only by the operator's board wake dispatcher; %q may not set or change it", user)
	}
	if run.Spec.Board != nil && run.Spec.Board.BoardID == "" {
		return fmt.Errorf("spec.board.boardID is required")
	}
	return nil
}

// validatePeerRef checks one allowPeers entry: "<name>" or "<ns>/<name>".
func validatePeerRef(ref string) error {
	name := ref
	if ns, after, ok := strings.Cut(ref, "/"); ok {
		name = after
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return fmt.Errorf("namespace %q: %s", ns, strings.Join(errs, "; "))
		}
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("agent name %q: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// validateAgentBoards enforces AgentBoardsSpec invariants beyond the CRD schema.
func validateAgentBoards(b *agentorcav1alpha1.AgentBoardsSpec) error {
	if b == nil {
		return nil
	}
	switch b.Policy {
	case "", agentorcav1alpha1.BoardPolicyTenant, agentorcav1alpha1.BoardPolicyRestricted, agentorcav1alpha1.BoardPolicyIsolated:
	default:
		return fmt.Errorf("spec.boards.policy %q must be one of tenant, restricted, isolated", b.Policy)
	}
	// An unset policy may still inherit "restricted" from the tenant default, so
	// allowPeers is only rejected next to an explicit non-restricted policy.
	if len(b.AllowPeers) > 0 && b.Policy != "" && b.Policy != agentorcav1alpha1.BoardPolicyRestricted {
		return fmt.Errorf("spec.boards.allowPeers only applies when policy is restricted (policy is %q)", b.Policy)
	}
	seen := map[string]bool{}
	for _, ref := range b.AllowPeers {
		if err := validatePeerRef(ref); err != nil {
			return fmt.Errorf("spec.boards.allowPeers: %w", err)
		}
		if seen[ref] {
			return fmt.Errorf("spec.boards.allowPeers lists %q twice", ref)
		}
		seen[ref] = true
	}
	return nil
}

// validateTenantBoards enforces TenantBoardsSpec invariants beyond the CRD
// schema. There is intentionally nothing here (or in the type) that can disable
// board audit or human steering.
func validateTenantBoards(b *agentorcav1alpha1.TenantBoardsSpec) error {
	if b == nil {
		return nil
	}
	switch b.DefaultPolicy {
	case "", agentorcav1alpha1.BoardPolicyTenant, agentorcav1alpha1.BoardPolicyRestricted:
	default:
		return fmt.Errorf("spec.boards.defaultPolicy %q must be tenant or restricted", b.DefaultPolicy)
	}
	switch b.KEM {
	case "", agentorcav1alpha1.BoardKEMHybrid, agentorcav1alpha1.BoardKEMPure:
	default:
		return fmt.Errorf("spec.boards.kem %q must be %s or %s", b.KEM, agentorcav1alpha1.BoardKEMHybrid, agentorcav1alpha1.BoardKEMPure)
	}
	if b.MaxWakesPerBoard < 0 || b.MaxWakesPerBoard > agentorcav1alpha1.MaxMaxWakesPerBoard {
		return fmt.Errorf("spec.boards.maxWakesPerBoard %d must be between 1 and %d", b.MaxWakesPerBoard, agentorcav1alpha1.MaxMaxWakesPerBoard)
	}
	if b.RetentionDays < 0 {
		return fmt.Errorf("spec.boards.retentionDays %d must be at least 1", b.RetentionDays)
	}
	if b.IdleSandboxTTL != nil && b.IdleSandboxTTL.Duration <= 0 {
		return fmt.Errorf("spec.boards.idleSandboxTTL must be positive")
	}
	return nil
}
