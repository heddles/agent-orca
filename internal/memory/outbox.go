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

package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	// OutboxScope is the shared KV scope used to queue failed Hindsight retain
	// calls across model-router pods and the operator for background retry.
	OutboxScope = "hindsight-outbox"

	// DefaultOutboxMaxAttempts caps retry attempts before dead-lettering.
	DefaultOutboxMaxAttempts = 8
	// DefaultOutboxBaseBackoff is the initial retry delay after a retain fails.
	DefaultOutboxBaseBackoff = 30 * time.Second
	// DefaultOutboxMaxBackoff caps exponential retry backoff.
	DefaultOutboxMaxBackoff = 15 * time.Minute
	// DefaultOutboxEntryTTL bounds how long a queued retain stays in Redis.
	DefaultOutboxEntryTTL = 24 * time.Hour
	// DefaultOutboxMaxEntries bounds total queued entries so a prolonged outage
	// cannot grow shared Redis memory unboundedly.
	DefaultOutboxMaxEntries = 500
	// DefaultOutboxDrainInterval is how often the background drainer wakes.
	DefaultOutboxDrainInterval = 30 * time.Second

	// OutboxEvent* label values reported via OutboxConfig.OnEvent.
	OutboxEventEnqueued    = "enqueued"
	OutboxEventDelivered   = "delivered"
	OutboxEventRetryFailed = "retry_failed"
	OutboxEventDropped     = "dropped"
	OutboxEventFull        = "full"
)

// OutboxStore is the minimal KV subset of internal/state.Store required by the
// Hindsight retry outbox.
type OutboxStore interface {
	SaveKV(ctx context.Context, scope, key string, value []byte, ttl time.Duration) error
	LoadKV(ctx context.Context, scope, key string) ([]byte, error)
	DeleteKV(ctx context.Context, scope, key string) error
	ListKV(ctx context.Context, scope string) ([]string, error)
}

// OutboxEntry is a serialized failed retain queued for asynchronous retry.
// Credentials (APIKey) are intentionally never persisted in the store.
type OutboxEntry struct {
	Key         string        `json:"key"`
	URL         string        `json:"url"`
	Request     RetainRequest `json:"request"`
	Attempts    int           `json:"attempts"`
	MaxAttempts int           `json:"maxAttempts"`
	NextRetryAt time.Time     `json:"nextRetryAt"`
	EnqueuedAt  time.Time     `json:"enqueuedAt"`
	LastError   string        `json:"lastError,omitempty"`
}

// OutboxConfig configures a Hindsight retry Outbox.
type OutboxConfig struct {
	DefaultURL      string
	APIKey          string
	MaxAttempts     int
	BaseBackoff     time.Duration
	MaxBackoff      time.Duration
	EntryTTL        time.Duration
	MaxEntries      int
	MaxContentBytes int
	Now             func() time.Time
	// OnEvent is an optional hook called on enqueued/delivered/retry_failed/dropped/full.
	OnEvent func(event string)
	// OnDepth is an optional hook called after each DrainOnce with remaining queue depth.
	OnDepth func(depth int)
}

// OutboxDrainStats summarizes one DrainOnce sweep.
type OutboxDrainStats struct {
	Scanned     int
	Due         int
	Delivered   int
	RetryFailed int
	Dropped     int
	Remaining   int
}

// Outbox durably queues failed Hindsight retain requests in an OutboxStore
// (Redis) and replays them with exponential backoff so transient hindsight-api
// or MLX outages do not silently drop digests or boundary memories.
type Outbox struct {
	store OutboxStore
	cfg   OutboxConfig
}

