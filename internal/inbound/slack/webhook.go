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

package slack

import (
	"net/url"
	"strings"

	"github.com/heddles/agent-orca/internal/inbound/chat"
)

var mrkdwnEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// WebhookMessage is the JSON body posted to a Slack incoming webhook.
type WebhookMessage struct {
	Text string `json:"text"`
}

// WebhookPayload wraps Slack mrkdwn text in an incoming-webhook JSON payload.
func WebhookPayload(text string) WebhookMessage {
	return WebhookMessage{Text: text}
}

// EscapeMrkdwn escapes &, < and > for Slack's mrkdwn dialect so arbitrary text
// cannot inject mentions or links.
func EscapeMrkdwn(s string) string {
	return mrkdwnEsc.Replace(s)
}

// SafePlain escapes s for Slack mrkdwn and neutralises @-mentions.
func SafePlain(s string) string {
	return EscapeMrkdwn(chat.BreakMentions(s))
}

// FormatLink renders an http/https URL as a Slack mrkdwn link (<url|label>).
// If rawURL is not a valid http(s) URL, it returns the escaped label or URL as
// plain text instead of a link.
func FormatLink(rawURL, label string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		if label != "" {
			return SafePlain(label)
		}
		return SafePlain(rawURL)
	}
	safeURL := strings.NewReplacer("&", "&amp;", "<", "%3C", ">", "%3E", "|", "%7C", " ", "%20", "\r", "", "\n", "").Replace(rawURL)
	if label == "" {
		return "<" + safeURL + ">"
	}
	safeLabel := SafePlain(strings.NewReplacer("|", "/", "\r", " ", "\n", " ").Replace(label))
	return "<" + safeURL + "|" + safeLabel + ">"
}

// RenderReport formats structured report lines, an optional UI link, and an
// optional output snippet into Slack mrkdwn. Prose lines have &, <, > escaped
// and @-mentions broken; output is wrapped in a fenced code block with &, <, >
// escaped and triple backticks neutralised so it cannot close the fence.
func RenderReport(lines []string, linkURL, linkLabel, output string) string {
	out := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		out = append(out, SafePlain(line))
	}
	if linkURL != "" {
		out = append(out, FormatLink(linkURL, linkLabel))
	}
	t := strings.Join(out, "\n")
	if output != "" {
		t += "\n```" + strings.ReplaceAll(EscapeMrkdwn(output), "```", "'''") + "```"
	}
	return t
}
