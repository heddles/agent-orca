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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	inboundslack "github.com/heddles/agent-orca/internal/inbound/slack"
	"github.com/heddles/agent-orca/internal/redact"
)

const (
	noticeSchemeHTTPS = "https"
	noticeSchemeHTTP  = "http"
)

// Notice is an operational notification (such as a pending approval or workflow
// completion) delivered through a TenantConfig notification channel.
type Notice struct {
	Event   string
	Subject string
	Text    string
	Time    time.Time
}

// Scrub masks known secrets in Subject and Text.
func (n Notice) Scrub(extra *redact.Registry) Notice {
	clean := func(s string) string {
		s = redact.String(s)
		if extra != nil {
			s = extra.String(s)
		}
		return s
	}
	n.Subject = clean(n.Subject)
	n.Text = clean(n.Text)
	return n
}

// SendNotice delivers an operational notice through ch (webhook, slack incoming
// webhook, or smtp) with the same SSRF guard, TLS policy, retries, and secret
// redaction as Send.
func (s *Sender) SendNotice(ctx context.Context, ch *Channel, n Notice) error {
	reg := &redact.Registry{}
	for _, v := range ch.Secrets() {
		reg.Register(v)
	}
	if n.Time.IsZero() {
		n.Time = s.now()
	}
	n = n.Scrub(reg)

	return s.retry(ctx, ch, reg, func(actx context.Context) error {
		switch ch.Type {
		case TypeWebhook, TypeSlack:
			return s.postNotice(actx, ch, n)
		case TypeSMTP:
			return s.smtpSend(actx, ch, noticeMailBody(ch, n))
		}
		return permanent{fmt.Errorf("unknown channel type %q", ch.Type)}
	})
}

func (s *Sender) postNotice(ctx context.Context, ch *Channel, n Notice) error {
	var payload any
	if ch.Type == TypeSlack {
		payload = inboundslack.WebhookPayload(n.Text)
	} else {
		payload = map[string]any{
			"event":   n.Event,
			"subject": oneLine(n.Subject),
			"text":    n.Text,
			"time":    n.Time.UTC().Format(time.RFC3339),
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return permanent{err}
	}
	u, err := url.Parse(ch.URL)
	if err != nil || (u.Scheme != noticeSchemeHTTPS && (u.Scheme != noticeSchemeHTTP || !ch.Insecure)) {
		return permanent{errors.New("the channel's URL must be https unless the channel sets insecure")}
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !ch.AllowPrivate && blocked(ip) {
		return permanent{ErrBlockedAddress}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ch.URL, bytes.NewReader(body))
	if err != nil {
		return permanent{errors.New("the channel's URL is not valid")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agent-orca-notify")
	if ch.Type == TypeWebhook {
		ts := strconv.FormatInt(s.now().Unix(), 10)
		req.Header.Set(TimestampHeader, ts)
		req.Header.Set(SignatureHeader, Sign(ch.SigningKey, ts, body))
	}
	client := &http.Client{
		Timeout: s.timeout(),
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer(ch, s.timeout()).DialContext,
			TLSClientConfig:     s.TLS,
			TLSHandshakeTimeout: s.timeout(),
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return cleanErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
		return fmt.Errorf("the receiver answered %d", resp.StatusCode)
	}
	return permanent{fmt.Errorf("the receiver answered %d", resp.StatusCode)}
}

func noticeMailBody(ch *Channel, n Notice) string {
	subj := oneLine(n.Subject)
	if subj == "" {
		subj = "Agent Orca notification"
	}
	var b strings.Builder
	b.WriteString("From: " + ch.From + "\r\n")
	b.WriteString("To: " + strings.Join(ch.To, ", ") + "\r\n")
	b.WriteString("Subject: " + subj + "\r\n")
	b.WriteString("Date: " + n.Time.UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	b.WriteString(strings.ReplaceAll(strings.ReplaceAll(n.Text, "\r\n", "\n"), "\n", "\r\n"))
	b.WriteString("\r\n")
	return b.String()
}