// NewOutbox returns a Hindsight retry outbox backed by store. Returns nil if
// store is nil.
func NewOutbox(store OutboxStore, cfg OutboxConfig) *Outbox {
	if store == nil {
		return nil
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultOutboxMaxAttempts
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = DefaultOutboxBaseBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = DefaultOutboxMaxBackoff
	}
	if cfg.EntryTTL <= 0 {
		cfg.EntryTTL = DefaultOutboxEntryTTL
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = DefaultOutboxMaxEntries
	}
	if cfg.MaxContentBytes <= 0 {
		cfg.MaxContentBytes = DefaultMaxContentBytes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Outbox{store: store, cfg: cfg}
}

// OutboxKey derives a deterministic, URL- and Redis-safe key for (bankID, docID)
// so re-enqueueing the same document upserts the existing entry without duplicates.
func OutboxKey(bankID, docID string) string {
	sum := sha256.Sum256([]byte(bankID + "\x00" + docID))
	return hex.EncodeToString(sum[:16])
}

func (o *Outbox) emit(event string) {
	if o.cfg.OnEvent != nil {
		o.cfg.OnEvent(event)
	}
}

func (o *Outbox) backoffForAttempt(attempt int) time.Duration {
	if attempt <= 1 {
		return o.cfg.BaseBackoff
	}
	delay := o.cfg.BaseBackoff
	for i := 1; i < attempt; i++ {
		if delay >= o.cfg.MaxBackoff/2 {
			return o.cfg.MaxBackoff
		}
		delay *= 2
	}
	if delay > o.cfg.MaxBackoff {
		return o.cfg.MaxBackoff
	}
	return delay
}

// Enqueue persists a failed RetainRequest for background retry. Returns (true, nil)
// if queued, (false, nil) if dropped because the queue is at MaxEntries capacity.
func (o *Outbox) Enqueue(ctx context.Context, url string, req RetainRequest, cause error) (bool, error) {
	if o == nil || o.store == nil {
		return false, errors.New("hindsight outbox is not configured")
	}
	if url == "" {
		url = o.cfg.DefaultURL
	}
	if url == "" {
		return false, errors.New("hindsight outbox entry missing URL")
	}
	if !ValidBankID(req.BankID) {
		return false, errors.New("hindsight outbox entry has invalid bankID")
	}
	if req.DocumentID == "" {
		req.DocumentID = DocumentID(req.RunName, req.Boundary, req.Seq)
	}
	req.Content = TruncateUTF8(req.Content, o.cfg.MaxContentBytes)

	key := OutboxKey(req.BankID, req.DocumentID)

	// Enforce bounded capacity for new keys (updates to existing keys always succeed).
	keys, err := o.store.ListKV(ctx, OutboxScope)
	if err == nil && len(keys) >= o.cfg.MaxEntries && !slices.Contains(keys, key) {
		o.emit(OutboxEventFull)
		return false, nil
	}

	now := o.cfg.Now().UTC()
	lastErr := ""
	if cause != nil {
		lastErr = TruncateUTF8(cause.Error(), 256)
	}
	entry := OutboxEntry{
		Key:         key,
		URL:         url,
		Request:     req,
		Attempts:    1,
		MaxAttempts: o.cfg.MaxAttempts,
		NextRetryAt: now.Add(o.backoffForAttempt(1)),
		EnqueuedAt:  now,
		LastError:   lastErr,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return false, fmt.Errorf("marshaling hindsight outbox entry: %w", err)
	}
	if err := o.store.SaveKV(ctx, OutboxScope, key, data, o.cfg.EntryTTL); err != nil {
		return false, fmt.Errorf("saving hindsight outbox entry: %w", err)
	}
	o.emit(OutboxEventEnqueued)
	return true, nil
}

// DrainOnce scans queued entries and replays every entry whose NextRetryAt has
// elapsed. Successful entries are deleted; failed entries are re-saved with
// exponential backoff until MaxAttempts is reached, at which point they are
// dropped to prevent infinite retry loops.
func (o *Outbox) DrainOnce(ctx context.Context) OutboxDrainStats {
	var stats OutboxDrainStats
	if o == nil || o.store == nil {
		return stats
	}
	keys, err := o.store.ListKV(ctx, OutboxScope)
	if err != nil {
		return stats
	}
	stats.Scanned = len(keys)
	now := o.cfg.Now().UTC()

	for _, key := range keys {
		if ctx.Err() != nil {
			break
		}
		raw, err := o.store.LoadKV(ctx, OutboxScope, key)
		if err != nil || len(raw) == 0 {
			continue
		}
		var entry OutboxEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			_ = o.store.DeleteKV(ctx, OutboxScope, key)
			stats.Dropped++
			o.emit(OutboxEventDropped)
			continue
		}
		if entry.NextRetryAt.After(now) {
			stats.Remaining++
			continue
		}
		stats.Due++

		targetURL := entry.URL
		if targetURL == "" {
			targetURL = o.cfg.DefaultURL
		}
		if targetURL == "" {
			_ = o.store.DeleteKV(ctx, OutboxScope, key)
			stats.Dropped++
			o.emit(OutboxEventDropped)
			continue
		}

		cl := NewClient(ClientConfig{
			URL:             targetURL,
			APIKey:          o.cfg.APIKey,
			MaxContentBytes: o.cfg.MaxContentBytes,
		})
		_, _, _ = cl.EnsureBank(ctx, entry.Request.BankID)
		_, _, _, retainErr := cl.Retain(ctx, entry.Request)
		if retainErr == nil {
			_ = o.store.DeleteKV(ctx, OutboxScope, key)
			stats.Delivered++
			o.emit(OutboxEventDelivered)
			continue
		}

		entry.Attempts++
		entry.LastError = TruncateUTF8(retainErr.Error(), 256)
		maxAttempts := entry.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = o.cfg.MaxAttempts
		}
		if entry.Attempts >= maxAttempts {
			_ = o.store.DeleteKV(ctx, OutboxScope, key)
			stats.Dropped++
			o.emit(OutboxEventDropped)
			continue
		}

		entry.NextRetryAt = now.Add(o.backoffForAttempt(entry.Attempts))
		if updated, mErr := json.Marshal(entry); mErr == nil {
			_ = o.store.SaveKV(ctx, OutboxScope, key, updated, o.cfg.EntryTTL)
		}
		stats.RetryFailed++
		stats.Remaining++
		o.emit(OutboxEventRetryFailed)
	}

	if o.cfg.OnDepth != nil {
		o.cfg.OnDepth(stats.Remaining)
	}
	return stats
}

// Run drains the outbox periodically until ctx is cancelled.
func (o *Outbox) Run(ctx context.Context, interval time.Duration) error {
	if o == nil {
		return nil
	}
	if interval <= 0 {
		interval = DefaultOutboxDrainInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	o.DrainOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			o.DrainOnce(ctx)
		}
	}
}
