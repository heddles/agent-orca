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

// Package decision is the contract of a decision model: typed questions about a
// piece of input, answered with a choice and its probabilities instead of prose.
// Agent dispatch asks it which agent a request is for (plans/agent-dispatch.md).
//
// The shape follows the Decisions API of TypeSafe's jev, with one addition:
// Fit, how well the chosen option suits the input on its own. Probabilities only
// compare the options with each other, so they cannot say that none of them fits.
//
// Both deciders answer this contract: the in-cluster service orca-decide, over
// HTTP (Client, Handler), and a tenant's ModelSelector (Chooser).
package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// Question and answer types.
const (
	// TypeChoice asks for one of the keys of Criteria.
	TypeChoice = "choice"
	// TypeNoul asks a yes/no question and returns P(yes) in [0, 1].
	TypeNoul = "noul"
	// TypeScore asks for an expected score over ordered Scale levels (0..N-1).
	TypeScore = "score"
	// TypeRefusal answers a question the decider could not or would not answer.
	TypeRefusal = "refusal"
)

// Modality names an input modality a decision model may accept.
type Modality string

const (
	ModalityText  Modality = "text"
	ModalityImage Modality = "image"
	ModalityAudio Modality = "audio"
)

// Limits on a request. A decider may be shared by every tenant, so one request
// cannot be arbitrarily large.
const (
	MaxStateBytes     = 64 << 10
	MaxQuestions      = 4
	MaxOptions        = 128
	MaxScaleLevels    = 64
	MaxParts          = 32
	MaxCriterionBytes = 4 << 10
	MaxKeyBytes       = 253 + 1 + 253 // namespace/name
	// Limits on Question.Texts: per option, per text, and over a request.
	MaxDescriptions   = 24
	MaxExamples       = 50
	MaxTextBytes      = 1200 // 300 characters of any script
	MaxTotalTextBytes = 2 << 20
)

// MediaPart carries or references binary media for image or audio inputs.
// Concrete wire encodings are added when image/audio adapters are implemented.
type MediaPart struct {
	MIMEType string `json:"mime_type,omitempty"`
	URL      string `json:"url,omitempty"`
	Data     []byte `json:"data,omitempty"`
}

// Part is one typed piece of a multimodal State.
type Part struct {
	// Type is "text", "image", or "audio".
	Type  string     `json:"type"`
	Text  string     `json:"text,omitempty"`
	Media *MediaPart `json:"media,omitempty"`
}

// State is the untrusted input being decided about: plain text, a JSON object,
// or an ordered list of typed parts (text, image, audio).
//
// On the wire it marshals directly as a JSON string, JSON object, or JSON array
// of Parts, matching the System One / Decisions API and preserving compatibility
// with plain-string callers.
type State struct {
	Text   string
	Object json.RawMessage
	Parts  []Part
}

// TextState builds a plain-text State.
func TextState(s string) State { return State{Text: s} }

// ObjectState builds a JSON-object State.
func ObjectState(raw json.RawMessage) State { return State{Object: raw} }

// PartsState builds a typed-parts State.
func PartsState(parts ...Part) State { return State{Parts: parts} }

// IsEmpty reports whether no input form is populated.
func (s State) IsEmpty() bool {
	return s.Text == "" && len(bytes.TrimSpace(s.Object)) == 0 && len(s.Parts) == 0
}

