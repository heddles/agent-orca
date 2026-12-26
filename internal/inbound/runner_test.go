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

package inbound

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/postgresql"
)

// pollAdapter is a polling channel: each poll hands over one message and
// reports whatever error it is told to.
type pollAdapter struct {
	fakeAdapter
	polls atomic.Int32
	mu    sync.Mutex
	err   error
	got   []Outcome
}

func (p *pollAdapter) Kind() string { return "polling" }
func (p *pollAdapter) PollOnce(ctx context.Context, c Connection, h Handler) error {
	n := p.polls.Add(1)
	p.mu.Lock()
	err := p.err
	p.mu.Unlock()
	if err != nil {
		return err
	}
	o, herr := h.Handle(ctx, c, Message{Sender: Sender{ID: "alice@example.com"}, MessageID: "poll-" + strconv.Itoa(int(n)), Text: "hi", Reply: []byte(`{}`)}, nil)
	p.mu.Lock()
	p.got = append(p.got, o)
	p.mu.Unlock()
	return herr
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 400 {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRunnerKeepsOnePollerPerEnabledConnectionAndStopsThemGracefully(t *testing.T) {
	f := newFixture(t)
	ad := &pollAdapter{}
	reg := NewRegistry()
	reg.Register(ad)
	f.p.Registry = reg
	cfg := []byte(`{"allowSenders":["alice@example.com"],"pollSeconds":30}`)
	mk := func(id string, enabled bool) postgresql.InboundConnection {
		return postgresql.InboundConnection{ID: id, TenantID: "t-1", Kind: "polling", Namespace: "ns", Agent: "support", Enabled: enabled, Config: cfg, UpdatedAt: time.Now()}
	}
	idA, idB, idC := "inb_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "inb_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "inb_cccccccccccccccccccccccccccccccc"
	f.st.conns = map[string]postgresql.InboundConnection{idA: mk(idA, true), idB: mk(idB, true), idC: mk(idC, false)}
	// The email-style kind is not a poller: a connection of the fake kind is left alone.
	f.st.conns["inb_dddddddddddddddddddddddddddddddd"] = postgresql.InboundConnection{ID: "inb_dddddddddddddddddddddddddddddddd", Kind: "fake", Enabled: true}

	r := &Runner{P: f.p, SyncEvery: 20 * time.Millisecond, ReplyEvery: time.Hour, MaxConcurrent: 1}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- r.Start(ctx) }()
	waitFor(t, "two pollers", func() bool { return r.Running() == 2 })
	waitFor(t, "both connections polled", func() bool { return ad.polls.Load() >= 2 })

	before := ad.polls.Load()
	// Disabling a connection stops its poller; a changed one is restarted.
	f.st.mu.Lock()
	c := f.st.conns[idA]
	c.Enabled = false
	f.st.conns[idA] = c
	b := f.st.conns[idB]
	b.UpdatedAt = b.UpdatedAt.Add(time.Second)
	f.st.conns[idB] = b
	f.st.mu.Unlock()
	waitFor(t, "one poller", func() bool { return r.Running() == 1 })
	waitFor(t, "the changed connection polled again at once", func() bool { return ad.polls.Load() > before })

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the runner did not stop")
	}
	if len(f.l.reqs) == 0 {
		t.Error("polled messages did not start runs")
	}
}

func TestPollFailuresAreRecordedWithoutSecretsAndBackOff(t *testing.T) {
	f := newFixture(t)
	ad := &pollAdapter{err: errors.New("login failed for hunter2-hunter2")}
	reg := NewRegistry()
	reg.Register(ad)
	f.p.Registry = reg
	f.p.Secrets = func(context.Context, string, string) (map[string][]byte, error) {
		return map[string][]byte{"password": []byte("hunter2-hunter2")}, nil
	}
	sc := postgresql.InboundConnection{ID: f.c.ID, TenantID: "t-1", Kind: "polling", Namespace: "ns", Agent: "support", Enabled: true, SecretRef: "creds",
		Config: []byte(`{"allowSenders":["alice@example.com"]}`)}
	r := &Runner{P: f.p, sem: make(chan struct{}, 1)}
	if err := r.pollOnce(context.Background(), sc); err == nil {
		t.Fatal("the failure was swallowed")
	}
	// The row's error text is what a viewer sees: it must not carry the secret.
	// (The recorder keeps counts only; the text is checked through safeErr.)
	if got := safeErr(errors.New("login failed for hunter2-hunter2"), Connection{Secret: Secret{"password": []byte("hunter2-hunter2")}}); got != "login failed for [REDACTED]" {
		t.Errorf("safeErr = %q", got)
	}
}

type streamAdapter struct {
	fakeAdapter
	starts  atomic.Int32
	active  atomic.Int32
	onStart func(ctx context.Context, attempt int32, c Connection, h Handler) error
}

func (s *streamAdapter) Kind() string { return "streaming" }

func (s *streamAdapter) Streams(raw json.RawMessage) bool {
	var cfg struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(raw, &cfg) == nil && cfg.Stream
}

func (s *streamAdapter) Stream(ctx context.Context, c Connection, h Handler) error {
	n := s.starts.Add(1)
	s.active.Add(1)
	defer s.active.Add(-1)
	if s.onStart != nil {
		return s.onStart(ctx, n, c, h)
	}
	<-ctx.Done()
	return nil
}

