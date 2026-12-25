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
	"errors"
	"fmt"
	"net/http"
	"strings"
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

// OpenDirect opens (or retrieves) the direct-message channel between the bot
// account and userID via POST /api/v4/channels/direct and returns the 26-char
// channel id accepted by Post.
func (a *Adapter) OpenDirect(ctx context.Context, c inbound.Connection, userID string) (string, error) {
	if !idRe.MatchString(userID) {
		return "", errors.New("user id must be a Mattermost user id (26 lower-case letters and digits)")
	}
	cr, err := ParseCredentials(c.Secret)
	if err != nil {
		return "", err
	}
	bot, err := a.botID(ctx, c.ID, cr)
	if err != nil {
		return "", fmt.Errorf("reading the bot account: %w", err)
	}
	if userID == bot {
		return "", errors.New("cannot open a direct message with the bot itself")
	}
	var ch struct {
		ID string `json:"id"`
	}
	if err := a.do(ctx, cr, http.MethodPost, "/api/v4/channels/direct", []string{bot, userID}, &ch); err != nil {
		return "", fmt.Errorf("opening direct message: %w", postHint(err))
	}
	if !idRe.MatchString(ch.ID) {
		return "", errors.New("opening direct message: the server did not return a valid channel id")
	}
	return ch.ID, nil
}

// Post sends a proactive message or report to a Mattermost channel (or direct
// channel returned by OpenDirect) as the bot account via POST /api/v4/posts.
// Concurrent posts to the same channel are serialized so multi-part reports do
// not interleave.
func (a *Adapter) Post(ctx context.Context, c inbound.Connection, place, header, body string) error {
	if !idRe.MatchString(place) {
		return errors.New("place must be a Mattermost channel id (26 lower-case letters and digits)")
	}
	cr, err := ParseCredentials(c.Secret)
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
		if err := a.do(ctx, cr, http.MethodPost, pathPosts, map[string]string{
			"channel_id": place,
			"message":    text,
		}, nil); err != nil {
			err = postHint(err)
			if i > 0 {
				return fmt.Errorf("only %d of %d messages were posted: %w", i, len(parts), err)
			}
			return fmt.Errorf("posting the message: %w", err)
		}
	}
	return nil
}

func postHint(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	switch {
	case strings.HasSuffix(s, "answered 403"):
		return fmt.Errorf("%w (check that the bot is a member of the channel and has permission to post)", err)
	case strings.HasSuffix(s, "answered 404"):
		return fmt.Errorf("%w (check the channel or user id)", err)
	}
	return err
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
