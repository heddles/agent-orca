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

package postgresql

import (
	"context"
	"errors"
	"testing"
)

// Runs only with AGENTORCA_TEST_POSTGRES_DSN (see appStore).
func TestBoards_RLSNarrowingAndWakeGate_Integration(t *testing.T) {
	store, _ := appStore(t)
	const tA = "tnt_01960000-0000-7000-8000-000000000011"
	const tB = "tnt_01960000-0000-7000-8000-000000000022"
	ctxA, ctxB := WithTenant(context.Background(), tA), WithTenant(context.Background(), tB)

	b, err := store.CreateBoard(ctxA, Board{ID: "board-1", Namespace: "ns", Topic: "design", Kind: "task", CreatedByType: "agent", CreatedByID: "ns/alice", MaxWakes: 1},
		[]BoardMember{{Namespace: "ns", AgentName: "alice", AddedBy: "ns/alice"}, {Namespace: "ns", AgentName: "bob", AddedBy: "ns/alice"}})
	if err != nil || b.TenantID != tA {
		t.Fatalf("create: %v %+v", err, b)
	}
	if _, err := store.GetBoard(ctxB, "board-1"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("tenant B must not see tenant A's board: %v", err)
	}
	// Narrowed message: keys for alice and audit only.
	seq, err := store.AppendBoardMessage(ctxA, "board-1", BoardMessage{MsgID: "m1", SenderType: "agent", SenderID: "ns/alice", RecipientsHash: "h",
		IsNarrowed: true, CanonicalHeader: []byte{1}, Ciphertext: []byte{2}, Signature: []byte{3}, SenderCert: []byte{4}},
		[]BoardWrappedKey{{RecipientID: "agent:ns/alice:1", KEMID: 0x51, KeyVersion: 1, WrappedDEK: []byte{9}}, {RecipientID: "audit:" + tA + ":1", KEMID: 0x51, KeyVersion: 1, WrappedDEK: []byte{8}}})
	if err != nil || seq != 1 {
		t.Fatalf("append: %v seq=%d", err, seq)
	}
	if got, _ := store.ListReadableMessages(ctxA, "board-1", "agent:ns/bob:1", 0, 10); len(got) != 0 {
		t.Fatal("bob holds no key for the narrowed message")
	}
	if got, _ := store.ListReadableMessages(ctxA, "board-1", "agent:ns/alice:1", 0, 10); len(got) != 1 {
		t.Fatal("alice must read it")
	}
	// Wake gate: ceiling of 1.
	w1, err := store.ReserveWake(ctxA, WakeRequest{WakeID: "w1", BoardID: "board-1", Namespace: "ns", AgentName: "bob", TriggerMsgID: "m1"})
	if err != nil || w1.Status != WakePending {
		t.Fatalf("w1: %v %+v", err, w1)
	}
	if w2, _ := store.ReserveWake(ctxA, WakeRequest{WakeID: "w2", BoardID: "board-1", Namespace: "ns", AgentName: "bob", TriggerMsgID: "m2"}); w2.Status != WakeBlocked && w2.Status != WakeCoalesced {
		t.Fatalf("second wake must not be pending: %+v", w2)
	}
	if err := store.CompleteWake(ctxA, "w1", WakeSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	if w3, _ := store.ReserveWake(ctxA, WakeRequest{WakeID: "w3", BoardID: "board-1", Namespace: "ns", AgentName: "bob", TriggerMsgID: "m3"}); w3.Status != WakeBlocked {
		t.Fatalf("maxWakes=1 reached: %+v", w3)
	}
	if err := store.SetBoardStatus(ctxA, "board-1", BoardClosed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendBoardMessage(ctxA, "board-1", BoardMessage{MsgID: "m9"}, nil); !errors.Is(err, ErrBoardClosed) {
		t.Fatalf("closed board: %v", err)
	}
}

// Runs only with AGENTORCA_TEST_POSTGRES_DSN (see appStore).
func TestBoards_MissedWake_Integration(t *testing.T) {
	store, _ := appStore(t)
	ctx := WithTenant(context.Background(), "tnt_01960000-0000-7000-8000-000000000033")
	if _, err := store.CreateBoard(ctx, Board{ID: "board-missed", Namespace: "ns", Topic: "t", Kind: "task", CreatedByType: "agent", CreatedByID: "ns/alice", MaxWakes: 5},
		[]BoardMember{{Namespace: "ns", AgentName: "alice", AddedBy: "ns/alice"}, {Namespace: "ns", AgentName: "bob", AddedBy: "ns/alice"}}); err != nil {
		t.Fatal(err)
	}
	post := func(msgID string) {
		t.Helper()
		if _, err := store.AppendBoardMessage(ctx, "board-missed", BoardMessage{MsgID: msgID, SenderType: "agent", SenderID: "ns/alice", RecipientsHash: "h",
			CanonicalHeader: []byte{1}, Ciphertext: []byte{2}, Signature: []byte{3}, SenderCert: []byte{4}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	wake := func(wakeID, msgID, want string) {
		t.Helper()
		w, err := store.ReserveWake(ctx, WakeRequest{WakeID: wakeID, BoardID: "board-missed", Namespace: "ns", AgentName: "bob", TriggerMsgID: msgID})
		if err != nil || w.Status != want {
			t.Fatalf("%s: %+v, %v; want %s", wakeID, w, err, want)
		}
	}
	post("m1")
	wake("missed-w1", "m1", WakePending)
	post("m2")
	wake("missed-w2", "m2", WakeCoalesced)
	if err := store.CompleteWake(ctx, "missed-w1", WakeSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.MissedWake(ctx, "missed-w1"); err != nil || got == nil || got.MsgID != "m2" || got.Seq != 2 || got.SenderID != "ns/alice" {
		t.Fatalf("missed wake = %+v, %v; want m2", got, err)
	}
	if err := store.UpdateMemberState(ctx, "board-missed", "ns", "bob", "", "", "", 2); err != nil {
		t.Fatal(err)
	}
	if got, err := store.MissedWake(ctx, "missed-w1"); err != nil || got != nil {
		t.Fatalf("after bob read m2: %+v, %v; want none", got, err)
	}
}
