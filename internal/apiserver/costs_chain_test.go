package apiserver

import (
	"testing"
	"time"
)

// A chain's totals are cumulative: the runs must add up to the last total.
func TestOwnSpendsDoNotRepeatEarlierTurns(t *testing.T) {
	live := []costEntry{
		{key: "ns/c", spend: 5.25, priorKey: "ns/b", terminal: true},
		{key: "ns/b", spend: 5, priorKey: "ns/a", terminal: true},
		// Its prior is gone from the cluster: the archive's figure is used.
		{key: "ns/e", spend: 3, priorKey: "ns/d", terminal: true},
		// Already this run's own spend, as scraped from its router.
		{key: "ns/f", spend: 9, priorKey: "ns/b", own: true},
	}
	archived := []costEntry{
		{key: "ns/e", spend: 3, priorKey: "ns/d", priorSpend: 2, terminal: true},
		{key: "ns/a", spend: 4, terminal: true},
	}
	merged := mergeCostEntries(live, archived)
	ownSpends(merged, map[string]float64{"ns/a": 4, "ns/b": 5, "ns/c": 5.25, "ns/e": 3})
	got := map[string]float64{}
	for _, e := range merged {
		got[e.key] = e.spend
	}
	want := map[string]float64{"ns/a": 4, "ns/b": 1, "ns/c": 0.25, "ns/e": 1, "ns/f": 9}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

func TestAggregateFleetRunsCountsChainSpendOnce(t *testing.T) {
	now := time.Now()
	_, total := aggregateFleetRuns([]fleetRun{
		{key: "ns/a", spend: 4, when: now.Add(-48 * time.Hour)},
		{key: "ns/b", spend: 5, priorKey: "ns/a", when: now},
		{key: "ns/c", spend: 5.5, priorKey: "ns/b", when: now},
	}, nil, now.Add(-time.Hour))
	if total != 1.5 {
		t.Errorf("total = %v, want 1.5", total)
	}
}

func TestRecordedPriorSpendWinsOverLookup(t *testing.T) {
	// The prior checkpoint had expired, so nothing was inherited.
	entries := []costEntry{{key: "ns/b", spend: 6, priorKey: "ns/a", priorRecorded: true}}
	ownSpends(entries, map[string]float64{"ns/a": 5})
	if entries[0].spend != 6 {
		t.Errorf("spend = %v, want 6", entries[0].spend)
	}
}
