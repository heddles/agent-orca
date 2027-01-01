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

package v1alpha1

import (
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelProviderProtocol selects the API contract a ModelProvider speaks.
// +kubebuilder:validation:Enum=chat;decisions
type ModelProviderProtocol string

const (
	// ModelProviderProtocolChat is a chat-completions LLM endpoint (default).
	ModelProviderProtocolChat ModelProviderProtocol = "chat"
	// ModelProviderProtocolDecisions is a typed, probabilistic decision model endpoint
	// (such as a System One / Decisions API endpoint).
	ModelProviderProtocolDecisions ModelProviderProtocol = "decisions"
)

// Decision wire formats supported when spec.protocol is "decisions".
const (
	// WireFormatSystemOne is the System One / Decisions API wire format
	// (POST {model, state, questions} -> {answers | nouls/choices/scores, usage}).
	WireFormatSystemOne = "systemone"
)

// Canonical capability names for decision and multimodal providers.
const (
	CapabilityDecision = "decision"
	CapabilityText     = "text"
	CapabilityImage    = "image"
	CapabilityAudio    = "audio"
)

// ModelProviderSpec defines a connection to an LLM or decision model endpoint.
// +kubebuilder:validation:XValidation:rule="(has(self.protocol) && self.protocol != 'chat') || (has(self.litellmModel) && size(self.litellmModel) > 0)",message="spec.litellmModel is required when spec.protocol is chat"
// +kubebuilder:validation:XValidation:rule="!has(self.protocol) || self.protocol != 'decisions' || (has(self.baseURL) && size(self.baseURL) > 0)",message="spec.baseURL is required when spec.protocol is decisions"
// +kubebuilder:validation:XValidation:rule="!has(self.protocol) || self.protocol != 'decisions' || ((has(self.model) && size(self.model) > 0) || (has(self.litellmModel) && size(self.litellmModel) > 0))",message="spec.model (or spec.litellmModel) is required when spec.protocol is decisions"
// +kubebuilder:validation:XValidation:rule="!has(self.wireFormat) || (has(self.protocol) && self.protocol == 'decisions')",message="spec.wireFormat is only valid when spec.protocol is decisions"
type ModelProviderSpec struct {
	// Protocol selects the API contract this provider speaks: "chat" (default) for
	// chat-completions endpoints routed through LiteLLM, or "decisions" for typed
	// probabilistic decision models (System One-style endpoints).
	// +kubebuilder:default=chat
	// +optional
	Protocol ModelProviderProtocol `json:"protocol,omitempty"`

	// LiteLLMModel is the LiteLLM model identifier used to dispatch chat requests.
	// Required when protocol is "chat" (default).
	// Examples:
	//   "anthropic/claude-sonnet-4-6"
	//   "gemini/gemini-2.0-flash"
	//   "ollama/llama3.2"
	//   "bedrock/anthropic.claude-3-5-sonnet-20241022-v2:0"
	//   "openai/gpt-4o"
	// +optional
	LiteLLMModel string `json:"litellmModel,omitempty"`

	// Model is the provider-native model identifier sent on the wire.
	// For protocol: decisions, this is the model name sent to the decision endpoint
	// (such as "jev-latest" or "typesafe/jev-1.14"), falling back to LiteLLMModel
	// when omitted. For protocol: chat, when set it overrides the model field sent
	// to the upstream chat API verbatim (useful for custom baseURL servers expecting
	// a specific bare or vendor-prefixed model ID).
	// +optional
	Model string `json:"model,omitempty"`

	// WireFormat selects the wire adapter for a decisions provider. Defaults to
	// "systemone" when protocol is "decisions".
	// +kubebuilder:validation:Enum=systemone
	// +optional
	WireFormat string `json:"wireFormat,omitempty"`

	// BaseURL overrides the default API endpoint derived from the LiteLLM model prefix.
	// Required when protocol is "decisions". Use this for self-hosted models
	// (e.g. "http://ollama.default.svc:11434") or decision endpoints
	// (e.g. "https://api.typesafe.ai/v1/systemone" or "https://openrouter.ai/api/alpha/decisions").
	// +optional
	BaseURL string `json:"baseURL,omitempty"`

	// HealthPath is an optional HTTP path (e.g. "/healthz") probed with GET to check
	// readiness of a decisions provider instead of sending a minimal decision request.
	// +optional
	HealthPath string `json:"healthPath,omitempty"`

	// WorkspaceID is the Anthropic workspace the request is billed to. When set,
	// the model-router sends it as the "anthropic-workspace-id" header on every
	// Messages API call. Anthropic rejects requests (HTTP 400) from API keys that
	// are not scoped to a single workspace unless this header is present.
	// Only used for "anthropic/" models without a baseURL override.
	// +optional
	WorkspaceID string `json:"workspaceID,omitempty"`

	// CredentialsRef points to the Secret containing the provider API key.
	// For chat providers, the model-router sidecar mounts this secret directly.
	// For decisions providers, the operator reads this secret from the provider's own namespace.
	CredentialsRef SecretKeyRef `json:"credentialsRef"`

	// Capabilities tags this model's strengths and accepted input modalities.
	// Known values for chat: reasoning, code, vision, fast, long-context, cheap.
	// Known values for decisions: decision, text, image, audio.
	// +optional
	Capabilities []string `json:"capabilities,omitempty"`

	// Constraints describes the model's resource limits and pricing.
	// +optional
	Constraints ModelConstraints `json:"constraints,omitempty"`

	// LatencyProfile is a coarse latency classification used by the router.
	// +kubebuilder:validation:Enum=fast;medium;slow
	// +kubebuilder:default=medium
	// +optional
	LatencyProfile string `json:"latencyProfile,omitempty"`

	// QueryPrompt is an optional prefix prepended to query text before embedding.
	// Required by some open-source embedding models (e.g. nomic-embed-text via
	// Ollama) that need task-specific instructions to produce retrieval-quality
	// vectors. When set, this prefix is applied to _rag_search query embeddings.
	// Example: "search_query: "
	// +optional
	QueryPrompt string `json:"queryPrompt,omitempty"`

	// DocPrompt is an optional prefix prepended to document chunks before embedding.
	// Required by some open-source embedding models (e.g. nomic-embed-text via
	// Ollama) that need task-specific instructions to produce retrieval-quality
	// vectors. When set, this prefix is applied to _rag_ingest document embeddings.
	// Example: "search_document: "
	// +optional
	DocPrompt string `json:"docPrompt,omitempty"`
}

// ModelConstraints describes a model's capacity limits and pricing.
type ModelConstraints struct {
	// ContextWindow is the maximum number of tokens the model accepts.
	// +optional
	ContextWindow int `json:"contextWindow,omitempty"`

	// MaxOutputTokens is the maximum number of tokens the model can generate.
	// +optional
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`

	// MaxRequestTokens is the effective per-request token limit for this provider.
	// When set, the router will not route requests whose estimated token count
	// exceeds this value to this provider. Use this when the provider's account-level
	// rate limit (e.g. TPM) is lower than the model's ContextWindow.
	// 0 means no per-request limit (ContextWindow is used for sizing decisions).
	// +optional
	MaxRequestTokens int `json:"maxRequestTokens,omitempty"`

	// CostPerMillionInputTokens is the USD cost per million input tokens as a decimal string.
	// Example: "3.00" (i.e. $3 per million input tokens)
	// +optional
	CostPerMillionInputTokens string `json:"costPerMillionInputTokens,omitempty"`

	// CostPerMillionOutputTokens is the USD cost per million output tokens as a decimal string.
	// Example: "15.00" (i.e. $15 per million output tokens)
	// +optional
	CostPerMillionOutputTokens string `json:"costPerMillionOutputTokens,omitempty"`

	// RPM is the account-level requests-per-minute budget for this provider's
	// API key. Embedding calls are paced to stay under it. When unset, the
	// operator applies built-in conservative presets keyed by the provider
	// endpoint (e.g. Google AI Studio free tier, OpenAI tier 1).
	// +optional
	RPM int `json:"rpm,omitempty"`

	// TPM is the account-level tokens-per-minute budget for this provider's
	// API key. Embedding batches are sized and paced to stay under it. When
	// unset, the operator applies built-in conservative presets keyed by the
	// provider endpoint.
	// +optional
	TPM int `json:"tpm,omitempty"`
}

// ModelProviderStatus defines the observed state of a ModelProvider.
type ModelProviderStatus struct {
	// Ready indicates the provider endpoint is reachable and credentials are valid.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// Message contains a human-readable status message.
	// +optional
	Message string `json:"message,omitempty"`

	// LastChecked is the last time the provider was health-checked.
	// +optional
	LastChecked *metav1.Time `json:"lastChecked,omitempty"`

	// Conditions holds standard Kubernetes conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EffectiveProtocol returns the provider's protocol, defaulting to chat.
func (s ModelProviderSpec) EffectiveProtocol() ModelProviderProtocol {
	if s.Protocol == "" {
		return ModelProviderProtocolChat
	}
	return s.Protocol
}

// EffectiveModel returns the model identifier sent to the provider.
// For non-chat providers, spec.model takes precedence over spec.litellmModel.
func (s ModelProviderSpec) EffectiveModel() string {
	if m := strings.TrimSpace(s.Model); m != "" {
		return m
	}
	return strings.TrimSpace(s.LiteLLMModel)
}

// EffectiveWireFormat returns the wire format for a decisions provider,
// defaulting to systemone.
func (s ModelProviderSpec) EffectiveWireFormat() string {
	if s.WireFormat != "" {
		return s.WireFormat
	}
	if s.EffectiveProtocol() == ModelProviderProtocolDecisions {
		return WireFormatSystemOne
	}
	return ""
}

// SupportsModality reports whether the provider declares support for modality
// ("text", "image", "audio"). For "text", when no explicit input modality
// capability is listed on the provider, text is accepted by default; "image"
// and "audio" are strictly opt-in and require explicit declaration.
func (s ModelProviderSpec) SupportsModality(modality string) bool {
	if slices.Contains(s.Capabilities, modality) {
		return true
	}
	if modality != CapabilityText {
		return false
	}
	// If no explicit modality capability is declared, text is supported by default.
	for _, c := range s.Capabilities {
		if c == CapabilityText || c == CapabilityImage || c == CapabilityAudio {
			return false
		}
	}
	return true
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Protocol",type=string,JSONPath=`.spec.protocol`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.litellmModel`
// +kubebuilder:printcolumn:name="Ready",type=boolean,JSONPath=`.status.ready`
// +kubebuilder:printcolumn:name="Latency",type=string,JSONPath=`.spec.latencyProfile`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ModelProvider registers an LLM endpoint for use by agents.
type ModelProvider struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelProviderSpec   `json:"spec,omitempty"`
	Status ModelProviderStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ModelProviderList contains a list of ModelProvider.
type ModelProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelProvider `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ModelProvider{}, &ModelProviderList{})
}
