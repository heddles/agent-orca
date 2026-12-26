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

package slack

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/heddles/agent-orca/internal/inbound"
	"github.com/heddles/agent-orca/internal/inbound/chat"
)

const appTok = "xapp-1-A0123-0000-secret"

type fakeHandler struct {
	mu      sync.Mutex
	msgs    []inbound.Message
	errs    []error
	outcome inbound.Outcome
	retErr  error
	delay   time.Duration
}

func (f *fakeHandler) Handle(ctx context.Context, _ inbound.Connection, m inbound.Message, recvErr error) (inbound.Outcome, error) {
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return inbound.OutcomeFailed, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, m)
	f.errs = append(f.errs, recvErr)
	if f.retErr != nil {
		return inbound.OutcomeFailed, f.retErr
	}
	if f.outcome != "" {
		return f.outcome, nil
	}
	return inbound.OutcomeStarted, nil
}

func (f *fakeHandler) snapshot() ([]inbound.Message, []error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	msgs := append([]inbound.Message(nil), f.msgs...)
	errs := append([]error(nil), f.errs...)
	return msgs, errs
}

func socketConn(t *testing.T) inbound.Connection {
	t.Helper()
	c := conn(t, defaultSettings)
	c.Config = json.RawMessage(`{"teamId":"` + team + `","socketMode":true}`)
	c.Secret = inbound.Secret{
		KeyBotToken: []byte(botTok),
		KeyAppToken: []byte(appTok),
	}
	return c
}

type fakeSocketSlack struct {
	srv      *httptest.Server
	wsURL    string
	openAuth []string
	onWS     func(ctx context.Context, conn *websocket.Conn, connNum int)
	wsCount  atomic.Int32
	mu       sync.Mutex
	openResp string
}

func newFakeSocketSlack(t *testing.T, onWS func(ctx context.Context, conn *websocket.Conn, connNum int)) *fakeSocketSlack {
	t.Helper()
	f := &fakeSocketSlack{onWS: onWS}
	mux := http.NewServeMux()
	mux.HandleFunc("/apps.connections.open", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.openAuth = append(f.openAuth, r.Header.Get("Authorization"))
		custom := f.openResp
		wsURL := f.wsURL
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if custom != "" {
			_, _ = w.Write([]byte(custom))
			return
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "url": wsURL})
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/auth.test", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OAuth-Scopes", "chat:write,app_mentions:read,reactions:write")
		_, _ = w.Write([]byte(`{"ok":true,"team":"Acme","team_id":"` + team + `","user":"agent","user_id":"UBOT","bot_id":"BBOT"}`))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		n := int(f.wsCount.Add(1))
		if f.onWS != nil {
			f.onWS(r.Context(), c, n)
		}
	})
	f.srv = httptest.NewServer(mux)
	f.wsURL = "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/ws?ticket=secret-ticket-123"
	t.Cleanup(f.srv.Close)
	return f
}

func readAck(t *testing.T, ctx context.Context, conn *websocket.Conn) map[string]any {
	t.Helper()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("reading ack: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("ack JSON: %v (%s)", err, data)
	}
	return out
}

