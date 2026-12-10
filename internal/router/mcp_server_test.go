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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testBoardRunName = "test-run"

func newBoardTestRouter(t *testing.T, bc *BoardClient) *Router {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := &Config{
		RunName:      testBoardRunName,
		RunNamespace: "team-a",
		Providers:    []ProviderConfig{{Name: "p", ContextWindow: 200000}},
		Safeguards:   RouterSafeguards{ToolExecutionTimeoutSec: 60},
	}
	r := &Router{
		cfg:         cfg,
		ruleRouter:  NewRuleRouter(cfg),
		tokens:      NewTokenBroadcaster(),
		toolTimeout: 60 * time.Second,
		cancelCtx:   ctx,
		cancelFunc:  cancel,
		boardClient: bc,
	}
	return r
}

func callMCP(t *testing.T, r *Router, payload any) (*httptest.ResponseRecorder, jsonRPCResponse) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.HandleMCP(rec, req)
	var resp jsonRPCResponse
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal MCP response: %v (body=%s)", err, rec.Body.String())
		}
	}
	return rec, resp
}

func TestMCPServer_InitializeListAndCallAllBoardTools(t *testing.T) {
	op := newFakeBoardsOperator(t, "tenant-mcp")
	const saSecret = "super-secret-sa-token-must-never-leak"
	aliceBC := op.clientFor("team-a", "alice", "run-alice", saSecret)
	_ = op.clientFor("team-a", "bob", "run-bob", "tok-bob")
	r := newBoardTestRouter(t, aliceBC)

	// 1. initialize
	rec, initResp := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18"},
	})
	if rec.Code != http.StatusOK || initResp.Error != nil {
		t.Fatalf("initialize failed: code=%d resp=%+v", rec.Code, initResp)
	}
	if rec.Header().Get(mcpSessionHeaderName) == "" {
		t.Fatal("expected Mcp-Session-Id header on initialize")
	}

	// 2. notifications/initialized -> 202 Accepted
	recNotif, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "method": "notifications/initialized",
	})
	if recNotif.Code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", recNotif.Code)
	}

	// 3. tools/list -> all 9 board & artifact tools
	_, listResp := callMCP(t, r, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	rawList, _ := json.Marshal(listResp.Result)
	var listParsed struct {
		Tools []mcpToolSpec `json:"tools"`
	}
	if err := json.Unmarshal(rawList, &listParsed); err != nil {
		t.Fatal(err)
	}
	if len(listParsed.Tools) != 9 {
		t.Fatalf("tools/list returned %d tools, want 9", len(listParsed.Tools))
	}

	mcpCallTool := func(id int, name string, args map[string]any) map[string]any {
		t.Helper()
		rec, resp := callMCP(t, r, map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		})
		if resp.Error != nil {
			t.Fatalf("tools/call %s rpc error: %+v", name, resp.Error)
		}
		// Security invariant: SA token must NEVER appear in any MCP response!
		if strings.Contains(rec.Body.String(), saSecret) {
			t.Fatalf("SECURITY VIOLATION: SA token leaked in %s MCP response", name)
		}
		rawRes, _ := json.Marshal(resp.Result)
		var callRes struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal(rawRes, &callRes); err != nil {
			t.Fatal(err)
		}
		if callRes.IsError || len(callRes.Content) == 0 {
			t.Fatalf("tools/call %s returned error: %s", name, string(rawRes))
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(callRes.Content[0].Text), &out); err != nil {
			t.Fatalf("tools/call %s text not JSON: %s", name, callRes.Content[0].Text)
		}
		return out
	}

	created := mcpCallTool(3, "board_create", map[string]any{"topic": "MCP board"})
	boardID, _ := created["id"].(string)
	if boardID == "" {
		t.Fatalf("board_create missing id: %+v", created)
	}

	listed := mcpCallTool(4, "board_list", map[string]any{"status": "open"})
	if boards, _ := listed["boards"].([]any); len(boards) != 1 {
		t.Fatalf("board_list = %+v, want 1 board", listed)
	}

	posted := mcpCallTool(5, "board_post", map[string]any{"board_id": boardID, "body": "hello via MCP"})
	if seq, _ := posted["seq"].(float64); seq != 1 {
		t.Fatalf("board_post = %+v", posted)
	}

	read := mcpCallTool(6, "board_read", map[string]any{"board_id": boardID})
	msgs, _ := read["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("board_read = %+v, want 1 msg", read)
	}

	artPut := mcpCallTool(7, "artifact_put", map[string]any{
		"board_id": boardID, "name": "report.txt", "content": "all green", "content_type": "text/plain",
	})
	if ver, _ := artPut["version"].(float64); ver != 1 {
		t.Fatalf("artifact_put = %+v", artPut)
	}

	artList := mcpCallTool(8, "artifact_list", map[string]any{"board_id": boardID})
	if arts, _ := artList["artifacts"].([]any); len(arts) != 1 {
		t.Fatalf("artifact_list = %+v", artList)
	}

	artGet := mcpCallTool(9, "artifact_get", map[string]any{"board_id": boardID, "name": "report.txt"})
	if artGet["content"] != "all green" || artGet["verified"] != true {
		t.Fatalf("artifact_get = %+v", artGet)
	}

	invited := mcpCallTool(10, "board_invite", map[string]any{
		"board_id": boardID, "agent": "bob", "share_history": "all",
	})
	if rm, _ := invited["rewrappedMessages"].(float64); rm != 1 {
		t.Fatalf("board_invite = %+v", invited)
	}

	closed := mcpCallTool(11, "board_close", map[string]any{"board_id": boardID})
	if closed["status"] != testBoardStatusClosed {
		t.Fatalf("board_close = %+v", closed)
	}

	// Unknown tool returns JSON-RPC -32602.
	_, badTool := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{"name": "nonexistent_tool", "arguments": map[string]any{}},
	})
	if badTool.Error == nil || badTool.Error.Code != -32602 {
		t.Fatalf("unknown tool error = %+v, want -32602", badTool.Error)
	}

	// Graceful degradation when boardClient is nil: tools/list returns empty list.
	disabled := newBoardTestRouter(t, nil)
	_, emptyList := callMCP(t, disabled, map[string]any{"jsonrpc": "2.0", "id": 13, "method": "tools/list"})
	rawEmpty, _ := json.Marshal(emptyList.Result)
	if !strings.Contains(string(rawEmpty), `"tools":[]`) {
		t.Fatalf("disabled tools/list = %s, want empty tools", string(rawEmpty))
	}
}

