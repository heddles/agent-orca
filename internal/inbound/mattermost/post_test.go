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

package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const dmChanID = "dmdmdmdmdmdmdmdmdmdmdmdm12"

func TestPostSendsChannelReportAndExplainsRefusals(t *testing.T) {
	f := newFake(t)
	a, c := adapter(), conn(t, f.srv.URL, settingsDefault)

	// Invalid channel ids are rejected before calling Mattermost.
	for _, bad := range []string{"", "too-short", "UPPERCASE12345678901234567", "chan/inject"} {
		if err := a.Post(context.Background(), c, bad, "hello", ""); err == nil {
			t.Errorf("Post(%q) succeeded, want error", bad)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("invalid place called server: %+v", f.calls)
	}

	if err := a.Post(context.Background(), c, chanID, "Approval needed", ""); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0].method != http.MethodPost || f.calls[0].path != pathPosts {
		t.Fatalf("calls = %+v", f.calls)
	}
	if f.calls[0].body["channel_id"] != chanID || f.calls[0].body["message"] != "Approval needed" {
		t.Errorf("body = %+v", f.calls[0].body)
	}
	if _, threaded := f.calls[0].body["root_id"]; threaded {
		t.Errorf("proactive post must not set root_id: %+v", f.calls[0].body)
	}

	// 403 refusal gets actionable guidance and never leaks botToken.
	f.script = map[int]func(http.ResponseWriter){
		1: func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) },
	}
	err := a.Post(context.Background(), c, chanID, "hello", "")
	if err == nil || !strings.Contains(err.Error(), "member of the channel") || strings.Contains(err.Error(), botTok) {
		t.Errorf("403 err = %v", err)
	}
}

func TestPostSplitsLongReportAndNeutralisesMentions(t *testing.T) {
	f := newFake(t)
	a, c := adapter(), conn(t, f.srv.URL, settingsDefault)
	var pauses []time.Duration
	a.Pause = func(_ context.Context, d time.Duration) error { pauses = append(pauses, d); return nil }

	var body strings.Builder
	body.WriteString("## Summary\n\nPing @all @channel @here\n\n")
	for i := range 600 {
		fmt.Fprintf(&body, "- line %d of mattermost report\n", i)
	}
	body.WriteString("\nEND_MARKER")

	if err := a.Post(context.Background(), c, chanID, "**Digest**", body.String()); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) < 4 || len(pauses) != len(f.calls)-1 || pauses[0] != reportPause {
		t.Fatalf("posts = %d, pauses = %v", len(f.calls), pauses)
	}
	var all strings.Builder
	for _, cl := range f.calls {
		msg, _ := cl.body["message"].(string)
		if utf8.RuneCountInString(msg) > maxReplyChars {
			t.Errorf("part exceeded maxReplyChars: %d", utf8.RuneCountInString(msg))
		}
		all.WriteString(msg + "\n")
	}
	got := all.String()
	if !strings.HasPrefix(got, "**Digest**\n") || !strings.Contains(got, "END_MARKER") {
		t.Errorf("missing header or tail in report")
	}
	if strings.Contains(got, "@all") || strings.Contains(got, "@channel") || strings.Contains(got, "@here") {
		t.Errorf("mention was not neutralised")
	}
}

func TestOpenDirectCreatesDMChannelAndPostsToIt(t *testing.T) {
	var directReq []string
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+botTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/users/me":
			_, _ = w.Write([]byte(`{"id":"` + botID + `","username":"orca","is_bot":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/channels/direct":
			_ = json.Unmarshal(b, &directReq)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + dmChanID + `","type":"D"}`))
		case r.Method == http.MethodPost && r.URL.Path == pathPosts:
			_ = json.Unmarshal(b, &posted)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"post1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a, c := adapter(), conn(t, srv.URL, settingsDefault)

	// Invalid user ids and self-DM are rejected.
	for _, bad := range []string{"", "not-26-chars", "UPPER123456789012345678901"} {
		if _, err := a.OpenDirect(context.Background(), c, bad); err == nil {
			t.Errorf("OpenDirect(%q) succeeded, want error", bad)
		}
	}

	place, err := a.OpenDirect(context.Background(), c, userID)
	if err != nil {
		t.Fatalf("OpenDirect: %v", err)
	}
	if place != dmChanID {
		t.Fatalf("place = %q, want %q", place, dmChanID)
	}
	if len(directReq) != 2 || directReq[0] != botID || directReq[1] != userID {
		t.Fatalf("direct payload = %v, want [%s %s]", directReq, botID, userID)
	}
	if err := a.Post(context.Background(), c, place, "DM notice", ""); err != nil {
		t.Fatalf("Post to DM: %v", err)
	}
	if posted["channel_id"] != dmChanID || posted["message"] != "DM notice" {
		t.Fatalf("posted = %+v", posted)
	}

	// Self-DM is refused.
	if _, err := a.OpenDirect(context.Background(), c, botID); err == nil || !strings.Contains(err.Error(), "bot itself") {
		t.Errorf("self-DM err = %v", err)
	}
}
