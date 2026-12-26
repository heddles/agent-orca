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
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/heddles/agent-orca/internal/inbound"
	"github.com/heddles/agent-orca/internal/netguard"
)

const (
	methodConnectionsOpen = "apps.connections.open"

	defaultPingEvery    = 30 * time.Second
	socketPingTimeout   = 10 * time.Second
	socketDialTimeout   = 15 * time.Second
	socketWriteTimeout  = 5 * time.Second
	defaultAckBudget    = 2 * time.Second
	maxSocketAsync      = 32
	socketAsyncWork     = 2 * time.Minute
	socketAsyncTrials   = 3
	maxEnvelopeCache    = 1024
	envelopeCacheWindow = 10 * time.Minute
)

var socketOpenHelp = map[string]string{
	"not_allowed_token_type": "use an App-Level Token (xapp-...) with the connections:write scope, not a bot token",
	"missing_scope":          "add the connections:write scope to the app-level token",
	"invalid_auth":           "check the App-Level Token (xapp-...)",
	"token_revoked":          "generate a new App-Level Token in Basic Information",
}

func validateAppToken(tok string) error {
	if tok == "" {
		return fmt.Errorf("the Secret has no %q key", KeyAppToken)
	}
	if !strings.HasPrefix(tok, "xapp-") {
		return fmt.Errorf("%s must be a Slack App-Level Token starting with xapp-", KeyAppToken)
	}
	return nil
}

// Streams is true when Socket Mode is enabled on the connection: Events API
// connections take HTTP webhooks and have no outbound stream.
func (*Adapter) Streams(raw json.RawMessage) bool {
	c, err := ParseConfig(raw)
	return err == nil && c.SocketMode
}

func (a *Adapter) allowPrivate() bool {
	return a.Client != nil && a.Client.AllowPrivate
}

func (a *Adapter) tlsConfig() *tls.Config {
	if a.Client != nil {
		return a.Client.TLS
	}
	return nil
}

func (a *Adapter) pingEvery() time.Duration {
	if a.PingEvery > 0 {
		return a.PingEvery
	}
	return defaultPingEvery
}

func (a *Adapter) ackBudget() time.Duration {
	if a.AckBudget > 0 {
		return a.AckBudget
	}
	return defaultAckBudget
}