func TestSocketModeEventsCommandsDedupAndInteractiveIgnored(t *testing.T) {
	var acksMu sync.Mutex
	var acks []map[string]any
	doneCh := make(chan struct{})

	srv := newFakeSocketSlack(t, func(ctx context.Context, ws *websocket.Conn, _ int) {
		send := func(v any) {
			b, _ := json.Marshal(v)
			if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
				t.Errorf("ws write: %v", err)
			}
		}
		// 1. Hello frame (no ack expected).
		send(map[string]any{"type": "hello", "num_connections": 1})

		// 2. events_api app_mention.
		evPayload := json.RawMessage(eventBody(map[string]any{
			"type": "app_mention", "user": "U1", "channel": "C1", "ts": ts1, "text": "<@UBOT> check status",
		}, nil))
		send(map[string]any{
			"type":        "events_api",
			"envelope_id": "env-1",
			"payload":     evPayload,
		})
		ack1 := readAck(t, ctx, ws)

		// 3. Duplicate delivery of the exact same envelope_id: re-acked, NOT re-handled.
		send(map[string]any{
			"type":          "events_api",
			"envelope_id":   "env-1",
			"retry_attempt": 1,
			"payload":       evPayload,
		})
		ackDup := readAck(t, ctx, ws)

		// 4. slash_commands with accepts_response_payload=true -> ephemeral response in ack.
		send(map[string]any{
			"type":                     "slash_commands",
			"envelope_id":              "env-cmd-1",
			"accepts_response_payload": true,
			"payload": map[string]any{
				"team_id":    team,
				"user_id":    "U2",
				"user_name":  "bob",
				"channel_id": "C2",
				"trigger_id": "trig-1",
				"text":       "summarise incidents",
			},
		})
		ackCmd := readAck(t, ctx, ws)

		// 5. Interactive button payload: explicitly ignored (no approval buttons), still acked.
		send(map[string]any{
			"type":        "interactive",
			"envelope_id": "env-btn-1",
			"payload":     map[string]any{"type": "block_actions", "actions": []any{map[string]any{"action_id": "approve"}}},
		})
		ackBtn := readAck(t, ctx, ws)

		acksMu.Lock()
		acks = append(acks, ack1, ackDup, ackCmd, ackBtn)
		acksMu.Unlock()

		// 6. Server-requested refresh disconnect -> clean nil return for prompt reconnect.
		send(map[string]any{"type": "disconnect", "reason": "refresh_requested"})
		close(doneCh)
	})

	a := adapter(srv.srv.URL)
	a.PingEvery = time.Hour
	c := socketConn(t)
	h := &fakeHandler{outcome: inbound.OutcomeStarted}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Stream(ctx, c, h); err != nil {
		t.Fatalf("Stream returned error on refresh_requested: %v", err)
	}
	<-doneCh

	// apps.connections.open must authenticate with the xapp- app token.
	if len(srv.openAuth) != 1 || srv.openAuth[0] != "Bearer "+appTok {
		t.Fatalf("open auth = %v, want Bearer %s", srv.openAuth, appTok)
	}

	msgs, errs := h.snapshot()
	if len(msgs) != 2 {
		t.Fatalf("handled %d messages, want 2 (mention + slash command; duplicate & interactive skipped): %+v", len(msgs), msgs)
	}
	if errs[0] != nil || msgs[0].Mode != inbound.ModeMention || msgs[0].Text != "check status" || msgs[0].MessageID != team+":C1:"+ts1 {
		t.Errorf("msg[0] = %+v (err=%v)", msgs[0], errs[0])
	}
	if errs[1] != nil || msgs[1].Mode != inbound.ModeCommand || msgs[1].Text != "summarise incidents" || msgs[1].MessageID != "cmd:"+team+":trig-1" {
		t.Errorf("msg[1] = %+v (err=%v)", msgs[1], errs[1])
	}

	acksMu.Lock()
	defer acksMu.Unlock()
	if len(acks) != 4 {
		t.Fatalf("acks = %+v", acks)
	}
	if acks[0]["envelope_id"] != "env-1" || acks[1]["envelope_id"] != "env-1" {
		t.Errorf("event acks = %+v", acks[:2])
	}
	cmdPayload, _ := acks[2]["payload"].(map[string]any)
	if acks[2]["envelope_id"] != "env-cmd-1" || cmdPayload == nil || cmdPayload["response_type"] != "ephemeral" {
		t.Errorf("slash command ack = %+v, want ephemeral payload", acks[2])
	}
	if acks[3]["envelope_id"] != "env-btn-1" || acks[3]["payload"] != nil {
		t.Errorf("interactive ack = %+v, want plain ack without payload", acks[3])
	}
}