// Modalities returns the unique, sorted input modalities required by s.
func (s State) Modalities() []Modality {
	if s.Text != "" || len(bytes.TrimSpace(s.Object)) > 0 {
		return []Modality{ModalityText}
	}
	if len(s.Parts) == 0 {
		return nil
	}
	seen := map[Modality]bool{}
	var out []Modality
	for _, p := range s.Parts {
		m := Modality(p.Type)
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

// PlainText extracts a plain-text representation of s for text-only deciders.
// It returns false when s contains non-text parts (such as image or audio).
func (s State) PlainText() (string, bool) {
	if s.Text != "" {
		return s.Text, true
	}
	if trimmed := bytes.TrimSpace(s.Object); len(trimmed) > 0 {
		return string(trimmed), true
	}
	if len(s.Parts) == 0 {
		return "", true
	}
	texts := make([]string, 0, len(s.Parts))
	for _, p := range s.Parts {
		if p.Type != string(ModalityText) {
			return "", false
		}
		texts = append(texts, p.Text)
	}
	return strings.Join(texts, "\n"), true
}

// MarshalJSON encodes State as a JSON string, JSON object, or JSON array of Parts.
func (s State) MarshalJSON() ([]byte, error) {
	switch {
	case len(s.Parts) > 0:
		return json.Marshal(s.Parts)
	case len(bytes.TrimSpace(s.Object)) > 0:
		return bytes.TrimSpace(s.Object), nil
	default:
		return json.Marshal(s.Text)
	}
}

// UnmarshalJSON decodes a JSON string, JSON object, or JSON array of Parts into State.
func (s *State) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	*s = State{}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '"':
		return json.Unmarshal(trimmed, &s.Text)
	case '{':
		if !json.Valid(trimmed) {
			return errors.New("state is not a valid JSON object")
		}
		s.Object = append(json.RawMessage(nil), trimmed...)
		return nil
	case '[':
		return json.Unmarshal(trimmed, &s.Parts)
	default:
		return errors.New("state must be a JSON string, object, or array of parts")
	}
}

// Question is one thing to decide about the state.
type Question struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions,omitempty"`
	// Criteria describes each option of a choice, by option key.
	Criteria map[string]string `json:"criteria,omitempty"`
	// Scale lists the ordered rubric levels (0..N-1) of a score question.
	Scale []string `json:"scale,omitempty"`
	// Texts optionally gives options of a choice as separate pieces, for a
	// decider that matches pieces rather than reading a description. Its keys
	// are keys of Criteria. A decider may use Criteria alone.
	Texts map[string]OptionTexts `json:"texts,omitempty"`
}

// OptionTexts is one option in pieces.
type OptionTexts struct {
	// Descriptions each describe something the option is for.
	Descriptions []string `json:"descriptions,omitempty"`
	// Examples are inputs that belong to the option.
	Examples []string `json:"examples,omitempty"`
}

// Request asks Questions, by ID, about State.
type Request struct {
	// Tenant scopes whatever the decider caches. It is never sent to a model.
	Tenant string `json:"tenant,omitempty"`
	// State is the input being decided about. It is untrusted.
	State     State               `json:"state"`
	Questions map[string]Question `json:"questions"`
}

// Answer is the answer to one question.
type Answer struct {
	// Type is the question's type, or TypeRefusal.
	Type   string `json:"type"`
	Choice string `json:"choice,omitempty"`
	// Noul is P(yes) in [0, 1] for TypeNoul.
	Noul *float64 `json:"noul,omitempty"`
	// Score is the expected score in [0, len(Scale)-1] for TypeScore.
	Score *float64 `json:"score,omitempty"`
	// Probabilities compare the options of a choice with each other and sum to about 1.
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	// ScaleProbabilities gives the probability per ordered rubric level for TypeScore.
	ScaleProbabilities []float64 `json:"scale_probabilities,omitempty"`
	// Legend echoes the ordered rubric levels for TypeScore when provided.
	Legend []string `json:"legend,omitempty"`
	// Confidence is how sure the decider is of Choice or Score, from 0 to 1.
	Confidence float64 `json:"confidence"`
	// Fit is how well Choice suits the state on its own, from 0 to 1. Nil when
	// the decider cannot tell.
	Fit *float64 `json:"fit,omitempty"`
	// Reason says why a refusal was given. It is for logs, not for users.
	Reason string `json:"reason,omitempty"`
}

// Usage is what answering cost.
type Usage struct {
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

// Response holds one answer per question.
type Response struct {
	// Provider and Model name what decided, for the decision record.
	Provider string            `json:"provider,omitempty"`
	Model    string            `json:"model,omitempty"`
	Answers  map[string]Answer `json:"answers"`
	Usage    Usage             `json:"usage"`
	// Escalated says an Escalating decider took an answer from its second.
	Escalated bool `json:"escalated,omitempty"`
}

// Decider answers decision requests. On error the Response still carries the
// usage of any call that was made and charged.
type Decider interface {
	Decide(ctx context.Context, req Request) (Response, error)
}

// ErrInvalidRequest is wrapped by every error about a malformed request.
var ErrInvalidRequest = errors.New("invalid decision request")

// ErrUnsupportedModality is returned when a request includes an input modality
// (such as image or audio) that the provider or adapter does not support.
var ErrUnsupportedModality = errors.New("unsupported decision input modality")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, a...))
}

