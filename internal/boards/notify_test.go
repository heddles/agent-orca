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
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func testNotifier(t *testing.T, n Notifier) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ch, cancel, err := n.Subscribe(ctx, "tnt_a", "b1")
	if err != nil {
		t.Fatal(err)
	}
	other, cancelOther, err := n.Subscribe(ctx, "tnt_b", "b1")
	if err != nil {
		t.Fatal(err)
	}
	defer cancelOther()
	if err := n.Publish(ctx, "tnt_a", Event{BoardID: "b1", Seq: 3, MsgID: "m3"}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-ch:
		if ev.Seq != 3 || ev.MsgID != "m3" {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber not woken")
	}
	select {
	case ev := <-other:
		t.Fatalf("another tenant's subscriber must not be woken: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	cancel() // idempotent
}

func TestMemNotifier(t *testing.T) { testNotifier(t, NewMemNotifier()) }

func TestRedisNotifier(t *testing.T) {
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })
	testNotifier(t, NewRedisNotifier(c))
}

func TestChannelName(t *testing.T) {
	if Channel("tnt_a", "b1") != "board:tnt_a:b1" {
		t.Fatal("channel must be board:<tenant_id>:<board_id>")
	}
}