func TestSocketModeDisconnectLinkDisabledReturnsError(t *testing.T) {
	srv := newFakeSocketSlack(t, func(ctx context.Context, ws *websocket.Conn, _ int) {
		b, _ := json.Marshal(map[string]any{"type": "disconnect", "reason": "link_disabled"})
		_ = ws.Write(ctx, websocket.MessageText, b)
	})
	a := adapter(srv.srv.URL)
	a.PingEvery = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := a.Stream(ctx, socketConn(t), &fakeHandler{})
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("err = %v, want link_disabled error", err)
	}
}

func TestSocketModeSelectorReceiveTestCompleteConfigAndURLValidation(t *testing.T) {
	srv := newFakeSocketSlack(t, nil)
	a := adapter(srv.srv.URL)

	// StreamSelector distinguishes Events API vs Socket Mode.
	if a.Streams(json.RawMessage(`{"teamId":"` + team + `"}`)) {
		t.Error("Events API config should not stream")
	}
	if !a.Streams(json.RawMessage(`{"teamId":"` + team + `","socketMode":true}`)) {
		t.Error("Socket Mode config should stream")
	}

	// Receive returns ErrNotReceiving for Socket Mode connections (HTTP 404).
	_, err := a.Receive(context.Background(), socketConn(t), httptest.NewRequest(http.MethodPost, "/", nil))
	if !errors.Is(err, inbound.ErrNotReceiving) {
		t.Fatalf("Receive on socket mode = %v, want ErrNotReceiving", err)
	}

	// CompleteConfig auto-enables socketMode when appToken is provided without signingSecret.
	cAuto := conn(t, defaultSettings)
	cAuto.Config = nil
	cAuto.Secret = inbound.Secret{KeyBotToken: []byte(botTok), KeyAppToken: []byte(appTok)}
	filled, err := a.CompleteConfig(context.Background(), cAuto)
	if err != nil {
		t.Fatalf("CompleteConfig auto socketMode: %v", err)
	}
	cfg, err := ParseConfig(filled)
	if err != nil || !cfg.SocketMode || cfg.TeamID != team {
		t.Fatalf("filled = %s (%v), want socketMode=true and teamId=%s", filled, err, team)
	}

	// CompleteConfig refuses a bad appToken prefix without echoing the token.
	cBad := socketConn(t)
	cBad.Secret = inbound.Secret{KeyBotToken: []byte(botTok), KeyAppToken: []byte("xoxb-wrong-secret")}
	if _, err := a.CompleteConfig(context.Background(), cBad); err == nil || strings.Contains(err.Error(), "xoxb-wrong-secret") {
		t.Fatalf("bad appToken err = %v", err)
	}

	// Test() checks both auth.test and apps.connections.open without leaking ticket URL or tokens.
	rep := a.Test(context.Background(), socketConn(t))
	if !rep.OK || rep.Details["socketMode"] != "ready" || rep.Details["delivery"] != "socket_mode" {
		t.Fatalf("Test(socketMode) = %+v", rep)
	}
	dump, _ := json.Marshal(rep)
	if strings.Contains(string(dump), appTok) || strings.Contains(string(dump), botTok) || strings.Contains(string(dump), "secret-ticket-123") {
		t.Fatalf("Test report leaked secret or ticket URL: %s", dump)
	}

	// Production adapter (AllowPrivate=false) refuses non-Slack or plain ws:// WebSocket URLs.
	prod := &Adapter{Client: &chat.Client{AllowPrivate: false}}
	for _, badURL := range []string{
		"ws://wss-primary.slack.com/link/?ticket=1",
		"wss://evil.example.com/link/?ticket=1",
		"wss://127.0.0.1/link/?ticket=1",
		"https://wss-primary.slack.com/link/?ticket=1",
	} {
		if prod.validSocketURL(badURL) {
			t.Errorf("validSocketURL(%q) = true, want false", badURL)
		}
	}
	if !prod.validSocketURL("wss://wss-primary.slack.com/link/?ticket=abc") {
		t.Error("validSocketURL rejected real Slack wss URL")
	}

	// apps.connections.open error gives actionable help without leaking appToken.
	srv.mu.Lock()
	srv.openResp = `{"ok":false,"error":"not_allowed_token_type"}`
	srv.mu.Unlock()
	repFail := a.Test(context.Background(), socketConn(t))
	if repFail.OK || !strings.Contains(repFail.Error, "connections:write") || strings.Contains(repFail.Error, appTok) {
		t.Fatalf("Test(bad open) = %+v", repFail)
	}
}