func validateState(s State) error {
	forms := 0
	if s.Text != "" {
		forms++
	}
	if len(bytes.TrimSpace(s.Object)) > 0 {
		forms++
	}
	if len(s.Parts) > 0 {
		forms++
	}
	if forms == 0 {
		return invalid("state is empty")
	}
	if forms > 1 {
		return invalid("state must use only one of text, object, or parts")
	}
	if s.Text != "" {
		if len(s.Text) > MaxStateBytes {
			return invalid("state is over %d bytes", MaxStateBytes)
		}
		if !utf8.ValidString(s.Text) {
			return invalid("state is not valid UTF-8")
		}
		return nil
	}
	if obj := bytes.TrimSpace(s.Object); len(obj) > 0 {
		if len(obj) > MaxStateBytes {
			return invalid("state is over %d bytes", MaxStateBytes)
		}
		if !utf8.Valid(obj) || obj[0] != '{' || !json.Valid(obj) {
			return invalid("state object is not valid JSON")
		}
		return nil
	}
	if len(s.Parts) > MaxParts {
		return invalid("state has more than %d parts", MaxParts)
	}
	totalBytes := 0
	for i, p := range s.Parts {
		switch Modality(p.Type) {
		case ModalityText:
			if p.Text == "" || !utf8.ValidString(p.Text) {
				return invalid("state part %d has empty or invalid text", i)
			}
			if p.Media != nil {
				return invalid("state part %d is text and cannot carry media", i)
			}
			totalBytes += len(p.Text)
		case ModalityImage, ModalityAudio:
			if p.Text != "" {
				return invalid("state part %d is %s and cannot carry text", i, p.Type)
			}
			if p.Media == nil || (p.Media.URL == "" && len(p.Media.Data) == 0) {
				return invalid("state part %d (%s) needs media.url or media.data", i, p.Type)
			}
			totalBytes += len(p.Media.URL) + len(p.Media.Data)
		default:
			return invalid("state part %d has unknown type %q", i, p.Type)
		}
	}
	if totalBytes > MaxStateBytes {
		return invalid("state is over %d bytes", MaxStateBytes)
	}
	return nil
}

// Validate checks a request against the limits.
func (r Request) Validate() error {
	if err := validateState(r.State); err != nil {
		return err
	}
	switch {
	case len(r.Questions) == 0:
		return invalid("there are no questions")
	case len(r.Questions) > MaxQuestions:
		return invalid("more than %d questions", MaxQuestions)
	}
	textBytes := 0
	for id, q := range r.Questions {
		if err := validateQuestion(id, q, &textBytes); err != nil {
			return err
		}
	}
	return nil
}

// validateQuestion checks one question. textBytes is the options' text read so
// far across all questions, which the limit applies to.
func validateQuestion(id string, q Question, textBytes *int) error {
	if q.Type == "" {
		return invalid("question %q has no type", id)
	}
	if len(q.Instructions) > MaxCriterionBytes {
		return invalid("the instructions of question %q are over %d bytes", id, MaxCriterionBytes)
	}
	if !utf8.ValidString(q.Instructions) {
		return invalid("the instructions of question %q are not valid UTF-8", id)
	}
	switch q.Type {
	case TypeChoice:
		return validateChoice(id, q, textBytes)
	case TypeNoul:
		if strings.TrimSpace(q.Instructions) == "" {
			return invalid("noul %q needs instructions", id)
		}
		if len(q.Criteria) > 0 || len(q.Scale) > 0 || len(q.Texts) > 0 {
			return invalid("noul %q cannot set criteria, scale, or texts", id)
		}
	case TypeScore:
		if len(q.Criteria) > 0 || len(q.Texts) > 0 {
			return invalid("score %q cannot set criteria or texts", id)
		}
		if len(q.Scale) < 2 {
			return invalid("score %q needs at least 2 scale levels", id)
		}
		if len(q.Scale) > MaxScaleLevels {
			return invalid("score %q has more than %d scale levels", id, MaxScaleLevels)
		}
		for i, level := range q.Scale {
			if level == "" || len(level) > MaxCriterionBytes || !utf8.ValidString(level) {
				return invalid("scale level %d of score %q is empty, oversized, or invalid UTF-8", i, id)
			}
		}
	default:
		return invalid("question %q has unknown type %q", id, q.Type)
	}
	return nil
}

