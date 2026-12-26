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
	"encoding/json"
	"math"
	"net/http"
	"strconv"
)

// xaiTicksPerUSD converts xAI's cost_in_usd_ticks.
const xaiTicksPerUSD = 1e10

// UnmarshalJSON reads the token counts and, when the provider sends one, the
// cost of the call:
//
//   - usage.cost (OpenRouter, LiteLLM proxy). With a bring-your-own-key
//     OpenRouter call it is only OpenRouter's fee, so the upstream charge in
//     cost_details.upstream_inference_cost is added.
//   - usage.estimated_cost (DeepInfra).
//   - usage.cost_in_usd_ticks (xAI).
//
// A cost field of an unexpected shape is ignored, never an error: it must not
// cost us the token counts.
func (u *TokenUsage) UnmarshalJSON(data []byte) error {
	type counts TokenUsage
	aux := struct {
		*counts
		Cost          json.RawMessage `json:"cost"`
		EstimatedCost json.RawMessage `json:"estimated_cost"`
		CostTicks     json.RawMessage `json:"cost_in_usd_ticks"`
		IsBYOK        json.RawMessage `json:"is_byok"`
		CostDetails   json.RawMessage `json:"cost_details"`
	}{counts: (*counts)(u)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	u.ReportedCostUSD = nil
	if v, ok := costNumber(aux.Cost); ok {
		var byok bool
		var details struct {
			Upstream float64 `json:"upstream_inference_cost"`
		}
		if json.Unmarshal(aux.IsBYOK, &byok) == nil && byok &&
			json.Unmarshal(aux.CostDetails, &details) == nil && details.Upstream > 0 {
			v += details.Upstream
		}
		u.ReportedCostUSD = &v
	} else if v, ok := costNumber(aux.EstimatedCost); ok {
		u.ReportedCostUSD = &v
	} else if v, ok := costNumber(aux.CostTicks); ok {
		v /= xaiTicksPerUSD
		u.ReportedCostUSD = &v
	}
	return nil
}

// costNumber reads a non-negative finite number; anything else is not a cost.
func costNumber(raw json.RawMessage) (float64, bool) {
	var v *float64
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil || v == nil || *v < 0 || math.IsInf(*v, 0) {
		return 0, false
	}
	return *v, true
}

// MarshalJSON writes the reported cost back as usage.cost, so it survives the
// stream translators, which re-encode chunks before the router reads them.
func (u TokenUsage) MarshalJSON() ([]byte, error) {
	type counts TokenUsage
	return json.Marshal(struct {
		counts
		Cost *float64 `json:"cost,omitempty"`
	}{counts(u), u.ReportedCostUSD})
}

// litellmCostHeader is where a LiteLLM proxy states a call's cost when the body
// does not.
const litellmCostHeader = "x-litellm-response-cost"

// withHeaderCost copies the cost header of a non-streaming response into the
// body's usage.cost, unless the body states a cost itself. A body it cannot
// read is returned unchanged.
func withHeaderCost(body []byte, header http.Header) []byte {
	cost, err := strconv.ParseFloat(header.Get(litellmCostHeader), 64)
	if err != nil || cost < 0 || math.IsInf(cost, 0) || math.IsNaN(cost) {
		return body
	}
	var resp, usage map[string]json.RawMessage
	var have TokenUsage
	if json.Unmarshal(body, &resp) != nil || json.Unmarshal(resp["usage"], &usage) != nil || usage == nil ||
		json.Unmarshal(resp["usage"], &have) != nil || have.ReportedCostUSD != nil {
		return body
	}
	usage["cost"] = json.RawMessage(strconv.FormatFloat(cost, 'f', -1, 64))
	if resp["usage"], err = json.Marshal(usage); err != nil {
		return body
	}
	if out, err := json.Marshal(resp); err == nil {
		return out
	}
	return body
}
