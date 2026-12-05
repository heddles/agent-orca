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

package compute

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var computeReclaimedTotal = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "agentorca_compute_reclaimed_total",
	Help: "Idle compute allocations reclaimed by IdleReclaimer.",
})

func init() {
	ctrlmetrics.Registry.MustRegister(computeReclaimedTotal)
}

type trackedAllocation struct {
	allocID    string
	sessionID  string
	backend    ComputeBackend
	idleAfter  time.Duration
	lastActive time.Time
}

// IdleReclaimer tracks active pod allocations per session and reclaims idle
// compute via Suspend (when supported) or Release (destroying ephemeral pods)
// while PostgreSQL retains full session checkpoints and spend totals.
type IdleReclaimer struct {
	mu      sync.Mutex
	entries map[string]*trackedAllocation // sessionID -> trackedAllocation
	now     func() time.Time
}

func NewIdleReclaimer() *IdleReclaimer {
	return &IdleReclaimer{
		entries: make(map[string]*trackedAllocation),
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// Track registers or refreshes an active allocation for sessionID.
func (r *IdleReclaimer) Track(sessionID, allocID string, backend ComputeBackend, idleTimeout time.Duration) {
	if sessionID == "" || allocID == "" || backend == nil || idleTimeout <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[sessionID] = &trackedAllocation{
		allocID:    allocID,
		sessionID:  sessionID,
		backend:    backend,
		idleAfter:  idleTimeout,
		lastActive: r.now(),
	}
}

// ReapOnce inspects all tracked allocations and reclaims any that have been
// idle longer than their idleTimeout. Returns the number of reclaimed sessions.
func (r *IdleReclaimer) ReapOnce(ctx context.Context) int {
	r.mu.Lock()
	now := r.now()
	var expired []*trackedAllocation
	for sid, entry := range r.entries {
		if now.Sub(entry.lastActive) >= entry.idleAfter {
			expired = append(expired, entry)
			delete(r.entries, sid)
		}
	}
	r.mu.Unlock()

	reclaimed := 0
	for _, entry := range expired {
		var err error
		if entry.backend.Capabilities().SupportsSuspend {
			err = entry.backend.Suspend(ctx, entry.allocID)
		} else {
			err = entry.backend.Release(ctx, entry.allocID)
		}
		if err == nil {
			reclaimed++
		}
	}
	if reclaimed > 0 {
		computeReclaimedTotal.Add(float64(reclaimed))
	}
	return reclaimed
}

// ActiveCount returns the number of currently tracked session allocations.
func (r *IdleReclaimer) ActiveCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// Run ticks ReapOnce every interval until ctx is cancelled.
func (r *IdleReclaimer) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if n := r.ReapOnce(ctx); n > 0 {
				slog.Info("reclaimed idle compute allocations", "count", n)
			}
		}
	}
}
