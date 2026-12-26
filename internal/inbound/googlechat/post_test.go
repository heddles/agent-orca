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

package googlechat

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestPostSendsToSpaceAndSplitsReports(t *testing.T) {
	w := newWorld(t)
	a := w.adapter()
	var pauses []time.Duration
	a.Pause = func(_ context.Context, d time.Duration) error { pauses = append(pauses, d); return nil }
	c := w.conn(t, `{"allowSenders":["`+userName+`"]}`, `{"audienceType":"projectNumber","audience":"`+project+`"}`)

	for _, bad := range []string{"", "AAAAspace1", "spaces/bad/extra", "spaces/has space"} {
		if err := a.Post(context.Background(), c, bad, "hi", ""); err == nil {
			t.Errorf("Post(%q) succeeded, want error", bad)
		}
	}
	if len(w.calls) != 0 {
		t.Fatalf("invalid space called API: %+v", w.calls)
	}

	var body strings.Builder
	body.WriteString("## Summary\n\nPing <users/all> @all\n\n")
	for i := range 600 {
		fmt.Fprintf(&body, "- google chat line %d\n", i)
	}
	body.WriteString("\nFINAL_LINE")

	if err := a.Post(context.Background(), c, spaceName, "*Digest*", body.String()); err != nil {
		t.Fatal(err)
	}
	if len(w.calls) < 4 || len(pauses) != len(w.calls)-1 || pauses[0] != reportPause {
		t.Fatalf("calls = %d, pauses = %v", len(w.calls), pauses)
	}
	var all strings.Builder
	for _, cl := range w.calls {
		if cl.path != "/v1/"+spaceName+"/messages" || cl.query != "" {
			t.Errorf("unexpected endpoint: %s?%s", cl.path, cl.query)
		}
		if _, threaded := cl.body["thread"]; threaded {
			t.Errorf("proactive post must not set thread: %+v", cl.body)
		}
		txt, _ := cl.body["text"].(string)
		if utf8.RuneCountInString(txt) > maxReplyChars {
			t.Errorf("part too long: %d", utf8.RuneCountInString(txt))
		}
		all.WriteString(txt + "\n")
	}
	got := all.String()
	if !strings.HasPrefix(got, "*Digest*\n") || !strings.Contains(got, "FINAL_LINE") {
		t.Errorf("missing header or tail")
	}
	if strings.Contains(got, "<users/all>") || strings.Contains(got, "@all") {
		t.Errorf("mention survived")
	}
}

func TestOpenDirectFindsExistingDMSpaceAndExplainsNotFound(t *testing.T) {
	w := newWorld(t)
	a := w.adapter()
	c := w.conn(t, `{"allowSenders":["`+userName+`"]}`, `{"audienceType":"projectNumber","audience":"`+project+`"}`)

	// Email aliases and non-user ids are rejected before calling Google.
	for _, bad := range []string{"", "123456", "users/ann@example.com", "spaces/AAAA1"} {
		if _, err := a.OpenDirect(context.Background(), c, bad); err == nil {
			t.Errorf("OpenDirect(%q) succeeded, want error", bad)
		}
	}
	if len(w.calls) != 0 {
		t.Fatalf("invalid user ids called API: %+v", w.calls)
	}

	const dmSpace = "spaces/AAAAdm001"
	w.script = []func(http.ResponseWriter){
		// 1. 401 -> token refresh retry.
		func(rw http.ResponseWriter) { rw.WriteHeader(http.StatusUnauthorized) },
		// 2. Retry succeeds and returns the existing DM space.
		func(rw http.ResponseWriter) {
			_, _ = rw.Write([]byte(`{"name":"` + dmSpace + `","spaceType":"DIRECT_MESSAGE"}`))
		},
		// 3. Post to DM space succeeds.
		nil,
		// 4. 404 when no DM space exists yet -> actionable explanation.
		func(rw http.ResponseWriter) {
			rw.WriteHeader(http.StatusNotFound)
			_, _ = rw.Write([]byte(`{"error":{"status":"NOT_FOUND"}}`))
		},
	}

	place, err := a.OpenDirect(context.Background(), c, userName)
	if err != nil {
		t.Fatalf("OpenDirect: %v", err)
	}
	if place != dmSpace {
		t.Fatalf("place = %q, want %q", place, dmSpace)
	}
	if w.tokHits.Load() != 2 {
		t.Errorf("token fetches = %d, want 2 (initial + 401 refresh)", w.tokHits.Load())
	}
	if w.calls[1].path != "/v1/spaces:findDirectMessage" || w.calls[1].query != "name=users%2F111122223333444455556" {
		t.Errorf("findDirectMessage call = %+v", w.calls[1])
	}

	if err := a.Post(context.Background(), c, place, "Approval needed", ""); err != nil {
		t.Fatalf("Post to DM: %v", err)
	}
	if w.calls[2].path != "/v1/"+dmSpace+"/messages" || w.calls[2].body["text"] != "Approval needed" {
		t.Errorf("DM post call = %+v", w.calls[2])
	}

	if _, err := a.OpenDirect(context.Background(), c, userName); err == nil || !strings.Contains(err.Error(), "message the app once first") {
		t.Errorf("404 err = %v, want actionable app-auth DM caveat", err)
	}
}
