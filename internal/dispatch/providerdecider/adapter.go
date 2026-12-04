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
	"sync"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/decision"
)

// ErrUnknownWireFormat is returned when a ModelProvider names a wireFormat with
// no registered adapter.
var ErrUnknownWireFormat = errors.New("unknown decision wire format")

// WireAdapter translates the internal decision.Request/Response contract onto a
// specific vendor HTTP wire format (e.g. System One / Decisions API).
type WireAdapter interface {
	// Name is the canonical wireFormat identifier (e.g. "systemone").
	Name() string
	// SupportedModalities lists the input modalities this adapter implements.
	SupportedModalities() []decision.Modality
	// Call sends req to provider p and translates the wire response.
	Call(ctx context.Context, p ResolvedProvider, req decision.Request) (decision.Response, error)
	// Probe verifies that provider p is reachable and credentials are accepted.
	Probe(ctx context.Context, p ResolvedProvider) error
}

var (
	registryMu sync.RWMutex
	registry   = map[string]WireAdapter{}
)

func init() {
	Register(SystemOneAdapter{})
}

// Register registers a WireAdapter by its Name.
func Register(a WireAdapter) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[a.Name()] = a
}

// Lookup returns the WireAdapter for format, defaulting empty format to systemone.
func Lookup(format string) (WireAdapter, error) {
	if format == "" {
		format = agentorcav1alpha1.WireFormatSystemOne
	}
	registryMu.RLock()
	a, ok := registry[format]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownWireFormat, format)
	}
	return a, nil
}
