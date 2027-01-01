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
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProviderConfigWireModel(t *testing.T) {
	tests := []struct {
		name     string
		provider ProviderConfig
		want     string
	}{
		{
			name:     "default baseURL strips openai prefix",
			provider: ProviderConfig{LiteLLMModel: "openai/gpt-4o"},
			want:     "gpt-4o",
		},
		{
			name:     "default baseURL strips gemini prefix",
			provider: ProviderConfig{LiteLLMModel: "gemini/gemini-2.0-flash"},
			want:     "gemini-2.0-flash",
		},
		{
			name:     "default baseURL strips anthropic prefix",
			provider: ProviderConfig{LiteLLMModel: "anthropic/claude-sonnet-4-6"},
			want:     "claude-sonnet-4-6",
		},
		{
			name:     "custom baseURL strips synthetic openai prefix for bare model backend",
			provider: ProviderConfig{LiteLLMModel: "openai/glm-5-3-flash", BaseURL: "http://maple-proxy:8080/v1"},
			want:     "glm-5-3-flash",
		},
		{
			name:     "custom baseURL strips leading openai prefix from nested vendor model",
			provider: ProviderConfig{LiteLLMModel: "openai/z-ai/glm-5.3-flash", BaseURL: "https://openrouter.ai/api/v1"},
			want:     "z-ai/glm-5.3-flash",
		},
		{
			name:     "custom baseURL preserves non-openai vendor prefix z-ai",
			provider: ProviderConfig{LiteLLMModel: "z-ai/glm-5.3-flash", BaseURL: "https://openrouter.ai/api/v1"},
			want:     "z-ai/glm-5.3-flash",
		},
		{
			name:     "custom baseURL preserves non-openai vendor prefix minimax",
			provider: ProviderConfig{LiteLLMModel: "minimax/minimax-m4", BaseURL: "https://openrouter.ai/api/v1"},
			want:     "minimax/minimax-m4",
		},
		{
			name:     "custom baseURL preserves non-openai vendor prefix anthropic",
			provider: ProviderConfig{LiteLLMModel: "anthropic/claude-sonnet-4-6", BaseURL: "https://openrouter.ai/api/v1"},
			want:     "anthropic/claude-sonnet-4-6",
		},
		{
			name:     "explicit spec.model override wins on custom baseURL with bare ID",
			provider: ProviderConfig{LiteLLMModel: "custom/glm-5-3-flash", Model: "glm-5-3-flash", BaseURL: "http://maple-proxy:8080/v1"},
			want:     "glm-5-3-flash",
		},
		{
			name:     "explicit spec.model override wins on custom baseURL with openai-prefixed ID",
			provider: ProviderConfig{LiteLLMModel: "openai/gpt-4o", Model: "openai/gpt-4o", BaseURL: "https://openrouter.ai/api/v1"},
			want:     "openai/gpt-4o",
		},
		{
			name:     "explicit spec.model trims whitespace and wins on default baseURL",
			provider: ProviderConfig{LiteLLMModel: "openai/gpt-4o", Model: "  gpt-4o-2024-11-20  "},
			want:     "gpt-4o-2024-11-20",
		},
		{
			name:     "custom baseURL leaves bare litellmModel unchanged",
			provider: ProviderConfig{LiteLLMModel: "glm-5-3-flash", BaseURL: "http://maple-proxy:8080/v1"},
			want:     "glm-5-3-flash",
		},
		{
			name:     "custom baseURL does not produce empty string for trailing-slash openai prefix",
			provider: ProviderConfig{LiteLLMModel: "openai/", BaseURL: "http://maple-proxy:8080/v1"},
			want:     "openai/",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.provider.wireModel(); got != tc.want {
				t.Errorf("wireModel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestForwardToProvider_WireModel_NonStreamingAndStreaming(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyFile, []byte("test-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		litellmModel string
		model        string
		wantModel    string
	}{
		{
			name:         "openai prefix stripped on custom baseURL",
			litellmModel: "openai/glm-5-3-flash",
			wantModel:    "glm-5-3-flash",
		},
		{
			name:         "non-openai vendor prefix preserved on custom baseURL",
			litellmModel: "z-ai/glm-5.3-flash",
			wantModel:    "z-ai/glm-5.3-flash",
		},
		{
			name:         "explicit spec.model override sent verbatim on custom baseURL",
			litellmModel: "vendor/glm-5-3-flash",
			model:        "glm-5-3-flash",
			wantModel:    "glm-5-3-flash",
		},
		{
			name:         "explicit spec.model override preserves openai prefix when requested",
			litellmModel: "openai/gpt-4o",
			model:        "openai/gpt-4o",
			wantModel:    "openai/gpt-4o",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotModels []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Model  string `json:"model"`
					Stream bool   `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				gotModels = append(gotModels, req.Model)
				if req.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			}))
			defer srv.Close()

			provider := ProviderConfig{
				Name:         "test-provider",
				LiteLLMModel: tc.litellmModel,
				Model:        tc.model,
				BaseURL:      srv.URL + "/v1",
				APIKeyFile:   keyFile,
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := &Router{
				cfg:       &Config{Providers: []ProviderConfig{provider}, LLMRequestTimeout: 5 * time.Second},
				cancelCtx: ctx,
			}
			chatReq := ChatCompletionRequest{
				Model:    "agent-requested-model",
				Messages: []Message{{Role: "user", Content: "hi"}},
			}

			if _, err := r.forwardToProviderWithin(ctx, &provider, chatReq, 5*time.Second); err != nil {
				t.Fatalf("forwardToProviderWithin failed: %v", err)
			}

			resp, err := r.forwardToProviderStream(ctx, &provider, chatReq)
			if err != nil {
				t.Fatalf("forwardToProviderStream failed: %v", err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if len(gotModels) != 2 {
				t.Fatalf("captured %d requests (%v), want 2", len(gotModels), gotModels)
			}
			if gotModels[0] != tc.wantModel {
				t.Errorf("non-streaming wire model = %q, want %q", gotModels[0], tc.wantModel)
			}
			if gotModels[1] != tc.wantModel {
				t.Errorf("streaming wire model = %q, want %q", gotModels[1], tc.wantModel)
			}
		})
	}
}
