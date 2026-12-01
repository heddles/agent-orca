package decision

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func route() Question {
	return Question{Type: TypeChoice, Criteria: map[string]string{"a/triage": "incidents", "a/summary": "summaries"}}
}

func request() Request {
	return Request{State: TextState("the pager went off"), Questions: map[string]Question{"agent": route()}}
}

func TestValidate(t *testing.T) {
	if err := request().Validate(); err != nil {
		t.Fatal(err)
	}
	many := map[string]string{}
	for i := range MaxOptions + 1 {
		many[strings.Repeat("k", i+1)] = ""
	}
	for name, mutate := range map[string]func(*Request){
		"empty state":  func(r *Request) { r.State = State{} },
		"huge state":   func(r *Request) { r.State = TextState(strings.Repeat("a", MaxStateBytes+1)) },
		"bad utf8":     func(r *Request) { r.State = TextState("\xff") },
		"ambiguous state": func(r *Request) {
			r.State = State{Text: "hi", Object: json.RawMessage(`{"a":1}`)}
		},
		"invalid object": func(r *Request) { r.State = ObjectState(json.RawMessage(`[1,2]`)) },
		"unknown part":   func(r *Request) { r.State = PartsState(Part{Type: "video", Text: "x"}) },
		"empty text part": func(r *Request) {
			r.State = PartsState(Part{Type: string(ModalityText), Text: ""})
		},
		"image without media": func(r *Request) {
			r.State = PartsState(Part{Type: string(ModalityImage)})
		},
		"no questions":      func(r *Request) { r.Questions = nil },
		"untyped":           func(r *Request) { r.Questions = map[string]Question{"q": {}} },
		"unknown type":      func(r *Request) { r.Questions = map[string]Question{"q": {Type: "bogus"}} },
		"noul no instr":     func(r *Request) { r.Questions = map[string]Question{"q": {Type: TypeNoul}} },
		"noul with criteria": func(r *Request) {
			r.Questions = map[string]Question{"q": {Type: TypeNoul, Instructions: "x?", Criteria: map[string]string{"a": "b"}}}
		},
		"score too few levels": func(r *Request) {
			r.Questions = map[string]Question{"q": {Type: TypeScore, Scale: []string{"only one"}}}
		},
		"score empty level": func(r *Request) {
			r.Questions = map[string]Question{"q": {Type: TypeScore, Scale: []string{"low", ""}}}
		},
		"no options": func(r *Request) { r.Questions = map[string]Question{"q": {Type: TypeChoice}} },
		"too many":   func(r *Request) { r.Questions = map[string]Question{"q": {Type: TypeChoice, Criteria: many}} },
		"empty key": func(r *Request) {
			r.Questions = map[string]Question{"q": {Type: TypeChoice, Criteria: map[string]string{"": "x"}}}
		},
		"huge criterion":                func(r *Request) { r.Questions["agent"].Criteria["a/triage"] = strings.Repeat("a", MaxCriterionBytes+1) },
		"texts for an unoffered option": withTexts("b/admin", OptionTexts{Descriptions: []string{"x"}}),
		"empty text":                    withTexts("a/triage", OptionTexts{Examples: []string{""}}),
		"huge text":                     withTexts("a/triage", OptionTexts{Examples: []string{strings.Repeat("a", MaxTextBytes+1)}}),
		"too many descriptions":         withTexts("a/triage", OptionTexts{Descriptions: repeat("x", MaxDescriptions+1)}),
		"too many examples":             withTexts("a/triage", OptionTexts{Examples: repeat("x", MaxExamples+1)}),
	} {
		r := request()
		mutate(&r)
		if err := r.Validate(); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: got %v", name, err)
		}
	}

	// Valid noul, score, object state, and multimodal parts state.
	for name, r := range map[string]Request{
		"noul": {
			State:     TextState("payload"),
			Questions: map[string]Question{"safe": {Type: TypeNoul, Instructions: "Is this unsafe?"}},
		},
		"score": {
			State:     ObjectState(json.RawMessage(`{"ticket":"server down"}`)),
			Questions: map[string]Question{"sev": {Type: TypeScore, Instructions: "Severity", Scale: []string{"low", "med", "high"}}},
		},
		"parts text and image": {
			State: PartsState(
				Part{Type: string(ModalityText), Text: "check this"},
				Part{Type: string(ModalityImage), Media: &MediaPart{URL: "https://example.com/a.png", MIMEType: "image/png"}},
			),
			Questions: map[string]Question{"safe": {Type: TypeNoul, Instructions: "Unsafe?"}},
		},
	} {
		if err := r.Validate(); err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
	}
}

