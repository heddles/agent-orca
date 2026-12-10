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

package main

import (
	"context"
	"crypto/rand"
	"testing"

	"github.com/heddles/agent-orca/internal/apiserver"
	"github.com/heddles/agent-orca/internal/compute"
	"github.com/heddles/agent-orca/internal/connections"
	"github.com/heddles/agent-orca/internal/controller"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/state"
)

func TestInitBoards_DegradesGracefullyWithoutPostgresOrKeyring(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	kr, err := connections.NewKeyring("k1", map[string][]byte{"k1": key})
	if err != nil {
		t.Fatal(err)
	}

	if rt := initBoards(context.Background(), nil, kr, state.Config{}); rt != nil {
		t.Fatalf("expected nil runtime without Postgres, got %+v", rt)
	}
	if rt := initBoards(context.Background(), &postgresql.Store{}, nil, state.Config{}); rt != nil {
		t.Fatalf("expected nil runtime without keyring, got %+v", rt)
	}
	if wake := newBoardWakeDispatcher(nil, nil, nil, nil, nil); wake != nil {
		t.Fatalf("expected nil wake dispatcher without Postgres, got %+v", wake)
	}
	wake := newBoardWakeDispatcher(&postgresql.Store{}, nil, nil, nil, compute.NewIdleReclaimer())
	if wake == nil || !wake.Async {
		t.Fatalf("expected configured async wake dispatcher, got %+v", wake)
	}
	// Compile-time + runtime interface parity checks across Stage 5 wiring targets.
	var (
		_ apiserver.BoardWakeHook       = wake
		_ apiserver.BoardCloseHook      = wake
		_ controller.BoardMembership    = wake
		_ controller.BoardLifecycle     = wake
		_ controller.WorkflowBoardStore = wake
	)
}
