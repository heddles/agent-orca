package postgresql

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRunCheckpointsRetention_SweepsNowAndOnEachTickAndCounts(t *testing.T) {
	var mu sync.Mutex
	var cutoffs []time.Time
	prune := func(_ context.Context, cutoff time.Time) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		cutoffs = append(cutoffs, cutoff)
		if len(cutoffs) == 1 {
			return 0, errors.New("transient") // a failed sweep must not stop the loop
		}
		return 4, nil
	}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	before := testutil.ToFloat64(checkpointsPruned)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runCheckpointsRetention(ctx, prune, func() time.Time { return now }, 7*24*time.Hour, 10*time.Millisecond)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(cutoffs)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cutoffs) < 3 {
		t.Fatalf("swept %d times, want an immediate run plus ticks", len(cutoffs))
	}
	if want := now.Add(-7 * 24 * time.Hour); !cutoffs[0].Equal(want) {
		t.Errorf("cutoff = %v, want %v", cutoffs[0], want)
	}
	if got, want := testutil.ToFloat64(checkpointsPruned)-before, float64(4*(len(cutoffs)-1)); got != want {
		t.Errorf("pruned counter rose by %v, want %v", got, want)
	}
}

func TestRunCheckpointsRetention_ZeroDisables(t *testing.T) {
	prune := func(context.Context, time.Time) (int64, error) {
		t.Error("pruned although retention is 0")
		return 0, nil
	}
	if err := runCheckpointsRetention(context.Background(), prune, time.Now, 0, time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestPruneCheckpointsBefore_UnscopedFailsClosedWithoutDB(t *testing.T) {
	s := &Store{}
	_, err := s.PruneCheckpointsBefore(context.Background(), time.Now())
	if !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("unscoped PruneCheckpointsBefore err = %v, want ErrNoTenantScope", err)
	}
}
