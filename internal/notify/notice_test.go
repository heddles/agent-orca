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

package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/redact"
)

func TestSendNoticeWebhookSignedAndScrubbed(t *testing.T) {
	var gotBody []byte
	var gotSig, gotTS string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get(SignatureHeader)
		gotTS = r.Header.Get(TimestampHeader)
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	const signingKey = "super-secret-signing-key-123456"
	const regToken = "xoxb-1234567890-1234567890-abcdefghijklmnopqrstuvwx"
	redact.Register(regToken)
	defer redact.Forget(regToken)
	ch := &Channel{
		Name: "ops-hook", Type: TypeWebhook, URL: srv.URL,
		SigningKey: signingKey, Insecure: true, AllowPrivate: true,
	}
	fixed := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	sender := &Sender{Attempts: 1, Now: func() time.Time { return fixed }}

	err := sender.SendNotice(context.Background(), ch, Notice{
		Event:   "approvals",
		Subject: "Approval needed with " + signingKey,
		Text:    "Please review " + regToken,
	})
	if err != nil {
		t.Fatalf("SendNotice: %v", err)
	}
	if gotTS == "" || gotSig != Sign(signingKey, gotTS, gotBody) {
		t.Fatalf("invalid signature: ts=%q sig=%q", gotTS, gotSig)
	}
	if strings.Contains(string(gotBody), signingKey) || strings.Contains(string(gotBody), "xoxb-") {
		t.Fatalf("secret leaked in webhook payload: %s", gotBody)
	}
	var payload map[string]string
	if err := json.Unmarshal(gotBody, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["event"] != "approvals" {
		t.Errorf("event = %q, want approvals", payload["event"])
	}
}

func TestSendNoticeSlackAndSSRFGuard(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sender := &Sender{Attempts: 1}
	// Blocked by SSRF guard when AllowPrivate is false.
	blockedCh := &Channel{Name: "loopback", Type: TypeSlack, URL: srv.URL, Insecure: true, AllowPrivate: false}
	if err := sender.SendNotice(context.Background(), blockedCh, Notice{Event: "workflows", Text: "done"}); err == nil {
		t.Fatal("expected SSRF block on loopback")
	}

	// Allowed when AllowPrivate is true.
	okCh := &Channel{Name: "slack-hook", Type: TypeSlack, URL: srv.URL, Insecure: true, AllowPrivate: true}
	if err := sender.SendNotice(context.Background(), okCh, Notice{Event: "workflows", Text: "workflow completed"}); err != nil {
		t.Fatalf("SendNotice slack: %v", err)
	}
	if got["text"] != "workflow completed" {
		t.Errorf("slack payload = %+v", got)
	}
}
