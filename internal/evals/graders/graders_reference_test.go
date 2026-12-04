package graders

import (
	"encoding/json"
	"testing"
)

func TestGradeJSONFieldUseReferenceAndFallbackPlain(t *testing.T) {
	spec := Spec{
		Kind:   KindJSONField,
		Config: json.RawMessage(`{"path":"verdict","useReference":true,"fallbackPlain":true}`),
	}
	if _, err := Normalize(spec); err != nil {
		t.Fatalf("Normalize valid useReference spec: %v", err)
	}

	// Setting both value and useReference is rejected.
	bad := Spec{
		Kind:   KindJSONField,
		Config: json.RawMessage(`{"path":"verdict","value":"benign","useReference":true}`),
	}
	if _, err := Normalize(bad); err == nil {
		t.Fatal("expected error when both value and useReference are set")
	}

	// JSON output matches plain-text reference.
	res := Grade(spec, Input{Output: `{"verdict":"malicious","reason":"powershell"}`, Reference: "malicious"})
	if !res.Pass || res.NotGraded {
		t.Fatalf("JSON match = %+v, want pass", res)
	}

	// JSON output mismatches reference.
	res = Grade(spec, Input{Output: `{"verdict":"benign"}`, Reference: "malicious"})
	if res.Pass || res.NotGraded {
		t.Fatalf("JSON mismatch = %+v, want fail", res)
	}

	// Plain-text workflow decision route matches reference when fallbackPlain is true.
	res = Grade(spec, Input{Output: "benign", Reference: "benign"})
	if !res.Pass || res.NotGraded {
		t.Fatalf("fallbackPlain match = %+v, want pass", res)
	}

	// Missing reference -> NotGraded.
	res = Grade(spec, Input{Output: `{"verdict":"benign"}`, Reference: ""})
	if !res.NotGraded {
		t.Fatalf("empty reference = %+v, want NotGraded", res)
	}
}