func TestSocketModeTransientHandlerErrorIsNotAckedAndRetrySucceeds(t *testing.T) {
	var attempts atomic.Int32
	firstFailed := make(chan struct{})
	srv := newFakeSocketSlack(t, func(ctx context.Context, ws *websocket.Conn, _ int) {
		send := func(v any) {
			b, _ := json.Marshal(v)
			_ = ws.Write(ctx, websocket.MessageText, b)
		}
		ackCh := make(chan map[string]any, 4)
		go func() {
			for {
				_, data, err := ws.Read(ctx)
				if err != nil {
					return
				}
				var out map[string]any
				if json.Unmarshal(data, &out) == nil {
					ackCh <- out
				}
			}
		}()

		evPayload := json.RawMessage(eventBody(map[string]any{
			"type": "app_mention", "user": "U1", "channel": "C1", "ts": ts1, "text": "<@UBOT> retry me",
		}, nil))
		send(map[string]any{"type": "events_api", "envelope_id": "env-retry", "payload": evPayload})

		// Wait until the first Handle attempt has failed, then confirm no ack arrived.
		<-firstFailed
		select {
		case got := <-ackCh:
			t.Errorf("transient failure inside AckBudget was acked: %+v", got)
		case <-time.After(80 * time.Millisecond):
		}

		// Retry with the same envelope_id now succeeds (was forgotten on failure) and gets acked.
		send(map[string]any{"type": "events_api", "envelope_id": "env-retry", "retry_attempt": 1, "payload": evPayload})
		select {
		case ack := <-ackCh:
			if ack["envelope_id"] != "env-retry" {
				t.Errorf("retry ack = %+v", ack)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("timed out waiting for retry ack")
		}
		send(map[string]any{"type": "disconnect", "reason": "refresh_requested"})
	})

	a := adapter(srv.srv.URL)
	a.PingEvery = time.Hour
	a.AckBudget = 300 * time.Millisecond

	h := handlerFunc(func(_ context.Context, _ inbound.Connection, _ inbound.Message, _ error) (inbound.Outcome, error) {
		if attempts.Add(1) == 1 {
			defer close(firstFailed)
			return inbound.OutcomeFailed, errors.New("temporary db outage")
		}
		return inbound.OutcomeStarted, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Stream(ctx, socketConn(t), h); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("handler attempts = %d, want 2", attempts.Load())
	}
}

type handlerFunc func(context.Context, inbound.Connection, inbound.Message, error) (inbound.Outcome, error)

func (f handlerFunc) Handle(ctx context.Context, c inbound.Connection, m inbound.Message, err error) (inbound.Outcome, error) {
	return f(ctx, c, m, err)
}

func TestEnvelopeCacheBoundsMemoryAndExpires(t *testing.T) {
	var cache envelopeCache
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	if !cache.claim("c1|e1", now) {
		t.Fatal("first claim should succeed")
	}
	if cache.claim("c1|e1", now.Add(time.Minute)) {
		t.Fatal("duplicate within window should be refused")
	}
	cache.forget("c1|e1")
	if !cache.claim("c1|e1", now.Add(time.Minute)) {
		t.Fatal("claim after forget should succeed")
	}
	if !cache.claim("c1|e1", now.Add(envelopeCacheWindow+2*time.Minute)) {
		t.Fatal("claim after TTL expiry should succeed")
	}
}
