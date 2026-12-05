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

package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
)

type checkpointPayload struct {
	ID                 string `json:"id,omitempty"`
	RunID              string `json:"runId"`
	SessionID          string `json:"sessionId,omitempty"`
	ParentCheckpointID string `json:"parentCheckpointId,omitempty"`
	Version            int64  `json:"version,omitempty"`
	MessagesZstd       []byte `json:"messagesZstd"`
	SummaryText        string `json:"summaryText,omitempty"`
	ContextTokens      int64  `json:"contextTokens,omitempty"`
}

type recordSpendRequest struct {
	SessionID        string  `json:"sessionId,omitempty"`
	CostUSD          float64 `json:"costUSD"`
	PromptTokens     int64   `json:"promptTokens,omitempty"`
	CompletionTokens int64   `json:"completionTokens,omitempty"`
	Provider         string  `json:"provider,omitempty"`
	Model            string  `json:"model,omitempty"`
	IdempotencyKey   string  `json:"idempotencyKey,omitempty"`
	MaxBudgetUSD     float64 `json:"maxBudgetUSD,omitempty"`
}

type spendTotalsResponse struct {
	RunID            string  `json:"runId"`
	TotalCostUSD     float64 `json:"totalCostUSD"`
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
}

// executionScopeForRun resolves the PostgreSQL scope for an internal-API call
// targeting runID. If the run belongs to a tenant in ExecutionStore, it narrows
// the call to that tenant; otherwise it uses platform scope (for unlabelled runs).
func (s *Server) executionScopeForRun(ctx context.Context, runID string) context.Context {
	pctx := postgresql.WithPlatform(ctx)
	if r, err := s.execStore.GetRun(pctx, runID); err == nil && r.TenantID != "" {
		return postgresql.WithTenant(ctx, r.TenantID)
	}
	return pctx
}

