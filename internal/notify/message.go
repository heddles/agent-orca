package notify

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heddles/agent-orca/internal/redact"
)

// MaxOutput is the most characters of a run's output, or of a reason, that a
// message to a channel of the tenant carries. A report through a chat app
// carries all of the output (Report).
const MaxOutput = 2000

// shortened ends text that was cut to MaxOutput, so a reader knows.
const shortened = "…\n[Shortened. The full output is on the run.]"

// Message is what a notification says.
type Message struct {
	Schedule  string
	Namespace string
	Agent     string
	// Outcome is Succeeded, Failed, Skipped or BreakerOpen.
	Outcome string
	// Run is empty for Skipped and BreakerOpen, which are about the schedule.
	Run      string
	Duration time.Duration
	// CostUSD is the run's spend, as the run reports it.
	CostUSD string
	// Link opens the run in the UI. Empty when the operator does not know the
	// UI's address.
	Link string
	// Reason is why a run failed, or why the schedule stopped.
	Reason string
	// Output is the run's output. Set it only when the schedule asks for it.
	Output string
	Time   time.Time
}

// Scrub returns m with Reason and Output made safe to send: known secrets
// (the channel's own and anything registered with internal/redact) masked, then
// cut to MaxOutput characters. Masking comes first so a secret cut in half
// cannot slip past it.
func (m Message) Scrub(extra *redact.Registry) Message {
	m = m.mask(extra)
	m.Reason = truncate(m.Reason, MaxOutput)
	m.Output = truncate(m.Output, MaxOutput)
	return m
}

// mask hides the known secrets in the reason and the output.
func (m Message) mask(extra *redact.Registry) Message {
	clean := func(s string) string {
		s = redact.String(s)
		if extra != nil {
			s = extra.String(s)
		}
		return s
	}
	m.Reason = clean(m.Reason)
	m.Output = clean(m.Output)
	return m
}

// Report prepares the message for a chat app, which can post as many messages
// as it takes: lines are the plain-text facts about the run (without the link),
// link is the optional UI URL, and output is all of the run's output, still in
// Markdown, for the chat adapter to format. Known secrets are masked in both
// Reason and Output; Reason is truncated to MaxOutput. Neither lines nor output
// is platform-escaped: the caller or chat adapter must render and neutralise
// mentions for its platform.
func (m Message) Report(extra *redact.Registry) (lines []string, link, output string) {
	m = m.mask(extra)
	m.Reason = truncate(m.Reason, MaxOutput)
	output, m.Output = m.Output, ""
	return m.factLines(), m.Link, output
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + shortened
}

func (m Message) subject() string {
	what := m.Outcome
	switch m.Outcome {
	case "BreakerOpen":
		what = "stopped after repeated failures"
	case "Skipped":
		what = "skipped: spend cap reached"
	}
	return oneLine(fmt.Sprintf("Schedule %s: %s", m.Schedule, what))
}

// factLines are the plain-text summary lines without the Link line.
func (m Message) factLines() []string {
	out := []string{m.subject()}
	add := func(k, v string) {
		if v != "" {
			out = append(out, k+": "+oneLine(v))
		}
	}
	add("Agent", m.Agent)
	add("Run", m.Run)
	if m.Duration > 0 {
		add("Duration", m.Duration.Round(time.Second).String())
	}
	if m.CostUSD != "" {
		add("Cost", "$"+m.CostUSD)
	}
	add("Reason", m.Reason)
	return out
}

// lines is the message as plain text.
func (m Message) lines() []string {
	out := m.factLines()
	if m.Link != "" {
		out = append(out, "Link: "+oneLine(m.Link))
	}
	return out
}

func (m Message) text() string {
	t := strings.Join(m.lines(), "\n")
	if m.Output != "" {
		t += "\n\nOutput:\n" + m.Output
	}
	return t
}

// payload is the webhook's JSON body.
func (m Message) payload() map[string]any {
	p := map[string]any{
		"schedule": m.Schedule, "namespace": m.Namespace, "agent": m.Agent, "outcome": m.Outcome,
		"time": m.Time.UTC().Format(time.RFC3339),
	}
	set := func(k, v string) {
		if v != "" {
			p[k] = v
		}
	}
	set("run", m.Run)
	set("costUSD", m.CostUSD)
	set("link", m.Link)
	set("reason", m.Reason)
	set("output", m.Output)
	if m.Duration > 0 {
		p["durationSeconds"] = int64(m.Duration.Seconds())
	}
	return p
}

func oneLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}
