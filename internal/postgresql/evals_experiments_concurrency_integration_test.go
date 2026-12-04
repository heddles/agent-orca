package postgresql

import (
	"context"
	"testing"
)

// The schema must accept every concurrency the Go validation does: dataset
// replay sends its batch size (up to MaxExperimentConcurrency) as concurrency.
func TestEvalExperimentMaxConcurrencyAgainstPostgres(t *testing.T) {
	s, _ := appStore(t)
	ctx := WithTenant(context.Background(), tenantA)
	d, _ := evalExpFixture(ctx, t, s, "exp-max-concurrency")
	e, err := s.CreateEvalExperiment(ctx, EvalExperiment{
		DatasetID: d.ID, Arms: twoArms(), BudgetUSD: 2, CreatedBy: evalUser, Concurrency: MaxExperimentConcurrency,
	}, EvalExperimentLimits{})
	if err != nil {
		t.Fatalf("concurrency %d refused: %v", MaxExperimentConcurrency, err)
	}
	if e.Concurrency != MaxExperimentConcurrency {
		t.Fatalf("concurrency = %d, want %d", e.Concurrency, MaxExperimentConcurrency)
	}
}
