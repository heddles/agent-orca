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
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/heddles/agent-orca/internal/inbound"
	"github.com/heddles/agent-orca/internal/inbound/chat"
)

var (
	_ inbound.Poster       = (*Adapter)(nil)
	_ inbound.DirectOpener = (*Adapter)(nil)
)

const (
	// Webex has no separate endpoint to create a 1:1 direct room (POST /v1/rooms
	// creates group spaces only); instead, POST /v1/messages implicitly opens or
	// reuses the 1:1 space when given toPersonEmail or toPersonId. OpenDirect
	// validates the recipient and returns a typed handle that Post sends via the
	// matching Webex field.
	directEmailPrefix  = "toPersonEmail:"
	directPersonPrefix = "toPersonId:"
)

// OpenDirect validates a Webex recipient (email address or Webex personId) and
// returns a typed destination handle accepted by Post, which delivers the 1:1
// direct message via POST /v1/messages (toPersonEmail / toPersonId).
func (a *Adapter) OpenDirect(_ context.Context, c inbound.Connection, userID string) (string, error) {
	if strings.TrimSpace(c.Secret.Get(KeyBotToken)) == "" {
		return "", errNoToken
	}
	userID = strings.TrimSpace(userID)
	if strings.Contains(userID, "@") {
		email, err := parseRecipientEmail(userID)
		if err != nil {
			return "", err
		}
		return directEmailPrefix + email, nil
	}
	if idRe.MatchString(userID) {
		return directPersonPrefix + userID, nil
	}
	return "", errors.New("user id must be a Webex email address or person id")
}

func parseRecipientEmail(raw string) (string, error) {
	if raw == "" || len(raw) > 254 || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return "", errors.New("user id must be a valid Webex email address")
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Address != raw {
		return "", errors.New("user id must be a valid Webex email address")
	}
	email := strings.ToLower(addr.Address)
	if strings.HasSuffix(email, "@webex.bot") {
		return "", errors.New("cannot open a direct message with a bot")
	}
	return email, nil
}

// Post sends a proactive message or report to a Webex roomId (or a direct
// recipient handle returned by OpenDirect) via POST /v1/messages. Messages are
// split to Webex's 7439-byte limit with mentions neutralised. When posting a
// multi-part DM, if Webex returns the resolved roomId on the first part, later
// parts reuse it so the report stays in the same 1:1 space.
func (a *Adapter) Post(ctx context.Context, c inbound.Connection, place, header, body string) error {
	field, val, err := parsePostTarget(place)
	if err != nil {
		return err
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
		var out struct {
			RoomID string `json:"roomId"`
		}
		if err := a.call(ctx, c, http.MethodPost, pathMessages, map[string]string{
			field:      val,
			"markdown": text,
		}, &out); err != nil {
			err = postHint(err)
			if i > 0 {
				return fmt.Errorf("only %d of %d messages were posted: %w", i, len(parts), err)
			}
			return err
		}
		if field != fieldRoomID && idRe.MatchString(out.RoomID) {
			field, val = fieldRoomID, out.RoomID
		}
	}
	return nil
}

func parsePostTarget(place string) (field, val string, err error) {
	switch {
	case strings.HasPrefix(place, directEmailPrefix):
		email, err := parseRecipientEmail(strings.TrimPrefix(place, directEmailPrefix))
		if err != nil {
			return "", "", err
		}
		return "toPersonEmail", email, nil
	case strings.HasPrefix(place, directPersonPrefix):
		id := strings.TrimPrefix(place, directPersonPrefix)
		if !idRe.MatchString(id) {
			return "", "", errors.New("person id is not a valid Webex id")
		}
		return "toPersonId", id, nil
	default:
		if !idRe.MatchString(place) {
			return "", "", errors.New("place must be a Webex room id")
		}
		return fieldRoomID, place, nil
	}
}

func postHint(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	switch {
	case strings.HasSuffix(s, "answered 403"):
		return fmt.Errorf("%w (add the bot to the space or check permissions)", err)
	case strings.HasSuffix(s, "answered 404"):
		return fmt.Errorf("%w (check the space id or recipient, and add the bot to the space)", err)
	}
	return err
}

func (a *Adapter) reportParts(header, body string) []string {
	caps := a.Capabilities()
	caps.MaxReplyParts = maxReportParts
	parts := chat.RenderBytes(body, caps, maxReplyBytes)
	if header == "" {
		return parts
	}
	if len(parts) > 0 && len(header)+1+len(parts[0]) <= maxReplyBytes {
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
