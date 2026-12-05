package postgresql

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// CheckpointsRetentionInterval is how often the checkpoint TTL sweep runs.
const CheckpointsRetentionInterval = 6 * time.Hour

const checkpointsSweepBatch = 500

var checkpointsPruned = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "agentorca_checkpoints_pruned_total",
	Help: "Execution checkpoints removed by CHECKPOINTS_RETENTION_DAYS.",
})

func init() {
	ctrlmetrics.Registry.MustRegister(checkpointsPruned)
}

// PruneCheckpointsBefore deletes execution checkpoints created before cutoff in
// bounded batches so compressed message payloads do not accumulate TOAST bloat.
// It runs in the platform scope only (the leader operator's sweep).
func (s *Store) PruneCheckpointsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		var batch int64
		err := s.scoped(ctx, func(tx dbtx, scope string) error {
			if scope != PlatformScope {
				return fmt.Errorf("%w: checkpoint retention needs the platform scope", ErrNoTenantScope)
			}
			res, err := tx.ExecContext(ctx, `
				DELETE FROM run_checkpoints
				WHERE id IN (
					SELECT id FROM run_checkpoints
					WHERE created_at < $1
					ORDER BY created_at
					LIMIT $2
				)`, cutoff, checkpointsSweepBatch)
			if err != nil {
				return err
			}
			batch, _ = res.RowsAffected()
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("applying checkpoint retention: %w", err)
		}
		total += batch
		if batch < checkpointsSweepBatch {
			return total, nil
		}
	}
}

// RunCheckpointsRetention prunes checkpoints older than retention once now and
// then every interval until ctx ends. A retention of 0 or less disables pruning
// and returns immediately.
func (s *Store) RunCheckpointsRetention(ctx context.Context, retention, interval time.Duration) error {
	return runCheckpointsRetention(ctx, s.PruneCheckpointsBefore, time.Now, retention, interval)
}

// runCheckpointsRetention is RunCheckpointsRetention with its sweep function
// and clock injected. A failed sweep is logged and retried on the next tick.
func runCheckpointsRetention(ctx context.Context, prune func(context.Context, time.Time) (int64, error), now func() time.Time, retention, interval time.Duration) error {
	if retention <= 0 {
		return nil
	}
	run := func() {
		n, err := prune(ctx, now().Add(-retention))
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.Error("applying checkpoint retention", "err", err)
			}
		case n > 0:
			checkpointsPruned.Add(float64(n))
			slog.Info("pruned expired execution checkpoints", "checkpoints", n, "retention", retention)
		}
	}
	run()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			run()
		}
	}
}
