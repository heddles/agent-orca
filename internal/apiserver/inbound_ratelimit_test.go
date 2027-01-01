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

package apiserver

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

type alwaysDenyLimiter struct{}

func (alwaysDenyLimiter) Allow(string, int) (time.Duration, bool) {
	return time.Minute, false
}

func TestInboundHTTP_ThrottledStatusByAdapterType(t *testing.T) {
	const throttledOutcome = "throttled"

	// 1. Non-AckFirst synchronous webhook adapter: returns 429 + Retry-After + X-AgentOrca-Outcome.
	f := newInboundFixture(t)
	f.s.inboundPipe.Limiter = alwaysDenyLimiter{}
	v := f.created()
	resp := f.post(v, "Alice@Example.com", "m-throttled-1", "hi")

	if resp.Code != http.StatusTooManyRequests {
		t.Fatalf("sync adapter throttled status = %d, want 429: %s", resp.Code, resp.Body.String())
	}
	if resp.Header().Get("Retry-After") == "" {
		t.Errorf("expected Retry-After header on 429 response")
	}
	if got := resp.Header().Get("X-AgentOrca-Outcome"); got != throttledOutcome {
		t.Errorf("X-AgentOrca-Outcome = %q, want %s", got, throttledOutcome)
	}
	if !strings.Contains(resp.Body.String(), `"throttled"`) {
		t.Errorf("body = %q, want throttled status", resp.Body.String())
	}

	// 2. AckFirst chat adapter (e.g. Slack/chatx): must keep HTTP 200 to prevent
	// platform redelivery storms or disabled event subscriptions.
	cf := newChatFixture(t)
	cf.s.inboundPipe.Limiter = alwaysDenyLimiter{}
	cv := cf.createdChat()
	cresp := cf.post(cv, "shh-token", map[string]string{
		"user": "U1", "team": "T1", "channel": "C1", "id": "cm1", "text": "hello", "mode": "mention",
	})
	if cresp.Code != http.StatusOK {
		t.Fatalf("ack-first adapter throttled status = %d, want 200: %s", cresp.Code, cresp.Body.String())
	}
	if got := cresp.Header().Get("X-AgentOrca-Outcome"); got != throttledOutcome {
		t.Errorf("ack-first X-AgentOrca-Outcome = %q, want %s", got, throttledOutcome)
	}
	if !strings.Contains(cresp.Body.String(), `"throttled"`) {
		t.Errorf("ack-first body = %q, want throttled status", cresp.Body.String())
	}
}
