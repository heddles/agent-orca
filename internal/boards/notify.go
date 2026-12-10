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

package boards

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/redis/go-redis/v9"
)

// Event announces a stored board message to long-pollers and wake schedulers.
type Event struct {
	BoardID string   `json:"board_id"`
	Seq     int64    `json:"seq"`
	MsgID   string   `json:"msg_id"`
	To      []string `json:"to,omitempty"`
}

// Channel is the pub/sub channel of one board: board:<tenant_id>:<board_id>.
func Channel(tenantID, boardID string) string { return "board:" + tenantID + ":" + boardID }

// Notifier fans board events out to waiting readers. Delivery is best effort:
// readers also poll, so a lost event only delays a reader.
type Notifier interface {
	Publish(ctx context.Context, tenantID string, ev Event) error
	// Subscribe returns a channel that receives events for the board until
	// cancel is called or ctx ends. The channel is never closed by Publish.
	Subscribe(ctx context.Context, tenantID, boardID string) (events <-chan Event, cancel func(), err error)
}

// MemNotifier is an in-process Notifier. With several operator replicas it
// only wakes readers on the replica that stored the message; the others
// notice on their next poll.
type MemNotifier struct {
	mu   sync.Mutex
	subs map[string]map[chan Event]struct{}
}

// NewMemNotifier returns an empty MemNotifier.
func NewMemNotifier() *MemNotifier { return &MemNotifier{subs: map[string]map[chan Event]struct{}{}} }

// Publish delivers ev to every current subscriber of its board without blocking.
func (m *MemNotifier) Publish(_ context.Context, tenantID string, ev Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.subs[Channel(tenantID, ev.BoardID)] {
		select {
		case ch <- ev:
		default: // a full buffer already holds an unread wakeup
		}
	}
	return nil
}

// Subscribe registers a subscriber for one board.
func (m *MemNotifier) Subscribe(ctx context.Context, tenantID, boardID string) (<-chan Event, func(), error) {
	key := Channel(tenantID, boardID)
	ch := make(chan Event, 8)
	m.mu.Lock()
	if m.subs[key] == nil {
		m.subs[key] = map[chan Event]struct{}{}
	}
	m.subs[key][ch] = struct{}{}
	m.mu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.subs[key], ch)
			if len(m.subs[key]) == 0 {
				delete(m.subs, key)
			}
			m.mu.Unlock()
		})
	}
	context.AfterFunc(ctx, cancel)
	return ch, cancel, nil
}

// RedisNotifier publishes board events on Redis pub/sub so every operator
// replica can wake its own long-pollers.
type RedisNotifier struct{ client redis.UniversalClient }

// NewRedisNotifier wraps a Redis client.
func NewRedisNotifier(c redis.UniversalClient) *RedisNotifier { return &RedisNotifier{client: c} }

// Publish sends ev on the board's channel.
func (r *RedisNotifier) Publish(ctx context.Context, tenantID string, ev Event) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return r.client.Publish(ctx, Channel(tenantID, ev.BoardID), b).Err()
}

// Subscribe listens on the board's channel until cancel or ctx end.
func (r *RedisNotifier) Subscribe(ctx context.Context, tenantID, boardID string) (<-chan Event, func(), error) {
	sub := r.client.Subscribe(ctx, Channel(tenantID, boardID))
	// Wait for the server to confirm the subscription so no event published
	// after Subscribe returns is missed.
	if _, err := sub.Receive(ctx); err != nil {
		_ = sub.Close()
		return nil, nil, err
	}
	out := make(chan Event, 8)
	done := make(chan struct{})
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			close(done)
			_ = sub.Close()
		})
	}
	context.AfterFunc(ctx, cancel)
	go func() {
		msgs := sub.Channel()
		for {
			select {
			case <-done:
				return
			case m, ok := <-msgs:
				if !ok {
					return
				}
				var ev Event
				if json.Unmarshal([]byte(m.Payload), &ev) != nil {
					continue
				}
				select {
				case out <- ev:
				default:
				}
			}
		}
	}()
	return out, cancel, nil
}