func TestBoardsRESTFacade_EndToEndAndDegradation(t *testing.T) {
	// Graceful degradation when boardClient is nil.
	disabled := newBoardTestRouter(t, nil)
	rec503 := httptest.NewRecorder()
	disabled.HandleBoards(rec503, httptest.NewRequest(http.MethodGet, "/v1/boards", nil))
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled /v1/boards status = %d, want 503", rec503.Code)
	}

	op := newFakeBoardsOperator(t, "tenant-rest")
	aliceBC := op.clientFor("team-a", "alice", "run-a", "rest-secret-token")
	_ = op.clientFor("team-a", "bob", "run-b", "tok-bob")
	r := newBoardTestRouter(t, aliceBC)

	doREST := func(method, path, body string, wantCode int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.HandleBoards(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("%s %s = %d (want %d): %s", method, path, rec.Code, wantCode, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "rest-secret-token") {
			t.Fatalf("SECURITY VIOLATION: SA token leaked on %s %s", method, path)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decoding %s %s: %v", method, path, err)
		}
		return out
	}

	created := doREST(http.MethodPost, "/v1/boards", `{"topic":"REST test"}`, http.StatusCreated)
	boardID := created["id"].(string)

	doREST(http.MethodGet, "/v1/boards", "", http.StatusOK)
	doREST(http.MethodGet, "/v1/boards/"+boardID, "", http.StatusOK)
	doREST(http.MethodPost, "/v1/boards/"+boardID+"/messages", `{"body":"hello rest"}`, http.StatusCreated)
	msgs := doREST(http.MethodGet, "/v1/boards/"+boardID+"/messages?after_seq=0", "", http.StatusOK)
	if len(msgs["messages"].([]any)) != 1 {
		t.Fatalf("messages = %+v", msgs)
	}
	doREST(http.MethodPost, "/v1/boards/"+boardID+"/artifacts", `{"name":"spec.md","content":"v1 body"}`, http.StatusCreated)
	doREST(http.MethodGet, "/v1/boards/"+boardID+"/artifacts", "", http.StatusOK)
	art := doREST(http.MethodGet, "/v1/boards/"+boardID+"/artifacts/spec.md?version=1", "", http.StatusOK)
	if art["content"] != "v1 body" || art["verified"] != true {
		t.Fatalf("artifact = %+v", art)
	}
	inv := doREST(http.MethodPost, "/v1/boards/"+boardID+"/invite", `{"agent":"bob","share_history":"all"}`, http.StatusOK)
	if inv["rewrappedMessages"].(float64) != 1 || inv["rewrappedArtifacts"].(float64) != 1 {
		t.Fatalf("invite = %+v", inv)
	}
	cl := doREST(http.MethodPost, "/v1/boards/"+boardID+"/close", `{}`, http.StatusOK)
	if cl["status"] != testBoardStatusClosed {
		t.Fatalf("close = %+v", cl)
	}
}