// saveExecutionCheckpoint handles POST /agentrun/{namespace}/{name}/checkpoint.
func (s *Server) saveExecutionCheckpoint(w http.ResponseWriter, r *http.Request, caller, namespace, name string) {
	if s.execStore == nil {
		http.Error(w, "execution store not configured", http.StatusServiceUnavailable)
		return
	}
	if !callerInNamespace(caller, namespace) {
		http.Error(w, "forbidden: caller outside run namespace", http.StatusForbidden)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	var req checkpointPayload
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON: %v", err), http.StatusBadRequest)
		return
	}
	if req.RunID == "" {
		req.RunID = name
	}

	pctx := s.executionScopeForRun(r.Context(), req.RunID)
	saved, err := s.execStore.SaveCheckpoint(pctx, execution.Checkpoint{
		ID:                 req.ID,
		RunID:              req.RunID,
		SessionID:          req.SessionID,
		ParentCheckpointID: req.ParentCheckpointID,
		Version:            req.Version,
		MessagesZstd:       req.MessagesZstd,
		SummaryText:        req.SummaryText,
		ContextTokens:      req.ContextTokens,
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("saving checkpoint: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(checkpointPayload{
		ID:                 saved.ID,
		RunID:              saved.RunID,
		SessionID:          saved.SessionID,
		ParentCheckpointID: saved.ParentCheckpointID,
		Version:            saved.Version,
		MessagesZstd:       saved.MessagesZstd,
		SummaryText:        saved.SummaryText,
		ContextTokens:      saved.ContextTokens,
	})
}

// loadExecutionCheckpoint handles GET /agentrun/{namespace}/{name}/checkpoint.
func (s *Server) loadExecutionCheckpoint(w http.ResponseWriter, r *http.Request, caller, namespace, name string) {
	if s.execStore == nil {
		http.Error(w, "execution store not configured", http.StatusServiceUnavailable)
		return
	}
	if !callerInNamespace(caller, namespace) {
		http.Error(w, "forbidden: caller outside run namespace", http.StatusForbidden)
		return
	}

	pctx := s.executionScopeForRun(r.Context(), name)
	var (
		cp  *execution.Checkpoint
		err error
	)
	if cpID := r.URL.Query().Get("checkpointId"); cpID != "" {
		cp, err = s.execStore.LoadCheckpointByID(pctx, cpID)
	} else {
		lookupKey := r.URL.Query().Get("sessionId")
		if lookupKey == "" {
			lookupKey = name
		}
		cp, err = s.execStore.LoadLatestCheckpoint(pctx, lookupKey)
	}
	if err != nil {
		if errors.Is(err, execution.ErrNotFound) {
			http.Error(w, "checkpoint not found", http.StatusNotFound)
			return
		}
		http.Error(w, fmt.Sprintf("loading checkpoint: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(checkpointPayload{
		ID:                 cp.ID,
		RunID:              cp.RunID,
		SessionID:          cp.SessionID,
		ParentCheckpointID: cp.ParentCheckpointID,
		Version:            cp.Version,
		MessagesZstd:       cp.MessagesZstd,
		SummaryText:        cp.SummaryText,
		ContextTokens:      cp.ContextTokens,
	})
}

// recordExecutionSpend handles POST /agentrun/{namespace}/{name}/spend.
func (s *Server) recordExecutionSpend(w http.ResponseWriter, r *http.Request, caller, namespace, name string) {
	if s.execStore == nil {
		http.Error(w, "execution store not configured", http.StatusServiceUnavailable)
		return
	}
	if !callerInNamespace(caller, namespace) {
		http.Error(w, "forbidden: caller outside run namespace", http.StatusForbidden)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	var req recordSpendRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON: %v", err), http.StatusBadRequest)
		return
	}

	pctx := s.executionScopeForRun(r.Context(), name)
	totals, err := s.execStore.RecordSpend(pctx, execution.SpendDelta{
		RunID:            name,
		SessionID:        req.SessionID,
		CostUSD:          req.CostUSD,
		PromptTokens:     req.PromptTokens,
		CompletionTokens: req.CompletionTokens,
		Provider:         req.Provider,
		Model:            req.Model,
		IdempotencyKey:   req.IdempotencyKey,
	}, req.MaxBudgetUSD)
	if err != nil {
		if errors.Is(err, execution.ErrBudgetExceeded) {
			http.Error(w, "spend budget exceeded", http.StatusPaymentRequired)
			return
		}
		http.Error(w, fmt.Sprintf("recording spend: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(spendTotalsResponse{
		RunID:            totals.RunID,
		TotalCostUSD:     totals.TotalCostUSD,
		PromptTokens:     totals.PromptTokens,
		CompletionTokens: totals.CompletionTokens,
	})
}

// getExecutionSpend handles GET /agentrun/{namespace}/{name}/spend.
func (s *Server) getExecutionSpend(w http.ResponseWriter, r *http.Request, caller, namespace, name string) {
	if s.execStore == nil {
		http.Error(w, "execution store not configured", http.StatusServiceUnavailable)
		return
	}
	if !callerInNamespace(caller, namespace) {
		http.Error(w, "forbidden: caller outside run namespace", http.StatusForbidden)
		return
	}

	pctx := s.executionScopeForRun(r.Context(), name)
	sessionID := r.URL.Query().Get("sessionId")
	var (
		totals *execution.SpendTotals
		err    error
	)
	if sessionID != "" {
		totals, err = s.execStore.GetSessionSpend(pctx, sessionID)
	} else {
		totals, err = s.execStore.GetSpend(pctx, name)
	}
	if err != nil {
		if errors.Is(err, execution.ErrNotFound) {
			w.Header().Set("Content-Type", "application/json")
			resp := spendTotalsResponse{}
			if sessionID == "" {
				resp.RunID = name
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		http.Error(w, fmt.Sprintf("loading spend: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(spendTotalsResponse{
		RunID:            totals.RunID,
		TotalCostUSD:     totals.TotalCostUSD,
		PromptTokens:     totals.PromptTokens,
		CompletionTokens: totals.CompletionTokens,
	})
}
