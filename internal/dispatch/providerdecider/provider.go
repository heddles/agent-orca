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

// Package providerdecider calls decision-protocol ModelProviders (such as
// System One-style endpoints) directly from the operator, enforcing tenancy
// and reading credentials only from the provider's own namespace.
package providerdecider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/decision"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// ErrProvider is wrapped by every error about naming, resolving, or reading a
// decision ModelProvider.
var ErrProvider = errors.New("the decision ModelProvider cannot be used")

// ResolvedProvider holds the resolved configuration and in-memory API key of a
// protocol: decisions ModelProvider.
type ResolvedProvider struct {
	Name               string
	Namespace          string
	Model              string
	BaseURL            string
	HealthPath         string
	WireFormat         string
	APIKey             string
	Capabilities       []string
	ContextWindow      int
	CostPerInputToken  float64
	CostPerOutputToken float64
}

// PriceUSD prices a token count using the provider's configured per-token rates.
func (p ResolvedProvider) PriceUSD(inputTokens, outputTokens int) float64 {
	return float64(inputTokens)*p.CostPerInputToken + float64(outputTokens)*p.CostPerOutputToken
}

// SupportsModality reports whether the provider declares support for modality.
func (p ResolvedProvider) SupportsModality(m decision.Modality) bool {
	if slices.Contains(p.Capabilities, string(m)) {
		return true
	}
	if m != decision.ModalityText {
		return false
	}
	for _, c := range p.Capabilities {
		if c == agentorcav1alpha1.CapabilityText || c == agentorcav1alpha1.CapabilityImage || c == agentorcav1alpha1.CapabilityAudio {
			return false
		}
	}
	return true
}

// FromModelProvider builds a ResolvedProvider from a ModelProvider CR and its
// in-memory API key.
func FromModelProvider(mp *agentorcav1alpha1.ModelProvider, apiKey string) ResolvedProvider {
	perMillion := func(s string) float64 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || v < 0 {
			return 0
		}
		return v / 1e6
	}
	return ResolvedProvider{
		Name:               mp.Name,
		Namespace:          mp.Namespace,
		Model:              mp.Spec.EffectiveModel(),
		BaseURL:            mp.Spec.BaseURL,
		HealthPath:         mp.Spec.HealthPath,
		WireFormat:         mp.Spec.EffectiveWireFormat(),
		APIKey:             apiKey,
		Capabilities:       slices.Clone(mp.Spec.Capabilities),
		ContextWindow:      mp.Spec.Constraints.ContextWindow,
		CostPerInputToken:  perMillion(mp.Spec.Constraints.CostPerMillionInputTokens),
		CostPerOutputToken: perMillion(mp.Spec.Constraints.CostPerMillionOutputTokens),
	}
}

// Resolver finds a protocol: decisions ModelProvider that a caller may use.
type Resolver interface {
	Resolve(ctx context.Context, caller tenancy.Caller, namespace, ref string) (ResolvedProvider, error)
}

// KubeResolver resolves a decision ModelProvider and its Secret from Kubernetes.
type KubeResolver struct {
	Reader client.Reader
}

// Resolve finds the ModelProvider named ref in namespace or the platform catalog,
// verifies tenancy access and protocol: decisions, and reads the API key Secret
// from the provider's own namespace.
func (r KubeResolver) Resolve(ctx context.Context, caller tenancy.Caller, namespace, ref string) (ResolvedProvider, error) {
	mp, err := r.find(ctx, caller, namespace, ref)
	if err != nil {
		return ResolvedProvider{}, err
	}
	if mp.Spec.EffectiveProtocol() != agentorcav1alpha1.ModelProviderProtocolDecisions {
		return ResolvedProvider{}, fmt.Errorf("%w: ModelProvider %q uses protocol %q, not %q",
			ErrProvider, ref, mp.Spec.EffectiveProtocol(), agentorcav1alpha1.ModelProviderProtocolDecisions)
	}
	if mp.Spec.BaseURL == "" {
		return ResolvedProvider{}, fmt.Errorf("%w: ModelProvider %q has no spec.baseURL", ErrProvider, ref)
	}
	if mp.Spec.EffectiveModel() == "" {
		return ResolvedProvider{}, fmt.Errorf("%w: ModelProvider %q has no spec.model", ErrProvider, ref)
	}
	key, err := ReadSecretKey(ctx, r.Reader, mp.Namespace, mp.Spec.CredentialsRef, ref)
	if err != nil {
		return ResolvedProvider{}, err
	}
	return FromModelProvider(mp, key), nil
}

// ReadSecretKey reads the API key from secretRef in providerNamespace only.
func ReadSecretKey(ctx context.Context, reader client.Reader, providerNamespace string, secretRef agentorcav1alpha1.SecretKeyRef, providerName string) (string, error) {
	if secretRef.Name == "" || secretRef.Key == "" {
		return "", fmt.Errorf("%w: ModelProvider %q has incomplete spec.credentialsRef", ErrProvider, providerName)
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: providerNamespace, Name: secretRef.Name}, &secret); err != nil {
		if k8serrors.IsNotFound(err) {
			return "", fmt.Errorf("%w: the credentials Secret %q of provider %q does not exist", ErrProvider, secretRef.Name, providerName)
		}
		return "", err
	}
	rawKey, exists := secret.Data[secretRef.Key]
	if !exists {
		return "", fmt.Errorf("%w: the credentials Secret %q has no key %q", ErrProvider, secretRef.Name, secretRef.Key)
	}
	return string(rawKey), nil
}

func (r KubeResolver) find(ctx context.Context, caller tenancy.Caller, namespace, ref string) (*agentorcav1alpha1.ModelProvider, error) {
	namespaces := append([]string{namespace}, tenancy.PlatformNamespaces()...)
	for _, ns := range namespaces {
		if ns == "" {
			continue
		}
		var mp agentorcav1alpha1.ModelProvider
		err := r.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref}, &mp)
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if tenancy.CheckAccess(caller, &mp, "ModelProvider") == tenancy.AccessNone {
			continue
		}
		return &mp, nil
	}
	return nil, fmt.Errorf("%w: ModelProvider %q does not exist in namespace %s or the platform catalog", ErrProvider, ref, namespace)
}