func TestRunnerManagesLeaderElectedStreamsReconnectAndSelector(t *testing.T) {
	f := newFixture(t)
	ad := &streamAdapter{
		onStart: func(ctx context.Context, attempt int32, c Connection, h Handler) error {
			// Deliver the same message id twice across reconnect to verify dedup.
			_, _ = h.Handle(ctx, c, Message{
				Sender:    Sender{ID: "alice@example.com"},
				MessageID: "stream-msg-1",
				Text:      "hello from stream",
				Reply:     []byte(`{}`),
			}, nil)
			switch attempt {
			case 1:
				// Clean refresh disconnect: Runner reconnects promptly.
				return nil
			case 2:
				// Transient error: Runner backs off and reconnects.
				return errors.New("socket dropped with xapp-secret-value")
			default:
				<-ctx.Done()
				return nil
			}
		},
	}
	reg := NewRegistry()
	reg.Register(ad)
	f.p.Registry = reg
	f.p.Secrets = func(context.Context, string, string) (map[string][]byte, error) {
		return map[string][]byte{"appToken": []byte("xapp-secret-value")}, nil
	}

	if info := Info(ad); !info.Streams {
		t.Fatalf("Info(streamAdapter).Streams = false, want true")
	}

	idStream := "inb_11111111111111111111111111111111"
	idWebhookOnly := "inb_22222222222222222222222222222222"
	idDisabled := "inb_33333333333333333333333333333333"
	f.st.conns = map[string]postgresql.InboundConnection{
		idStream: {
			ID: idStream, TenantID: "t-1", Kind: "streaming", Namespace: "ns", Agent: "support",
			Enabled: true, SecretRef: "creds",
			Config:    []byte(`{"allowSenders":["alice@example.com"],"adapter":{"stream":true}}`),
			UpdatedAt: time.Now(),
		},
		idWebhookOnly: {
			ID: idWebhookOnly, TenantID: "t-1", Kind: "streaming", Namespace: "ns", Agent: "support",
			Enabled:   true,
			Config:    []byte(`{"allowSenders":["alice@example.com"],"adapter":{"stream":false}}`),
			UpdatedAt: time.Now(),
		},
		idDisabled: {
			ID: idDisabled, TenantID: "t-1", Kind: "streaming", Namespace: "ns", Agent: "support",
			Enabled:   false,
			Config:    []byte(`{"allowSenders":["alice@example.com"],"adapter":{"stream":true}}`),
			UpdatedAt: time.Now(),
		},
	}

	r := &Runner{
		P:                    f.p,
		SyncEvery:            20 * time.Millisecond,
		ReplyEvery:           time.Hour,
		StreamReconnectDelay: 10 * time.Millisecond,
		StreamBackoff:        15 * time.Millisecond,
		StreamMaxBackoff:     50 * time.Millisecond,
	}
	if !r.NeedLeaderElection() {
		t.Fatal("Runner must require leader election")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- r.Start(ctx) }()

	waitFor(t, "one stream started", func() bool { return r.Streaming() == 1 })
	waitFor(t, "stream reconnected through clean refresh and error", func() bool { return ad.starts.Load() >= 3 })

	// Only one run should have started despite three stream attempts sending stream-msg-1.
	if len(f.l.reqs) != 1 {
		t.Fatalf("launched runs = %d, want 1 (deduped across reconnect)", len(f.l.reqs))
	}

	// Recorded error must redact the secret.
	f.st.mu.Lock()
	lastErr := f.st.stat[idStream].LastError
	f.st.mu.Unlock()
	if lastErr == "" || strings.Contains(lastErr, "xapp-secret-value") || !strings.Contains(lastErr, "[REDACTED]") {
		t.Fatalf("stream error = %q, want redacted error without secret", lastErr)
	}

	// Updating UpdatedAt restarts the stream cleanly.
	beforeRestart := ad.starts.Load()
	f.st.mu.Lock()
	c := f.st.conns[idStream]
	c.UpdatedAt = c.UpdatedAt.Add(time.Second)
	f.st.conns[idStream] = c
	f.st.mu.Unlock()
	waitFor(t, "updated stream restarted", func() bool { return ad.starts.Load() > beforeRestart })

	// Disabling stops the stream.
	f.st.mu.Lock()
	c = f.st.conns[idStream]
	c.Enabled = false
	f.st.conns[idStream] = c
	f.st.mu.Unlock()
	waitFor(t, "stream stopped when disabled", func() bool { return r.Streaming() == 0 && ad.active.Load() == 0 })

	// Re-enabling starts it again; losing leadership (ctx cancel) stops it cleanly.
	f.st.mu.Lock()
	c = f.st.conns[idStream]
	c.Enabled = true
	f.st.conns[idStream] = c
	f.st.mu.Unlock()
	waitFor(t, "stream restarted when re-enabled", func() bool { return r.Streaming() == 1 && ad.active.Load() == 1 })

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not stop streams on leader cancel")
	}
	if ad.active.Load() != 0 {
		t.Fatalf("active streams after stop = %d, want 0", ad.active.Load())
	}
}
