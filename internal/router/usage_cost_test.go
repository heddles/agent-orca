package router

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"
)

func TestUsageCostPrefersReportedCost(t *testing.T) {
	provider := &ProviderConfig{CostPerInputToken: 1, CostPerOutputToken: 1}
	for name, tc := range map[string]struct {
		usage string
		want  float64
	}{
		"none":        {`{"prompt_tokens":2,"completion_tokens":3}`, 5},
		"openrouter":  {`{"prompt_tokens":2,"completion_tokens":3,"cost":0.25}`, 0.25},
		"free":        {`{"prompt_tokens":2,"completion_tokens":3,"cost":0}`, 0},
		"byok":        {`{"cost":0.01,"is_byok":true,"cost_details":{"upstream_inference_cost":0.2}}`, 0.21},
		"not byok":    {`{"cost":0.2,"is_byok":false,"cost_details":{"upstream_inference_cost":0.2}}`, 0.2},
		"deepinfra":   {`{"prompt_tokens":2,"completion_tokens":3,"estimated_cost":0.5}`, 0.5},
		"xai":         {`{"prompt_tokens":2,"completion_tokens":3,"cost_in_usd_ticks":37756000}`, 0.0037756},
		"cost object": {`{"prompt_tokens":2,"completion_tokens":3,"cost":{"total_cost":9}}`, 5},
		"negative":    {`{"prompt_tokens":2,"completion_tokens":3,"cost":-1}`, 5},
		"null":        {`{"prompt_tokens":2,"completion_tokens":3,"cost":null}`, 5},
	} {
		var u TokenUsage
		if err := json.Unmarshal([]byte(tc.usage), &u); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := usageCost(u, provider); math.Abs(got-tc.want) > 1e-12 {
			t.Errorf("%s: cost = %v, want %v", name, got, tc.want)
		}
	}
}

func TestWithHeaderCost(t *testing.T) {
	header := http.Header{}
	header.Set(litellmCostHeader, "0.5")
	cost := func(body string) float64 {
		var resp struct {
			Usage TokenUsage `json:"usage"`
		}
		if err := json.Unmarshal(withHeaderCost([]byte(body), header), &resp); err != nil {
			t.Fatal(err)
		}
		return usageCost(resp.Usage, &ProviderConfig{CostPerInputToken: 1})
	}
	if got := cost(`{"usage":{"prompt_tokens":2}}`); got != 0.5 {
		t.Errorf("header cost = %v, want 0.5", got)
	}
	if got := cost(`{"usage":{"prompt_tokens":2,"cost":0.1}}`); got != 0.1 {
		t.Errorf("body cost = %v, want 0.1", got)
	}
}