// openSocketURL exchanges the app-level token for a one-time Socket Mode
// WebSocket URL via apps.connections.open. The returned URL carries a secret
// ticket and is never included in errors or logs.
func (a *Adapter) openSocketURL(ctx context.Context, c inbound.Connection) (string, error) {
	token := strings.TrimSpace(c.Secret.Get(KeyAppToken))
	if err := validateAppToken(token); err != nil {
		return "", err
	}
	resp, err := a.api().Do(ctx, http.MethodPost, a.base()+"/"+methodConnectionsOpen, http.Header{
		"Authorization": {"Bearer " + token},
		"Content-Type":  {"application/x-www-form-urlencoded"},
	}, nil)
	if err != nil {
		return "", fmt.Errorf("%s: %w", methodConnectionsOpen, err)
	}
	if resp.Status == http.StatusTooManyRequests {
		return "", fmt.Errorf("%s: Slack asks to wait %s", methodConnectionsOpen, resp.RetryAfter.Round(time.Second))
	}
	if resp.Status != http.StatusOK {
		return "", fmt.Errorf("%s: Slack answered %d", methodConnectionsOpen, resp.Status)
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		URL   string `json:"url"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return "", fmt.Errorf("%s: the answer is not JSON", methodConnectionsOpen)
	}
	if !out.OK {
		code := safeCode(out.Error)
		if help := socketOpenHelp[code]; help != "" {
			return "", fmt.Errorf("%s: %s (%s)", methodConnectionsOpen, code, help)
		}
		return "", fmt.Errorf("%s: %s", methodConnectionsOpen, code)
	}
	if !a.validSocketURL(out.URL) {
		return "", fmt.Errorf("%s: Slack did not return a valid WebSocket URL", methodConnectionsOpen)
	}
	return out.URL, nil
}

func (a *Adapter) validSocketURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if a.allowPrivate() {
		return u.Scheme == "wss" || u.Scheme == "ws"
	}
	if u.Scheme != "wss" || net.ParseIP(u.Hostname()) != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return strings.HasSuffix(host, ".slack.com") || host == "slack.com"
}

func (a *Adapter) wsHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil, // never bypass the SSRF guard via a proxy
			DialContext:         netguard.GuardedDialer(a.allowPrivate(), socketDialTimeout).DialContext,
			TLSClientConfig:     a.tlsConfig(),
			TLSHandshakeTimeout: socketDialTimeout,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type socketFrame struct {
	Type                   string          `json:"type"`
	EnvelopeID             string          `json:"envelope_id"`
	Payload                json.RawMessage `json:"payload"`
	AcceptsResponsePayload bool            `json:"accepts_response_payload"`
	Reason                 string          `json:"reason"`
	RetryAttempt           int             `json:"retry_attempt"`
	RetryReason            string          `json:"retry_reason"`
}

type socketAck struct {
	EnvelopeID string `json:"envelope_id"`
	Payload    any    `json:"payload,omitempty"`
}

type socketCommandPayload struct {
	TeamID    string `json:"team_id"`
	UserID    string `json:"user_id"`
	UserName  string `json:"user_name"`
	ChannelID string `json:"channel_id"`
	TriggerID string `json:"trigger_id"`
	Text      string `json:"text"`
}

// Stream connects to Slack Socket Mode for c and delivers events_api and
// slash_commands envelopes to h until ctx ends or the socket closes.
//
// Returning nil when ctx is still active signals a clean disconnect (such as
// Slack's refresh_requested) so the leader-elected Runner reconnects promptly.
// Returning a non-nil error causes the Runner to record it and back off.
func (a *Adapter) Stream(ctx context.Context, c inbound.Connection, h inbound.Handler) error {
	cfg, err := ParseConfig(c.Config)
	if err != nil {
		return err
	}
	if !cfg.SocketMode {
		return errors.New("socket mode is not enabled on this connection")
	}
	wsURL, err := a.openSocketURL(ctx, c)
	if err != nil {
		return err
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, socketDialTimeout)
	defer dialCancel()
	httpClient := a.wsHTTPClient()
	defer httpClient.CloseIdleConnections()
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("socket mode: could not connect to Slack")
	}
	conn.SetReadLimit(maxBody)

	connCtx, connCancel := context.WithCancel(ctx)
	var closeOnce sync.Once
	closeConn := func(code websocket.StatusCode, reason string) {
		closeOnce.Do(func() {
			connCancel()
			_ = conn.Close(code, reason)
		})
	}
	defer closeConn(websocket.StatusNormalClosure, "closing")

	var writeMu sync.Mutex
	writeAck := func(ack socketAck) {
		if ack.EnvelopeID == "" {
			return
		}
		b, err := json.Marshal(ack)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, cancel := context.WithTimeout(connCtx, socketWriteTimeout)
		defer cancel()
		_ = conn.Write(wctx, websocket.MessageText, b)
	}

	var pingWG sync.WaitGroup
	pingWG.Go(func() {
		t := time.NewTicker(a.pingEvery())
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(connCtx, socketPingTimeout)
				perr := conn.Ping(pctx)
				cancel()
				if perr != nil {
					closeConn(websocket.StatusGoingAway, "ping failed")
					return
				}
			}
		}
	})

	sem := make(chan struct{}, maxSocketAsync)
	var ackWG sync.WaitGroup
	defer func() {
		closeConn(websocket.StatusNormalClosure, "closing")
		pingWG.Wait()
		ackWG.Wait()
	}()

	for {
		msgType, data, err := conn.Read(connCtx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var cerr websocket.CloseError
			if errors.As(err, &cerr) && cerr.Code == websocket.StatusNormalClosure {
				return nil
			}
			return errors.New("socket mode: connection closed")
		}
		if msgType != websocket.MessageText {
			continue
		}
		var frame socketFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "hello":
			continue
		case "disconnect":
			closeConn(websocket.StatusNormalClosure, "disconnect")
			if frame.Reason == "link_disabled" {
				return errors.New("socket mode is disabled on the Slack app")
			}
			// refresh_requested, warning, etc.: clean reconnect with no error backoff.
			return nil
		case "events_api":
			a.handleSocketEventsAPI(connCtx, c, cfg, h, frame, sem, &ackWG, writeAck)
		case "slash_commands":
			a.handleSocketCommand(connCtx, c, cfg, h, frame, sem, &ackWG, writeAck)
		default:
			// Interactive components (buttons/actions) and other frame types are
			// intentionally ignored; acknowledge the envelope so Slack stops retrying.
			writeAck(socketAck{EnvelopeID: frame.EnvelopeID})
		}
	}
}

func (a *Adapter) handleSocketEventsAPI(
	connCtx context.Context, c inbound.Connection, cfg Config, h inbound.Handler,
	frame socketFrame, sem chan struct{}, wg *sync.WaitGroup, writeAck func(socketAck),
) {
	if !a.claimEnvelope(c.ID, frame.EnvelopeID) {
		// Duplicate envelope redelivery: re-ack without re-running the handler.
		writeAck(socketAck{EnvelopeID: frame.EnvelopeID})
		return
	}
	var env envelope
	if err := json.Unmarshal(frame.Payload, &env); err != nil || env.Type != "event_callback" {
		writeAck(socketAck{EnvelopeID: frame.EnvelopeID})
		return
	}
	m, recvErr := a.event(c, cfg, env, len(frame.Payload))
	a.dispatchSocketMessage(connCtx, c, h, frame, m, recvErr, sem, wg, writeAck)
}

func (a *Adapter) handleSocketCommand(
	connCtx context.Context, c inbound.Connection, cfg Config, h inbound.Handler,
	frame socketFrame, sem chan struct{}, wg *sync.WaitGroup, writeAck func(socketAck),
) {
	if !a.claimEnvelope(c.ID, frame.EnvelopeID) {
		writeAck(socketAck{EnvelopeID: frame.EnvelopeID})
		return
	}
	var cmd socketCommandPayload
	if err := json.Unmarshal(frame.Payload, &cmd); err != nil {
		writeAck(socketAck{EnvelopeID: frame.EnvelopeID})
		return
	}
	m, recvErr := a.commandFields(cfg, cmd.TeamID, cmd.UserID, cmd.UserName, cmd.ChannelID, cmd.TriggerID, cmd.Text, len(frame.Payload))
	a.dispatchSocketMessage(connCtx, c, h, frame, m, recvErr, sem, wg, writeAck)
}

// dispatchSocketMessage runs h.Handle with bounded concurrency and acks the
// Socket Mode envelope inside Slack's 3-second deadline. If Handle fails
// transiently within AckBudget, the envelope is left unacknowledged (and
// forgotten from the dedup cache) so Slack retries it; once acknowledged, the
// goroutine retries transient failures up to socketAsyncTrials times.
func (a *Adapter) dispatchSocketMessage(
	connCtx context.Context, c inbound.Connection, h inbound.Handler, frame socketFrame,
	m inbound.Message, recvErr error, sem chan struct{}, wg *sync.WaitGroup, writeAck func(socketAck),
) {
	select {
	case sem <- struct{}{}:
	default:
		// Backpressure: leave unacknowledged so Slack retries later.
		a.forgetEnvelope(c.ID, frame.EnvelopeID)
		return
	}
	type result struct {
		outcome inbound.Outcome
		err     error
	}
	acked := make(chan struct{})
	done := make(chan result, 1)
	wg.Go(func() {
		defer func() { <-sem }()
		bg, cancel := context.WithTimeout(context.WithoutCancel(connCtx), socketAsyncWork)
		defer cancel()
		var res result
		res.outcome, res.err = h.Handle(bg, c, m, recvErr)
		if res.err != nil {
			// If we have not acked yet, fail fast so the envelope stays unacked
			// and Slack retries it. Only retry internally once we already acked.
			select {
			case <-acked:
				for i := 1; i < socketAsyncTrials && bg.Err() == nil; i++ {
					t := time.NewTimer(time.Duration(i) * time.Second)
					select {
					case <-bg.Done():
						t.Stop()
					case <-t.C:
					}
					res.outcome, res.err = h.Handle(bg, c, m, recvErr)
					if res.err == nil {
						break
					}
				}
			default:
			}
		}
		if res.err != nil {
			slog.Error("handling a Slack Socket Mode message", "connection", c.ID, "err", res.err)
		}
		done <- res
	})

	wg.Go(func() {
		t := time.NewTimer(a.ackBudget())
		defer t.Stop()
		var outcome inbound.Outcome
		select {
		case res := <-done:
			if res.err != nil {
				a.forgetEnvelope(c.ID, frame.EnvelopeID)
				return
			}
			outcome = res.outcome
		case <-t.C:
			close(acked)
			outcome = inbound.OutcomeAccepted
		case <-connCtx.Done():
			return
		}
		ack := socketAck{EnvelopeID: frame.EnvelopeID}
		if frame.AcceptsResponsePayload && m.Mode == inbound.ModeCommand {
			if resp := a.AckResponse(m, outcome); resp != nil && len(resp.Body) > 0 {
				ack.Payload = json.RawMessage(resp.Body)
			}
		}
		writeAck(ack)
	})
}

func (a *Adapter) claimEnvelope(connID, envelopeID string) bool {
	if envelopeID == "" {
		return true
	}
	return a.envelopes.claim(connID+"|"+envelopeID, a.now())
}

func (a *Adapter) forgetEnvelope(connID, envelopeID string) {
	if envelopeID == "" {
		return
	}
	a.envelopes.forget(connID + "|" + envelopeID)
}

// envelopeCache deduplicates redelivered Socket Mode envelope_ids in memory
// (complementing the database MessageID ledger, which deduplicates across
// reconnects, leader failovers, and app_mention + message.channels overlap).
type envelopeCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (c *envelopeCache) claim(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]time.Time{}
	}
	cutoff := now.Add(-envelopeCacheWindow)
	if ts, ok := c.seen[key]; ok && ts.After(cutoff) {
		return false
	}
	if len(c.seen) >= maxEnvelopeCache {
		for k, ts := range c.seen {
			if !ts.After(cutoff) {
				delete(c.seen, k)
			}
		}
		// Still full: evict the oldest entry so memory stays strictly bounded.
		if len(c.seen) >= maxEnvelopeCache {
			var oldestKey string
			var oldest time.Time
			for k, ts := range c.seen {
				if oldestKey == "" || ts.Before(oldest) {
					oldestKey, oldest = k, ts
				}
			}
			if oldestKey != "" {
				delete(c.seen, oldestKey)
			}
		}
	}
	c.seen[key] = now
	return true
}

func (c *envelopeCache) forget(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.seen, key)
}
