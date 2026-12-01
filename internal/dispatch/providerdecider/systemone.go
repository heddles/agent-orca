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

package providerdecider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/decision"
)

const (
	// DefaultSystemOnePath is appended when BaseURL has no path component.
	DefaultSystemOnePath = "/v1/systemone"
	// DefaultTimeout bounds one decision HTTP call when no timeout is set.
	DefaultTimeout = 10 * time.Second
	// maxWireResponseBytes bounds the response body read from a provider.
	maxWireResponseBytes = 6 << 20
)

// SystemOneAdapter speaks the System One / Decisions API wire protocol:
// POST {model, state, questions} -> {answers | nouls/choices/scores, usage}.
type SystemOneAdapter struct {
	// HTTP is the client to use; nil means http.DefaultClient.
	HTTP *http.Client
}

var _ WireAdapter = SystemOneAdapter{}

// Name returns "systemone".
func (SystemOneAdapter) Name() string { return agentorcav1alpha1.WireFormatSystemOne }

// SupportedModalities returns text only in v1; image and audio inputs are
// rejected until a multimodal provider wire encoding is implemented.
func (SystemOneAdapter) SupportedModalities() []decision.Modality {
	return []decision.Modality{decision.ModalityText}
}

type systemOneRequest struct {
	Model     string                       `json:"model"`
	State     any                          `json:"state"`
	Questions map[string]systemOneQuestion `json:"questions"`
}

type systemOneQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions,omitempty"`
	Criteria     any    `json:"criteria,omitempty"`
}

type systemOneWireResponse struct {
	Model   string                       `json:"model,omitempty"`
	Answers map[string]systemOneAnswer   `json:"answers,omitempty"`
	Nouls   map[string]systemOneNoul     `json:"nouls,omitempty"`
	Choices map[string]systemOneChoice   `json:"choices,omitempty"`
	Scores  map[string]systemOneScore    `json:"scores,omitempty"`
	Usage   systemOneUsage               `json:"usage,omitempty"`
}

type systemOneAnswer struct {
	Type          string                 `json:"type,omitempty"`
	Choice        string                 `json:"choice,omitempty"`
	Noul          *float64               `json:"noul,omitempty"`
	Probability   *float64               `json:"probability,omitempty"`
	Score         *float64               `json:"score,omitempty"`
	Value         json.RawMessage        `json:"value,omitempty"`
	Probabilities json.RawMessage        `json:"probabilities,omitempty"`
	Legend        []string               `json:"legend,omitempty"`
	Confidence    *float64               `json:"confidence,omitempty"`
	Metadata      *systemOneAnswerMeta   `json:"metadata,omitempty"`
	Fit           *float64               `json:"fit,omitempty"`
	Reason        string                 `json:"reason,omitempty"`
}

type systemOneAnswerMeta struct {
	Confidence *float64 `json:"confidence,omitempty"`
}

type systemOneNoul struct {
	Noul       *float64 `json:"noul"`
	Confidence *float64 `json:"confidence,omitempty"`
}

type systemOneChoice struct {
	Choice        string             `json:"choice"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Confidence    float64            `json:"confidence"`
	Fit           *float64           `json:"fit,omitempty"`
}

type systemOneScore struct {
	Score         *float64  `json:"score"`
	Legend        []string  `json:"legend,omitempty"`
	Probabilities []float64 `json:"probabilities,omitempty"`
	Confidence    float64   `json:"confidence"`
}

type systemOneUsage struct {
	InputTokens      int     `json:"input_tokens,omitempty"`
	PromptTokens     int     `json:"prompt_tokens,omitempty"`
	OutputTokens     int     `json:"output_tokens,omitempty"`
	CompletionTokens int     `json:"completion_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	Cost             float64 `json:"cost,omitempty"`
}