func TestBuiltinBoardDispatch_AndLongPollTimeoutExemption(t *testing.T) {
	op := newFakeBoardsOperator(t, "tenant-builtin")
	aliceBC := op.clientFor("team-a", "alice", "run-a", "tok-a")
	r := newBoardTestRouter(t, aliceBC)
	// Configure a very short generic toolTimeout (50ms) to prove _board_read is exempt!
	r.toolTimeout = 50 * time.Millisecond
	r.cfg.Safeguards.ToolExecutionTimeoutSec = 1

	// Create board and post a message using built-in tool dispatch.
	createOut := r.dispatchToolCall(context.Background(), toolCall("_board_create", `{"topic":"long-poll test"}`))
	var created BoardInfo
	if err := json.Unmarshal([]byte(createOut), &created); err != nil || created.ID == "" {
		t.Fatalf("_board_create output = %s, err = %v", createOut, err)
	}

	postOut := r.dispatchToolCall(context.Background(), toolCall("_board_post", `{"board_id":"`+created.ID+`","body":"delayed message"}`))
	if !strings.Contains(postOut, `"seq":1`) {
		t.Fatalf("_board_post output = %s", postOut)
	}

	// Simulate a 150ms long-poll wait (3x longer than r.toolTimeout=50ms).
	op.mu.Lock()
	op.readDelay = 150 * time.Millisecond
	op.listDelay = 150 * time.Millisecond
	op.mu.Unlock()

	// _board_read MUST succeed despite r.toolTimeout = 50ms!
	readOut := r.dispatchToolCall(context.Background(), toolCall("_board_read", `{"board_id":"`+created.ID+`","wait":1}`))
	var readResp BoardReadResponse
	if err := json.Unmarshal([]byte(readOut), &readResp); err != nil {
		t.Fatalf("_board_read JSON err = %v (raw=%s)", err, readOut)
	}
	if len(readResp.Messages) != 1 || readResp.Messages[0].Body != "delayed message" {
		t.Fatalf("_board_read failed or timed out prematurely: %s", readOut)
	}

	// Contrast: a non-long-poll tool (_board_list) delayed 150ms MUST still hit toolTimeout!
	listOut := r.dispatchToolCall(context.Background(), toolCall("_board_list", `{}`))
	if !strings.Contains(listOut, "did not respond within") {
		t.Fatalf("_board_list should hit generic toolTimeout, got: %s", listOut)
	}

	// Verify classifyTool classifies board/artifact tools properly.
	bt, ref := r.classifyTool("_board_post", `{"board_id":"brd-123"}`)
	if bt != "board" || ref != "brd-123" {
		t.Fatalf("classifyTool = (%q, %q), want (board, brd-123)", bt, ref)
	}
	if defs := BoardToolDefinitions(); len(defs) != 9 {
		t.Fatalf("BoardToolDefinitions len = %d, want 9", len(defs))
	}
}