func TestStateJSONAndModalities(t *testing.T) {
	// String round-trip preserves bare JSON string format.
	raw, err := json.Marshal(TextState("hello"))
	if err != nil || string(raw) != `"hello"` {
		t.Fatalf("string marshal: %s, %v", raw, err)
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil || s.Text != "hello" {
		t.Fatalf("string unmarshal: %+v, %v", s, err)
	}
	if mods := s.Modalities(); !slices.Equal(mods, []Modality{ModalityText}) {
		t.Fatalf("string modalities: %v", mods)
	}

	// Object round-trip.
	obj := ObjectState(json.RawMessage(`{"k":"v"}`))
	raw, err = json.Marshal(obj)
	if err != nil || string(raw) != `{"k":"v"}` {
		t.Fatalf("object marshal: %s, %v", raw, err)
	}
	if err := json.Unmarshal(raw, &s); err != nil || string(s.Object) != `{"k":"v"}` {
		t.Fatalf("object unmarshal: %+v, %v", s, err)
	}
	if text, ok := s.PlainText(); !ok || text != `{"k":"v"}` {
		t.Fatalf("object plain text: %q, %v", text, ok)
	}

	// Parts round-trip with text + audio.
	parts := PartsState(
		Part{Type: string(ModalityText), Text: "transcript"},
		Part{Type: string(ModalityAudio), Media: &MediaPart{URL: "https://example.com/clip.wav", MIMEType: "audio/wav"}},
	)
	raw, err = json.Marshal(parts)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &s); err != nil || len(s.Parts) != 2 {
		t.Fatalf("parts unmarshal: %+v, %v", s, err)
	}
	if mods := s.Modalities(); !slices.Equal(mods, []Modality{ModalityAudio, ModalityText}) {
		t.Fatalf("parts modalities: %v", mods)
	}
	if _, ok := s.PlainText(); ok {
		t.Fatal("PlainText should return false when audio part is present")
	}
}