// Call posts req to the System One decision endpoint and translates the reply.
func (a SystemOneAdapter) Call(ctx context.Context, p ResolvedProvider, req decision.Request) (decision.Response, error) {
	endpoint, err := resolveEndpointURL(p.BaseURL, DefaultSystemOnePath)
	if err != nil {
		return decision.Response{}, fmt.Errorf("invalid provider baseURL: %w", err)
	}

	wireQuestions := make(map[string]systemOneQuestion, len(req.Questions))
	for id, q := range req.Questions {
		wq := systemOneQuestion{
			Type:         q.Type,
			Instructions: q.Instructions,
		}
		switch q.Type {
		case decision.TypeChoice:
			wq.Criteria = q.Criteria
		case decision.TypeScore:
			wq.Criteria = q.Scale
		}
		wireQuestions[id] = wq
	}

	payload := systemOneRequest{
		Model:     p.Model,
		State:     req.State,
		Questions: wireQuestions,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return decision.Response{}, fmt.Errorf("encoding decision request: %w", err)
	}

	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return decision.Response{}, fmt.Errorf("building decision request: %w", err)
	}
	hreq.Header.Set("Content-Type", "application/json")
	if p.APIKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	hc := a.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(hreq)
	if err != nil {
		return decision.Response{}, fmt.Errorf("calling decision endpoint: %w", err)
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		// Never copy response body into errors: it may quote untrusted state or secrets.
		return decision.Response{}, fmt.Errorf("decision endpoint returned HTTP %d", res.StatusCode)
	}

	var wire systemOneWireResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, maxWireResponseBytes)).Decode(&wire); err != nil {
		return decision.Response{}, fmt.Errorf("decoding decision response: %w", err)
	}

	return translateSystemOneResponse(p, req, wire), nil
}