func TestBoardSafeguardCeiling_HaltsAcrossMCPAndREST(t *testing.T) {
	op := newFakeBoardsOperator(t, "tenant-guard")
	aliceBC := op.clientFor("team-a", "alice", "run-a", "tok-a")
	r := newBoardTestRouter(t, aliceBC)
	r.cfg.Safeguards.MaxBoardCallsPerRun = 2

	// 2 calls allowed via REST.
	for i := range 2 {
		rec := httptest.NewRecorder()
		r.HandleBoards(rec, httptest.NewRequest(http.MethodGet, "/v1/boards", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status = %d, want 200", i+1, rec.Code)
		}
	}

	// 3rd call trips safeguard -> 410 Gone on REST.
	rec3 := httptest.NewRecorder()
	r.HandleBoards(rec3, httptest.NewRequest(http.MethodGet, "/v1/boards", nil))
	if rec3.Code != http.StatusGone {
		t.Fatalf("3rd call status = %d, want 410 Gone: %s", rec3.Code, rec3.Body.String())
	}

	// Subsequent MCP call also sees halted state.
	_, mcpResp := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "board_list", "arguments": map[string]any{}},
	})
	rawRes, _ := json.Marshal(mcpResp.Result)
	if !strings.Contains(string(rawRes), `"isError":true`) || !strings.Contains(string(rawRes), "safeguard") {
		t.Fatalf("expected MCP safeguard error after trip, got %s", string(rawRes))
	}

	// ClaimRun resets board call ceiling and loopDetected for a warm pod's next run.
	r.ClaimRun(WarmRunInput{RunName: "run-a-next"})
	recReset := httptest.NewRecorder()
	r.HandleBoards(recReset, httptest.NewRequest(http.MethodGet, "/v1/boards", nil))
	if recReset.Code != http.StatusOK {
		t.Fatalf("after ClaimRun status = %d, want 200: %s", recReset.Code, recReset.Body.String())
	}
}

func TestPriorRunRefSpendDeltaAggregationAndBudgetWarning(t *testing.T) {
	store := newKeyedCheckpointStore(t)
	store.put(t, checkpointKeyForRun("prior-turn"), 0.50, Message{Role: "user", Content: "turn 1"})
	store.put(t, checkpointKeyForRun("child-prior"), 0.40, Message{Role: "user", Content: "child turn 1"})

	op := newFakeOperator(t, operatorBudget{})
	keyFile := writeKeyFile(t)
	r := newClaimTestRouter(store)
	defer r.cancelFunc()
	r.tokens = NewTokenBroadcaster()
	r.cfg.RunName = testBoardRunName
	r.cfg.RunNamespace = "default"
	r.cfg.OperatorAPIURL = op.srv.URL
	r.cfg.SATokenFile = keyFile
	r.cfg.Budget = &BudgetConfig{MaxUSD: 1.00, WarnAtPercent: 80, OnExceeded: "fail"}

	// Claim a run continuing prior-turn ($0.50). Cumulative spend is $0.50,
	// while THIS run's incremental spend delta starts at $0.00.
	r.ClaimRun(WarmRunInput{RunName: testBoardRunName, PriorRunRef: "prior-turn"})
	if !approx(r.SpendUSD(), 0.50) {
		t.Fatalf("SpendUSD = %v, want 0.50", r.SpendUSD())
	}
	if !approx(r.SpendDeltaUSD(), 0.0) {
		t.Fatalf("SpendDeltaUSD = %v, want 0.0", r.SpendDeltaUSD())
	}

	// Aggregate a child run that resumed child-prior ($0.40) and finished at
	// cumulative $0.75: only the $0.35 delta should be added (pushing parent
	// from $0.50 -> $0.85, crossing the 80% budget warning threshold!).
	r.aggregateChildSpendWithPrior(context.Background(), "0.750000", "child-prior")

	if !approx(r.SpendUSD(), 0.85) {
		t.Fatalf("SpendUSD after child delta = %v, want 0.85 (not 1.25 double-counted)", r.SpendUSD())
	}
	if !approx(r.SpendDeltaUSD(), 0.35) {
		t.Fatalf("SpendDeltaUSD after child delta = %v, want 0.35", r.SpendDeltaUSD())
	}

	// Verify noteBudgetSpendLocked() fired the 80% budget warning!
	eventually(t, "budget warning from child spend aggregation", func() bool {
		for _, p := range op.reported() {
			if strings.HasPrefix(p, "budget ") && strings.Contains(p, `"state":"warning"`) {
				return true
			}
		}
		return false
	})
}

