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
	"encoding/json"
	"strings"
	"testing"
)

func TestWebhookPayloadMarshalsTextField(t *testing.T) {
	raw, err := json.Marshal(WebhookPayload("hello world"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"text":"hello world"}` {
		t.Fatalf("got %s", raw)
	}
}

func TestRenderReportEscapesNeutralisesMentionsAndFormatsLinkAndOutput(t *testing.T) {
	text := RenderReport(
		[]string{
			"Schedule digest: Failed",
			"Reason: ping @here <!channel> & <bad>",
		},
		"https://ui.example.com/runs/live/team-a/digest-1?a=1&b=2",
		"Open the run",
		"see <@everyone> & ```code```",
	)
	for _, want := range []string{
		"Schedule digest: Failed",
		"&amp;",
		"&lt;\u200b!channel&gt;",
		"&lt;bad&gt;",
		"<https://ui.example.com/runs/live/team-a/digest-1?a=1&amp;b=2|Open the run>",
		"```see &lt;@everyone&gt; &amp; '''code'''```",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("rendered text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "@here") || strings.Contains(text, "<!channel>") {
		t.Errorf("mention was not neutralised:\n%s", text)
	}
	if strings.Contains(text, "<@everyone>") || strings.Count(text, "```") != 2 {
		t.Errorf("output escaped fence or kept mention:\n%s", text)
	}
}

func TestFormatLinkRejectsNonHTTPURLs(t *testing.T) {
	if got := FormatLink("javascript:alert(1)", "click"); got != "click" {
		t.Errorf("FormatLink(javascript) = %q, want %q", got, "click")
	}
	if got := FormatLink("https://example.com/a|b", "x|y"); got != "<https://example.com/a%7Cb|x/y>" {
		t.Errorf("FormatLink(pipe) = %q", got)
	}
}
