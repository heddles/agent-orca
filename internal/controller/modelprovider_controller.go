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

package controller

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/providerdecider"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	decisionProbeTimeout        = 10 * time.Second
	decisionReadyRequeueAfter   = 15 * time.Minute
	decisionUnreadyRequeueAfter = 30 * time.Second
)

// ModelProviderReconciler reconciles a ModelProvider object.
type ModelProviderReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// ProbeDecision optionally overrides the endpoint readiness probe for
	// protocol: decisions providers in tests. nil uses the registered WireAdapter.
	ProbeDecision func(ctx context.Context, p providerdecider.ResolvedProvider) error
}

// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=modelproviders,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=modelproviders/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=modelproviders/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

func (r *ModelProviderReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var mp agentorcav1alpha1.ModelProvider
	if err := r.Get(ctx, req.NamespacedName, &mp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	ready, reason, message := r.checkProvider(ctx, &mp)

	patch := client.MergeFrom(mp.DeepCopy())
	mp.Status.Ready = ready
	mp.Status.Message = message
	now := metav1.Now()
	mp.Status.LastChecked = &now

	condStatus := metav1.ConditionTrue
	if !ready {
		condStatus = metav1.ConditionFalse
	}
	setCondition(&mp.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             condStatus,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})

	if err := r.Status().Patch(ctx, &mp, patch); err != nil {
		return ctrl.Result{}, fmt.Errorf("patching ModelProvider status: %w", err)
	}
	requeueAfter := 5 * time.Minute
	if mp.Spec.EffectiveProtocol() == agentorcav1alpha1.ModelProviderProtocolDecisions {
		if ready {
			requeueAfter = decisionReadyRequeueAfter
		} else {
			requeueAfter = decisionUnreadyRequeueAfter
		}
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *ModelProviderReconciler) checkProvider(ctx context.Context, mp *agentorcav1alpha1.ModelProvider) (ready bool, reason, message string) {
	valid, msg := r.validate(mp)
	if !valid {
		return false, "Validated", msg
	}
	if mp.Spec.EffectiveProtocol() != agentorcav1alpha1.ModelProviderProtocolDecisions {
		return true, "Validated", msg
	}
	if denied, err := tenancy.EnforceRefs(ctx, r.Client, mp); err != nil {
		return false, "CredentialsError", fmt.Sprintf("checking tenant refs: %v", err)
	} else if denied != "" {
		return false, "TenantRefDenied", denied
	}
	key, err := providerdecider.ReadSecretKey(ctx, r.Client, mp.Namespace, mp.Spec.CredentialsRef, mp.Name)
	if err != nil {
		return false, "CredentialsMissing", err.Error()
	}
	resolved := providerdecider.FromModelProvider(mp, key)
	probeCtx, cancel := context.WithTimeout(ctx, decisionProbeTimeout)
	defer cancel()

	var probeErr error
	if r.ProbeDecision != nil {
		probeErr = r.ProbeDecision(probeCtx, resolved)
	} else {
		adapter, err := providerdecider.Lookup(resolved.WireFormat)
		if err != nil {
			return false, "InvalidSpec", err.Error()
		}
		probeErr = adapter.Probe(probeCtx, resolved)
	}
	if probeErr != nil {
		return false, "EndpointUnreachable", fmt.Sprintf("decision endpoint probe failed: %v", probeErr)
	}
	return true, "EndpointReady", fmt.Sprintf("decision provider %s (%s) ready", resolved.Model, resolved.WireFormat)
}

// validate checks the ModelProvider spec for obvious configuration errors.
// For chat providers, full health-checking is deferred to the model-router sidecar.
func (r *ModelProviderReconciler) validate(mp *agentorcav1alpha1.ModelProvider) (bool, string) {
	switch mp.Spec.EffectiveProtocol() {
	case agentorcav1alpha1.ModelProviderProtocolChat:
		if mp.Spec.LiteLLMModel == "" {
			return false, "spec.litellmModel is required"
		}
		if !strings.Contains(mp.Spec.LiteLLMModel, "/") {
			return false, fmt.Sprintf("spec.litellmModel %q must be in <provider>/<model> format (e.g. anthropic/claude-sonnet-4-6)", mp.Spec.LiteLLMModel)
		}
		if mp.Spec.CredentialsRef.Name == "" {
			return false, "spec.credentialsRef.name is required"
		}
		if mp.Spec.CredentialsRef.Key == "" {
			return false, "spec.credentialsRef.key is required"
		}
		return true, fmt.Sprintf("provider %s validated", mp.Spec.LiteLLMModel)

	case agentorcav1alpha1.ModelProviderProtocolDecisions:
		if mp.Spec.EffectiveModel() == "" {
			return false, "spec.model (or spec.litellmModel) is required for protocol: decisions"
		}
		if strings.TrimSpace(mp.Spec.BaseURL) == "" {
			return false, "spec.baseURL is required for protocol: decisions"
		}
		u, err := url.Parse(strings.TrimSpace(mp.Spec.BaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return false, fmt.Sprintf("spec.baseURL %q must be a valid http or https URL", mp.Spec.BaseURL)
		}
		if mp.Spec.CredentialsRef.Name == "" {
			return false, "spec.credentialsRef.name is required"
		}
		if mp.Spec.CredentialsRef.Key == "" {
			return false, "spec.credentialsRef.key is required"
		}
		if _, err := providerdecider.Lookup(mp.Spec.EffectiveWireFormat()); err != nil {
			return false, err.Error()
		}
		return true, fmt.Sprintf("decision provider %s validated", mp.Spec.EffectiveModel())

	default:
		return false, fmt.Sprintf("unsupported spec.protocol %q", mp.Spec.Protocol)
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelProviderReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentorcav1alpha1.ModelProvider{}).
		Named("modelprovider").
		Complete(r)
}