// fakeCallerCheck serves the operator's GET /identity/caller: it accepts the
// tokens in good, refuses those in denied with 403 and everything else with 401.
func fakeCallerCheck(t *testing.T, good, denied []string, calls *atomic.Int32) *BoardClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/identity/caller" {
			http.NotFound(w, req)
			return
		}
		calls.Add(1)
		token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		switch {
		case req.Header.Get(boardRunHeader) != testBoardRunName:
			w.WriteHeader(http.StatusBadRequest)
		case slices.Contains(good, token):
			w.WriteHeader(http.StatusNoContent)
		case slices.Contains(denied, token):
			http.Error(w, "this agent's board policy is isolated", http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return NewBoardClient(srv.URL, "/nonexistent", testBoardRunName)
}

func TestBoardSurfaces_RequireRouterBearerWhenAuthConfigured(t *testing.T) {
	var calls atomic.Int32
	r := newBoardTestRouter(t, fakeCallerCheck(t, []string{"good-token-alice"}, []string{"isolated-token"}, &calls))
	r.cfg.AgentSAName = "agentorca-agent-alice"

	post := func(path, token string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		if strings.HasPrefix(path, "/mcp") {
			r.HandleMCP(rec, req)
		} else {
			r.HandleBoards(rec, req)
		}
		return rec.Code
	}
	for _, path := range []string{"/mcp", "/v1/boards", "/v1/boards/b1/messages"} {
		if got := post(path, ""); got != http.StatusUnauthorized {
			t.Errorf("%s without a bearer: %d, want 401", path, got)
		}
		if got := post(path, "forged"); got != http.StatusUnauthorized {
			t.Errorf("%s with a forged bearer: %d, want 401", path, got)
		}
		if got := post(path, "isolated-token"); got != http.StatusForbidden {
			t.Errorf("%s for an agent the operator refuses: %d, want 403", path, got)
		}
	}
	if got := post("/mcp", "good-token-alice"); got != http.StatusOK {
		t.Errorf("/mcp with the run's token: %d, want 200", got)
	}
	if got := post("/v1/boards", "good-token-alice"); got == http.StatusUnauthorized {
		t.Errorf("/v1/boards with the run's token must pass auth, got %d", got)
	}
	// An accepted bearer is remembered; a refused one is asked about again.
	before := calls.Load()
	post("/mcp", "good-token-alice")
	if got := calls.Load(); got != before {
		t.Errorf("accepted bearer was verified again: %d calls, want %d", got, before)
	}
	post("/mcp", "forged")
	if got := calls.Load(); got != before+1 {
		t.Errorf("refused bearer must not be cached: %d calls, want %d", got, before+1)
	}
	// DELETE /mcp is gated too.
	rec := httptest.NewRecorder()
	r.HandleMCP(rec, httptest.NewRequest(http.MethodDelete, "/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated DELETE /mcp: %d", rec.Code)
	}
}

func TestBoardSurfaces_OpenWithoutConfiguredServiceAccount(t *testing.T) {
	r := newBoardTestRouter(t, nil) // AgentSAName empty: local dev / unit tests
	rec, _ := callMCP(t, r, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if rec.Code != http.StatusOK {
		t.Fatalf("no configured SA must not require a bearer: %d", rec.Code)
	}
}