func TestNoulAndScoreAnswers(t *testing.T) {
	p := 0.87
	noulQ := Question{Type: TypeNoul, Instructions: "Unsafe?"}
	res := Response{Answers: map[string]Answer{"g": {Type: TypeNoul, Noul: &p}}}
	if a, ok := res.NoulAnswer("g", noulQ); !ok || *a.Noul != 0.87 {
		t.Fatalf("NoulAnswer failed: %+v, %v", a, ok)
	}
	bad := 1.2
	if _, ok := (Response{Answers: map[string]Answer{"g": {Type: TypeNoul, Noul: &bad}}}).NoulAnswer("g", noulQ); ok {
		t.Fatal("accepted out-of-range noul")
	}

	sc := 1.75
	scoreQ := Question{Type: TypeScore, Scale: []string{"low", "med", "high"}}
	resScore := Response{Answers: map[string]Answer{
		"s": {Type: TypeScore, Score: &sc, Confidence: 0.9, ScaleProbabilities: []float64{0.05, 0.15, 0.80}},
	}}
	if a, ok := resScore.ScoreAnswer("s", scoreQ); !ok || *a.Score != 1.75 {
		t.Fatalf("ScoreAnswer failed: %+v, %v", a, ok)
	}
	tooHigh := 2.5
	if _, ok := (Response{Answers: map[string]Answer{"s": {Type: TypeScore, Score: &tooHigh}}}).ScoreAnswer("s", scoreQ); ok {
		t.Fatal("accepted out-of-range score")
	}
	if _, ok := (Response{Answers: map[string]Answer{
		"s": {Type: TypeScore, Score: &sc, ScaleProbabilities: []float64{0.5, 0.5}},
	}}).ScoreAnswer("s", scoreQ); ok {
		t.Fatal("accepted mismatched scale_probabilities length")
	}
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func withTexts(key string, texts OptionTexts) func(*Request) {
	return func(r *Request) {
		q := r.Questions["agent"]
		q.Texts = map[string]OptionTexts{key: texts}
		r.Questions["agent"] = q
	}
}

func TestTextsAreBoundedOverTheWholeRequest(t *testing.T) {
	q := Question{Type: TypeChoice, Criteria: map[string]string{}, Texts: map[string]OptionTexts{}}
	for i := range MaxOptions {
		k := strings.Repeat("k", i+1)
		q.Criteria[k] = ""
		q.Texts[k] = OptionTexts{Examples: repeat(strings.Repeat("a", MaxTextBytes), MaxExamples)}
	}
	if err := (Request{State: TextState("x"), Questions: map[string]Question{"q": q}}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("got %v", err)
	}
}

func TestChoiceAnswerAcceptsOnlyWhatWasOffered(t *testing.T) {
	good := Answer{Type: TypeChoice, Choice: "a/triage", Confidence: 0.8, Probabilities: map[string]float64{"a/triage": 0.8, "a/summary": 0.2}}
	if _, ok := (Response{Answers: map[string]Answer{"agent": good}}).ChoiceAnswer("agent", route()); !ok {
		t.Fatal("a well-formed answer was not read")
	}
	bad := 1.5
	for name, mutate := range map[string]func(*Answer){
		"refusal":             func(a *Answer) { *a = Refusal("no") },
		"other type":          func(a *Answer) { a.Type = "noul" },
		"not offered":         func(a *Answer) { a.Choice = "b/admin" },
		"confidence over one": func(a *Answer) { a.Confidence = 1.2 },
		"nan":                 func(a *Answer) { a.Confidence = math.NaN() },
		"bad fit":             func(a *Answer) { a.Fit = &bad },
		"unoffered prob":      func(a *Answer) { a.Probabilities = map[string]float64{"b/admin": 1} },
		"negative prob":       func(a *Answer) { a.Probabilities = map[string]float64{"a/triage": -1} },
	} {
		a := good
		mutate(&a)
		if _, ok := (Response{Answers: map[string]Answer{"agent": a}}).ChoiceAnswer("agent", route()); ok {
			t.Errorf("%s: was read as an answer", name)
		}
	}
	if _, ok := (Response{}).ChoiceAnswer("agent", route()); ok {
		t.Error("a missing answer was read")
	}
}

type stub struct {
	res   Response
	err   error
	delay time.Duration
}

func (s stub) Decide(ctx context.Context, _ Request) (Response, error) {
	select {
	case <-time.After(s.delay):
		return s.res, s.err
	case <-ctx.Done():
		return Response{}, ctx.Err()
	}
}

func TestClientAndHandler(t *testing.T) {
	want := Response{Model: "m", Answers: map[string]Answer{"agent": {Type: TypeChoice, Choice: "a/triage", Confidence: 1}}}
	srv := httptest.NewServer(Handler(stub{res: want}))
	defer srv.Close()
	got, err := Client{BaseURL: srv.URL + "/"}.Decide(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := got.ChoiceAnswer("agent", route()); !ok || a.Choice != "a/triage" || got.Model != "m" {
		t.Fatalf("got %+v", got)
	}
}

func TestClientFailures(t *testing.T) {
	failing := httptest.NewServer(Handler(stub{err: errors.New("secret detail: the pager went off")}))
	defer failing.Close()
	_, err := Client{BaseURL: failing.URL}.Decide(context.Background(), request())
	if err == nil || strings.Contains(err.Error(), "pager") {
		t.Fatalf("want an error that does not quote the service, got %v", err)
	}

	slow := httptest.NewServer(Handler(stub{delay: time.Second}))
	defer slow.Close()
	_, err = Client{BaseURL: slow.URL, Timeout: 20 * time.Millisecond}.Decide(context.Background(), request())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a deadline error, got %v", err)
	}
}

func TestHandlerRefusesBadRequests(t *testing.T) {
	srv := httptest.NewServer(Handler(stub{}))
	defer srv.Close()
	for body, want := range map[string]int{
		"{":            http.StatusBadRequest,
		`{"state":""}`: http.StatusBadRequest,
		`{"state":"` + strings.Repeat("a", maxBodyBytes) + `"}`: http.StatusRequestEntityTooLarge,
	} {
		res, err := http.Post(srv.URL+Path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%.20q: got %d, want %d", body, res.StatusCode, want)
		}
	}
}
