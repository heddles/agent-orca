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

package providerdecider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/heddles/agent-orca/internal/dispatch/decision"
)

// ErrNoBudget is returned when the Guard has no room for the decision call.
var ErrNoBudget = errors.New("there is no budget left for the decision call")

// ProviderDecider implements decision.Decider against a resolved protocol: decisions
// ModelProvider via its registered WireAdapter.
type ProviderDecider struct {
	Provider ResolvedProvider
	// Adapter overrides registry lookup by Provider.WireFormat when non-nil.
	Adapter WireAdapter
	// Guard, when set, is asked before calling the provider whether the budget
	// has room for the call's estimated cost.
	Guard func(pending float64) bool
	// Timeout bounds one call; zero means DefaultTimeout.
	Timeout time.Duration
}

var _ decision.Decider = ProviderDecider{}

// Decide validates req, checks modality capabilities and budget, and invokes
// the provider's wire adapter.
func (d ProviderDecider) Decide(ctx context.Context, req decision.Request) (decision.Response, error) {
	base := decision.Response{Provider: d.Provider.Name, Model: d.Provider.Model}
	if err := req.Validate(); err != nil {
		return base, err
	}

	adapter := d.Adapter
	if adapter == nil {
		var err error
		adapter, err = Lookup(d.Provider.WireFormat)
		if err != nil {
			return base, err
		}
	}

	supportedByAdapter := adapter.SupportedModalities()
	for _, m := range req.State.Modalities() {
		if !d.Provider.SupportsModality(m) {
			return base, fmt.Errorf("%w: provider %q does not declare %q capability", decision.ErrUnsupportedModality, d.Provider.Name, m)
		}
		if !slices.Contains(supportedByAdapter, m) {
			return base, fmt.Errorf("%w: wire adapter %q does not implement %q inputs yet", decision.ErrUnsupportedModality, adapter.Name(), m)
		}
	}

	if d.Guard != nil {
		estTokens := estimateInputTokens(req)
		if !d.Guard(d.Provider.PriceUSD(estTokens, 0)) {
			return base, ErrNoBudget
		}
	}

	timeout := d.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := adapter.Call(ctx, d.Provider, req)
	if res.Provider == "" {
		res.Provider = d.Provider.Name
	}
	if res.Model == "" {
		res.Model = d.Provider.Model
	}
	return res, err
}

func estimateInputTokens(req decision.Request) int {
	bytes := len(req.State.Text) + len(req.State.Object)
	for _, p := range req.State.Parts {
		bytes += len(p.Text)
	}
	for _, q := range req.Questions {
		bytes += len(q.Instructions)
		for k, v := range q.Criteria {
			bytes += len(k) + len(v)
		}
		for _, s := range q.Scale {
			bytes += len(s)
		}
	}
	return max(bytes/4, 1)
}
