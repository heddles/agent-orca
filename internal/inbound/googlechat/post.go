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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/heddles/agent-orca/internal/inbound"
	"github.com/heddles/agent-orca/internal/inbound/chat"
)

var (
	_ inbound.Poster       = (*Adapter)(nil)
	_ inbound.DirectOpener = (*Adapter)(nil)
)

// userRe matches a Google Chat user resource name (users/{digits}).
// App authentication (chat.bot) does not support email aliases on
// spaces:findDirectMessage.
var userRe = regexp.MustCompile(`^users/[0-9]{1,64}$`)

// OpenDirect looks up the existing direct-message space between the Chat app
// and userID via GET /v1/spaces:findDirectMessage (using app authentication
// with the chat.bot scope).
//
// Google Chat does not permit app authentication to call spaces:setup (which
// requires user OAuth or Domain-Wide Delegation), so OpenDirect cannot create a
// brand-new DM space if the user has never messaged or added the app; a 404
// returns an actionable error explaining that prerequisite.
func (a *Adapter) OpenDirect(ctx context.Context, c inbound.Connection, userID string) (string, error) {
	if !userRe.MatchString(userID) {
		return "", errors.New("user id must be a Google Chat user id, like users/123456789012345678901")
	}
	endpoint := a.base() + "/v1/spaces:findDirectMessage?name=" + url.QueryEscape(userID)
	for attempt := range 2 {
		tok, err := a.token(ctx, c)
		if err != nil {
			return "", err
		}
		resp, err := a.api().Do(ctx, http.MethodGet, endpoint, http.Header{
			"Authorization": {"Bearer " + tok.Value()},
			"Accept":        {"application/json"},
		}, nil)
		if err != nil {
			return "", fmt.Errorf("chat api: %w", err)
		}
		switch {
		case resp.Status == http.StatusUnauthorized && attempt == 0:
			a.tokens.Forget(c.ID)
			continue
		case resp.Status == http.StatusNotFound:
			return "", errors.New("chat api: no direct message space exists for this user (Google Chat app authentication cannot create new DM spaces; the user must message the app once first)")
		case resp.Status == http.StatusTooManyRequests:
			return "", fmt.Errorf("chat api: Google asks to wait %s", resp.RetryAfter.Round(time.Second))
		case resp.Status/100 != 2:
			var e struct {
				Error struct {
					Status string `json:"status"`
				} `json:"error"`
			}
			_ = json.Unmarshal(resp.Body, &e)
			return "", fmt.Errorf("chat api: Google answered %d %s", resp.Status, safeCode(e.Error.Status))
		}
		var sp struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(resp.Body, &sp); err != nil || !spaceRe.MatchString(sp.Name) {
			return "", errors.New("chat api: Google did not return a valid space name")
		}
		return sp.Name, nil
	}
	return "", errors.New("chat api: the token was refused")
}

// Post sends a proactive message or report to a Google Chat space (or DM space
// returned by OpenDirect) via POST /v1/{space}/messages using the service
// account's chat.bot token. Concurrent posts to the same space are serialized
// so multi-part reports do not interleave.
func (a *Adapter) Post(ctx context.Context, c inbound.Connection, place, header, body string) error {
	if !spaceRe.MatchString(place) {
		return errors.New("place must be a Google Chat space name, like spaces/AAAAxxxxxxx")
	}
	lock, _ := a.posting.LoadOrStore(c.ID+"/"+place, &sync.Mutex{})
	mu, _ := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	parts := a.reportParts(header, body)
	for i, text := range parts {
		if i > 0 {
			if err := a.pause(ctx, reportPause); err != nil {
				return fmt.Errorf("only %d of %d messages were posted: %w", i, len(parts), err)
			}
		}
		if err := a.post(ctx, c, target{Space: place}, text); err != nil {
			if i > 0 {
				return fmt.Errorf("only %d of %d messages were posted: %w", i, len(parts), err)
			}
			return err
		}
	}
	return nil
}

func (a *Adapter) reportParts(header, body string) []string {
	caps := a.Capabilities()
	caps.MaxReplyParts = maxReportParts
	parts := chat.Render(body, caps)
	if header == "" {
		return parts
	}
	if len(parts) > 0 && utf8.RuneCountInString(header)+1+utf8.RuneCountInString(parts[0]) <= caps.MaxReplyChars {
		parts[0] = header + "\n" + parts[0]
		return parts
	}
	return append([]string{header}, parts...)
}

func (a *Adapter) pause(ctx context.Context, d time.Duration) error {
	if a.Pause != nil {
		return a.Pause(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