// Probe verifies reachability and credentials for a System One provider.
// If p.HealthPath is set, it issues an authenticated GET to that path; otherwise
// it sends a minimal noul decision request.
func (a SystemOneAdapter) Probe(ctx context.Context, p ResolvedProvider) error {
	hc := a.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if p.HealthPath != "" {
		u, err := resolveHealthURL(p.BaseURL, p.HealthPath)
		if err != nil {
			return fmt.Errorf("invalid health URL: %w", err)
		}
		hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		if p.APIKey != "" {
			hreq.Header.Set("Authorization", "Bearer "+p.APIKey)
		}
		res, err := hc.Do(hreq)
		if err != nil {
			return fmt.Errorf("probing decision endpoint: %w", err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return fmt.Errorf("health endpoint returned HTTP %d", res.StatusCode)
		}
		return nil
	}

	probeReq := decision.Request{
		State: decision.TextState("health check"),
		Questions: map[string]decision.Question{
			"probe": {
				Type:         decision.TypeNoul,
				Instructions: "Is this a health check?",
			},
		},
	}
	res, err := a.Call(ctx, p, probeReq)
	if err != nil {
		return err
	}
	if _, ok := res.Answers["probe"]; !ok {
		return fmt.Errorf("decision endpoint returned no answer for probe question")
	}
	return nil
}

func translateSystemOneResponse(p ResolvedProvider, req decision.Request, wire systemOneWireResponse) decision.Response {
	inTok := wire.Usage.InputTokens
	if inTok == 0 {
		inTok = wire.Usage.PromptTokens
	}
	outTok := wire.Usage.OutputTokens
	if outTok == 0 {
		outTok = wire.Usage.CompletionTokens
	}
	cost := p.PriceUSD(inTok, outTok)
	if cost == 0 {
		if wire.Usage.CostUSD > 0 {
			cost = wire.Usage.CostUSD
		} else if wire.Usage.Cost > 0 {
			cost = wire.Usage.Cost
		}
	}

	model := wire.Model
	if model == "" {
		model = p.Model
	}

	out := decision.Response{
		Provider: p.Name,
		Model:    model,
		Answers:  make(map[string]decision.Answer, len(req.Questions)),
		Usage: decision.Usage{
			InputTokens:  inTok,
			OutputTokens: outTok,
			CostUSD:      cost,
		},
	}

	// 1. Unified "answers" map (OpenRouter Decisions API / Issue #305 style).
	for id, wa := range wire.Answers {
		q, known := req.Questions[id]
		if !known {
			continue
		}
		out.Answers[id] = convertUnifiedAnswer(q, wa)
	}

	// 2. Grouped "nouls" / "choices" / "scores" maps (direct TypeSafe /v1/systemone style).
	for id, wn := range wire.Nouls {
		if _, exists := out.Answers[id]; exists {
			continue
		}
		if _, known := req.Questions[id]; !known {
			continue
		}
		ans := decision.Answer{Type: decision.TypeNoul, Noul: wn.Noul}
		if wn.Confidence != nil {
			ans.Confidence = *wn.Confidence
		}
		out.Answers[id] = ans
	}
	for id, wc := range wire.Choices {
		if _, exists := out.Answers[id]; exists {
			continue
		}
		if _, known := req.Questions[id]; !known {
			continue
		}
		out.Answers[id] = decision.Answer{
			Type:          decision.TypeChoice,
			Choice:        wc.Choice,
			Probabilities: wc.Probabilities,
			Confidence:    wc.Confidence,
			Fit:           wc.Fit,
		}
	}
	for id, ws := range wire.Scores {
		if _, exists := out.Answers[id]; exists {
			continue
		}
		if _, known := req.Questions[id]; !known {
			continue
		}
		out.Answers[id] = decision.Answer{
			Type:               decision.TypeScore,
			Score:              ws.Score,
			Legend:             ws.Legend,
			ScaleProbabilities: ws.Probabilities,
			Confidence:         ws.Confidence,
		}
	}

	return out
}

func convertUnifiedAnswer(q decision.Question, wa systemOneAnswer) decision.Answer {
	typ := wa.Type
	if typ == "" {
		typ = q.Type
	}
	// mlx_vlm / d1 servers return "bool" with {value, probability} for noul questions.
	if typ == "bool" {
		typ = decision.TypeNoul
	}
	if typ == decision.TypeRefusal {
		return decision.Refusal(wa.Reason)
	}
	ans := decision.Answer{
		Type:   typ,
		Choice: wa.Choice,
		Noul:   wa.Noul,
		Score:  wa.Score,
		Legend: wa.Legend,
		Fit:    wa.Fit,
		Reason: wa.Reason,
	}
	if ans.Type == decision.TypeNoul && ans.Noul == nil && wa.Probability != nil {
		ans.Noul = wa.Probability
	}
	if rawVal := bytes.TrimSpace(wa.Value); len(rawVal) > 0 && !bytes.Equal(rawVal, []byte("null")) {
		switch ans.Type {
		case decision.TypeChoice:
			if ans.Choice == "" {
				var s string
				if json.Unmarshal(rawVal, &s) == nil {
					ans.Choice = s
				}
			}
		case decision.TypeScore:
			if ans.Score == nil {
				var v float64
				if json.Unmarshal(rawVal, &v) == nil {
					ans.Score = &v
				}
			}
		}
	}
	if wa.Confidence != nil {
		ans.Confidence = *wa.Confidence
	} else if wa.Metadata != nil && wa.Metadata.Confidence != nil {
		ans.Confidence = *wa.Metadata.Confidence
	}
	rawProbs := bytes.TrimSpace(wa.Probabilities)
	if len(rawProbs) > 0 && !bytes.Equal(rawProbs, []byte("null")) {
		switch rawProbs[0] {
		case '{':
			var m map[string]float64
			if json.Unmarshal(rawProbs, &m) == nil {
				if ans.Type == decision.TypeScore && len(q.Scale) > 0 {
					// mlx_vlm returns score probabilities keyed by "0".."N-1".
					probs := make([]float64, len(q.Scale))
					allFound := true
					for i := range q.Scale {
						v, ok := m[fmt.Sprintf("%d", i)]
						if !ok {
							allFound = false
							break
						}
						probs[i] = v
					}
					if allFound {
						ans.ScaleProbabilities = probs
					}
				} else {
					ans.Probabilities = m
				}
			}
		case '[':
			var s []float64
			if json.Unmarshal(rawProbs, &s) == nil {
				ans.ScaleProbabilities = s
			}
		}
	}
	return ans
}

func resolveEndpointURL(baseURL, defaultPath string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("scheme %q must be http or https", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("missing host")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = defaultPath
	}
	return u.String(), nil
}

func resolveHealthURL(baseURL, healthPath string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("scheme %q must be http or https", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("missing host")
	}
	if !strings.HasPrefix(healthPath, "/") {
		healthPath = "/" + healthPath
	}
	u.Path = healthPath
	u.RawQuery = ""
	return u.String(), nil
}