func validateChoice(id string, q Question, textBytes *int) error {
	if len(q.Scale) > 0 {
		return invalid("choice %q cannot set scale", id)
	}
	for k, texts := range q.Texts {
		if _, offered := q.Criteria[k]; !offered {
			return invalid("question %q has texts for an option it does not offer", id)
		}
		if len(texts.Descriptions) > MaxDescriptions || len(texts.Examples) > MaxExamples {
			return invalid("an option of question %q has more than %d descriptions or %d examples", id, MaxDescriptions, MaxExamples)
		}
		for _, list := range [][]string{texts.Descriptions, texts.Examples} {
			for _, t := range list {
				if t == "" || len(t) > MaxTextBytes || !utf8.ValidString(t) {
					return invalid("an option of question %q has an empty, oversized or invalid text", id)
				}
				*textBytes += len(t)
			}
		}
	}
	if *textBytes > MaxTotalTextBytes {
		return invalid("the options' texts are over %d bytes", MaxTotalTextBytes)
	}
	if len(q.Criteria) == 0 {
		return invalid("choice %q has no options", id)
	}
	if len(q.Criteria) > MaxOptions {
		return invalid("choice %q has more than %d options", id, MaxOptions)
	}
	for k, c := range q.Criteria {
		if k == "" || len(k) > MaxKeyBytes {
			return invalid("choice %q has an empty or oversized option key", id)
		}
		if len(c) > MaxCriterionBytes {
			return invalid("option %q of choice %q is over %d bytes", k, id, MaxCriterionBytes)
		}
	}
	return nil
}

// Refusal is an answer that decides nothing.
func Refusal(reason string) Answer { return Answer{Type: TypeRefusal, Reason: reason} }

// ChoiceAnswer reads the answer to a choice question. It reports false, meaning
// "not answered", for anything but a well-formed choice of one of the question's
// own options: a missing answer, a refusal, another type, an option that was not
// offered, or a number outside 0 to 1. A decider is never trusted to name
// something the caller did not offer it.
func (r Response) ChoiceAnswer(id string, q Question) (Answer, bool) {
	a, ok := r.Answers[id]
	if !ok || a.Type != TypeChoice {
		return Answer{}, false
	}
	if _, offered := q.Criteria[a.Choice]; !offered {
		return Answer{}, false
	}
	if !unit(a.Confidence) || a.Fit != nil && !unit(*a.Fit) {
		return Answer{}, false
	}
	for k, p := range a.Probabilities {
		if _, offered := q.Criteria[k]; !offered || !unit(p) {
			return Answer{}, false
		}
	}
	return a, true
}

// NoulAnswer reads the answer to a noul question. It reports false for anything
// other than a well-formed noul probability in [0, 1].
func (r Response) NoulAnswer(id string, _ Question) (Answer, bool) {
	a, ok := r.Answers[id]
	if !ok || a.Type != TypeNoul || a.Noul == nil {
		return Answer{}, false
	}
	if !unit(*a.Noul) || !unit(a.Confidence) {
		return Answer{}, false
	}
	return a, true
}

// ScoreAnswer reads the answer to a score question. It reports false for
// anything other than a well-formed score in [0, len(q.Scale)-1] with valid
// probabilities (when present).
func (r Response) ScoreAnswer(id string, q Question) (Answer, bool) {
	a, ok := r.Answers[id]
	if !ok || a.Type != TypeScore || a.Score == nil || len(q.Scale) < 2 {
		return Answer{}, false
	}
	maxScore := float64(len(q.Scale) - 1)
	if math.IsNaN(*a.Score) || *a.Score < 0 || *a.Score > maxScore {
		return Answer{}, false
	}
	if !unit(a.Confidence) {
		return Answer{}, false
	}
	if len(a.ScaleProbabilities) > 0 {
		if len(a.ScaleProbabilities) != len(q.Scale) {
			return Answer{}, false
		}
		for _, p := range a.ScaleProbabilities {
			if !unit(p) {
				return Answer{}, false
			}
		}
	}
	return a, true
}

func unit(v float64) bool { return !math.IsNaN(v) && v >= 0 && v <= 1 }
