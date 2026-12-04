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

package state

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
)

// DurableStateViaOperatorEnv enables routing durable checkpoint and spend
// persistence from model-router through the operator Internal API (:8082) into
// PostgreSQL, restricting Redis strictly to ephemeral token streams and cancel.
const DurableStateViaOperatorEnv = "AGENTORCA_DURABLE_STATE_VIA_OPERATOR"

// OperatorDurableConfig configures OperatorDurableStore.
type OperatorDurableConfig struct {
	OperatorAPIURL string
	SATokenFile    string
	Namespace      string
	RunName        string
	SessionID      string
	MaxBudgetUSD   float64
	HTTPClient     *http.Client
}

// OperatorDurableStore wraps an ephemeral Store (e.g., Redis for TailTokens and
// cancel pub/sub) while persisting durable conversation checkpoints and spend
// totals to PostgreSQL via the operator Internal API (:8082).
type OperatorDurableStore struct {
	Store
	cfg        OperatorDurableConfig
	client     *http.Client
	instanceID string
	mu         sync.Mutex
	lastSpend  float64
	spendSeq   int64
}

var _ Store = (*OperatorDurableStore)(nil)

// NewOperatorDurableStore returns a Store whose durable checkpoint and spend
// operations go to the operator Internal API (:8082 -> PostgreSQL), while
// ephemeral token streaming and cancellation delegate to ephemeral.
func NewOperatorDurableStore(ephemeral Store, cfg OperatorDurableConfig) *OperatorDurableStore {
	if ephemeral == nil {
		ephemeral = &nopStore{}
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	cfg.OperatorAPIURL = strings.TrimRight(cfg.OperatorAPIURL, "/")
	return &OperatorDurableStore{
		Store:      ephemeral,
		cfg:        cfg,
		client:     hc,
		instanceID: uuid.NewString(),
	}
}

func (o *OperatorDurableStore) bearerToken() (string, error) {
	if o.cfg.SATokenFile == "" {
		return "", nil
	}
	raw, err := os.ReadFile(o.cfg.SATokenFile)
	if err != nil {
		return "", fmt.Errorf("reading SA token: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// runIDFromKey extracts the run name from a state key like "agentorca/runs/<run>/state"
// (or tenant-prefixed "t:<tid>:agentorca/runs/<run>/state"), falling back to cfg.RunName.
func (o *OperatorDurableStore) runIDFromKey(key string) string {
	if idx := strings.Index(key, "agentorca/runs/"); idx >= 0 {
		rest := key[idx+len("agentorca/runs/"):]
		if slash := strings.Index(rest, "/"); slash > 0 {
			return rest[:slash]
		}
		if rest != "" {
			return rest
		}
	}
	return o.cfg.RunName
}

func (o *OperatorDurableStore) SaveMessages(ctx context.Context, key string, messages []json.RawMessage, _ time.Duration) error {
	raw, err := json.Marshal(messages)
	if err != nil {
		return fmt.Errorf("marshalling messages: %w", err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		return fmt.Errorf("creating zstd encoder: %w", err)
	}
	compressed := enc.EncodeAll(raw, make([]byte, 0, len(raw)/2))
	_ = enc.Close()

	runID := o.runIDFromKey(key)
	payload, err := json.Marshal(map[string]any{
		"runId":        runID,
		"sessionId":    o.cfg.SessionID,
		"messagesZstd": compressed,
	})
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/agentrun/%s/%s/checkpoint", o.cfg.OperatorAPIURL, o.cfg.Namespace, runID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok, err := o.bearerToken(); err == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return fmt.Errorf("posting checkpoint to operator: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("operator checkpoint save failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (o *OperatorDurableStore) LoadMessages(ctx context.Context, key string) ([]json.RawMessage, error) {
	runID := o.runIDFromKey(key)
	url := fmt.Sprintf("%s/agentrun/%s/%s/checkpoint", o.cfg.OperatorAPIURL, o.cfg.Namespace, runID)
	if o.cfg.SessionID != "" && runID == o.cfg.RunName {
		url += "?sessionId=" + o.cfg.SessionID
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if tok, err := o.bearerToken(); err == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("loading checkpoint from operator: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("operator checkpoint load failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var cp struct {
		MessagesZstd []byte `json:"messagesZstd"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cp); err != nil {
		return nil, fmt.Errorf("decoding checkpoint response: %w", err)
	}
	if len(cp.MessagesZstd) == 0 {
		return nil, nil
	}

	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	decompressed, err := dec.DecodeAll(cp.MessagesZstd, nil)
	if err != nil {
		return nil, fmt.Errorf("decompressing checkpoint messages: %w", err)
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(decompressed, &messages); err != nil {
		return nil, fmt.Errorf("unmarshalling checkpoint messages: %w", err)
	}
	return messages, nil
}

func (o *OperatorDurableStore) SaveSpend(ctx context.Context, key string, usd float64, _ time.Duration) error {
	o.mu.Lock()
	delta := usd - o.lastSpend
	if delta <= 0 {
		o.mu.Unlock()
		return nil
	}
	o.spendSeq++
	seq := o.spendSeq
	o.mu.Unlock()

	runID := o.runIDFromKey(key)
	payload, err := json.Marshal(map[string]any{
		"sessionId":      o.cfg.SessionID,
		"costUSD":        delta,
		"idempotencyKey": fmt.Sprintf("%s:%s:%d", runID, o.instanceID, seq),
		"maxBudgetUSD":   o.cfg.MaxBudgetUSD,
	})
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/agentrun/%s/%s/spend", o.cfg.OperatorAPIURL, o.cfg.Namespace, runID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok, err := o.bearerToken(); err == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return fmt.Errorf("recording spend via operator: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusPaymentRequired {
		return fmt.Errorf("spend budget exceeded (HTTP 402)")
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("operator spend save failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	o.mu.Lock()
	if usd > o.lastSpend {
		o.lastSpend = usd
	}
	o.mu.Unlock()
	return nil
}

func (o *OperatorDurableStore) LoadSpend(ctx context.Context, key string) (float64, error) {
	runID := o.runIDFromKey(key)
	url := fmt.Sprintf("%s/agentrun/%s/%s/spend", o.cfg.OperatorAPIURL, o.cfg.Namespace, runID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	if tok, err := o.bearerToken(); err == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("loading spend from operator: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("operator spend load failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tot struct {
		TotalCostUSD float64 `json:"totalCostUSD"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tot); err != nil {
		return 0, err
	}
	o.mu.Lock()
	o.lastSpend = tot.TotalCostUSD
	o.mu.Unlock()
	return tot.TotalCostUSD, nil
}
