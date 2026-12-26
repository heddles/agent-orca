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

package webex

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPostSendsToRoomAndExplainsRefusals(t *testing.T) {
	f := newFake(t)
	a, c := f.adapter(), conn(t, defaultSettings)

	for _, bad := range []string{"", "bad room", "x"} {
		if err := a.Post(context.Background(), c, bad, "hi", ""); err == nil {
			t.Errorf("Post(%q) succeeded, want error", bad)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("invalid room called API: %+v", f.calls)
	}

	if err := a.Post(context.Background(), c, roomGrp, "Alert header", "**Details** @all"); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0].method != http.MethodPost || f.calls[0].path != pathMessages {
		t.Fatalf("calls = %+v", f.calls)
	}
	b := f.calls[0].body
	md, _ := b["markdown"].(string)
	if b["roomId"] != roomGrp || !strings.HasPrefix(md, "Alert header\n") || strings.Contains(md, "@all") {
		t.Errorf("body = %+v", b)
	}
	if _, threaded := b["parentId"]; threaded {
		t.Errorf("proactive message must not set parentId: %+v", b)
	}

	// 404 gives actionable guidance and never leaks botToken.
	f.script = []func(http.ResponseWriter){nil, func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }}
	err := a.Post(context.Background(), c, roomGrp, "hi", "")
	if err == nil || !strings.Contains(err.Error(), "add the bot to the space") || strings.Contains(err.Error(), botTok) {
		t.Errorf("404 err = %v", err)
	}
}

func TestOpenDirectByEmailAndPersonIDAndMultiPartReuse(t *testing.T) {
	f := newFake(t)
	a, c := f.adapter(), conn(t, defaultSettings)
	var pauses []time.Duration
	a.Pause = func(_ context.Context, d time.Duration) error { pauses = append(pauses, d); return nil }

	// Reject bad emails, bot addresses, and bad ids.
	for _, bad := range []string{"", "short", "bad email@example.com", "Name <ann@example.com>", "other@webex.bot"} {
		if _, err := a.OpenDirect(context.Background(), c, bad); err == nil {
			t.Errorf("OpenDirect(%q) succeeded, want error", bad)
		}
	}

	// Email recipient: first part uses toPersonEmail, subsequent parts reuse returned roomId.
	f.script = []func(http.ResponseWriter){
		func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"id":"m1","roomId":"` + roomDM + `"}`)) },
	}
	place, err := a.OpenDirect(context.Background(), c, "Ann@Example.com")
	if err != nil {
		t.Fatalf("OpenDirect(email): %v", err)
	}
	var longBody strings.Builder
	for i := range 450 {
		fmt.Fprintf(&longBody, "- webex report line %d with payload\n", i)
	}
	if err := a.Post(context.Background(), c, place, "Report", longBody.String()); err != nil {
		t.Fatalf("Post(email DM): %v", err)
	}
	if len(f.calls) < 2 || len(pauses) != len(f.calls)-1 {
		t.Fatalf("calls = %d, pauses = %v", len(f.calls), pauses)
	}
	if f.calls[0].body["toPersonEmail"] != "ann@example.com" || f.calls[0].body["roomId"] != nil {
		t.Errorf("first DM part = %+v", f.calls[0].body)
	}
	if f.calls[1].body["roomId"] != roomDM || f.calls[1].body["toPersonEmail"] != nil {
		t.Errorf("second DM part = %+v, want roomId=%s", f.calls[1].body, roomDM)
	}
	for _, cl := range f.calls {
		md, _ := cl.body["markdown"].(string)
		if len(md) > maxReplyBytes {
			t.Errorf("part exceeded maxReplyBytes: %d", len(md))
		}
	}

	// Person ID recipient uses toPersonId.
	f.calls = nil
	f.script = nil
	placeID, err := a.OpenDirect(context.Background(), c, userID)
	if err != nil {
		t.Fatalf("OpenDirect(personId): %v", err)
	}
	if err := a.Post(context.Background(), c, placeID, "DM by id", ""); err != nil {
		t.Fatalf("Post(personId DM): %v", err)
	}
	if len(f.calls) != 1 || f.calls[0].body["toPersonId"] != userID || f.calls[0].body["markdown"] != "DM by id" {
		t.Errorf("personId call = %+v", f.calls)
	}
}
