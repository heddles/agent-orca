package graders

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func exprSpec(expr string) Spec {
	cfg, _ := json.Marshal(map[string]string{"expression": expr})
	return Spec{Kind: KindExpression, Config: cfg}
}

func TestExpressionOutcomes(t *testing.T) {
	soc := `json.verdict == reference ? "pass" : (json.verdict == "needs_human" ? "abstain" : "fail")`
	cases := []struct {
		name      string
		expr      string
		in        Input
		pass      bool
		abstained bool
		detail    string
	}{
		{"bool true", `output.contains("ok")`, Input{Output: "all ok"}, true, false, "true"},
		{"bool false", `output.contains("ok")`, Input{Output: "failed"}, false, false, "false"},
		{"json field against the reference", soc,
			Input{Output: "```json\n{\"verdict\": \"benign\"}\n```", Reference: "benign"}, true, false, `"pass"`},
		{"a wrong verdict fails", soc,
			Input{Output: `{"verdict":"malicious"}`, Reference: "benign"}, false, false, `"fail"`},
		{"a handoff abstains", soc,
			Input{Output: `{"verdict":"needs_human"}`, Reference: "malicious"}, false, true, `"abstain"`},
		{"several valid answers in the reference", `json.verdict in ref`,
			Input{Output: `{"verdict":"needs_human"}`, Reference: `["benign","needs_human"]`}, true, false, "true"},
		{"a plain reference is a string in ref", `ref == "benign"`, Input{Reference: "benign"}, true, false, "true"},
		{"workflow steps and routes",
			`steps.tier1.route == "close" ? reference == "benign" : json.verdict == reference`,
			Input{Output: "close", Reference: "benign", Trace: Trace{Steps: map[string]StepTrace{
				"tier1": {Output: "close", Route: "close", Phase: "Succeeded"},
				"tier2": {Phase: "Skipped"},
			}}}, true, false, "true"},
		{"trace fields", `"search" in toolCalls && costUsd < 0.01 && latencyMs < 5000`,
			Input{Trace: Trace{ToolCalls: []string{"search"}, CostUSD: 0.002, LatencyMs: 1200}}, true, false, "true"},
		{"no JSON: json is null and has() guards it", `json != null && has(json.verdict)`,
			Input{Output: "plain text"}, false, false, "false"},
		{"a runtime error fails with the reason", `json.verdict == "x"`,
			Input{Output: "plain text"}, false, false, "the expression failed"},
		{"an unknown result fails with what to return", `"maybe"`,
			Input{}, false, false, `returned "maybe"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Grade(exprSpec(c.expr), c.in)
			if got.Pass != c.pass || got.Abstained != c.abstained || !strings.Contains(got.Detail, c.detail) {
				t.Errorf("Grade(%s) = %+v, want pass=%v abstained=%v detail containing %q", c.expr, got, c.pass, c.abstained, c.detail)
			}
			if got.Pass != (got.Score == 1) {
				t.Errorf("score %v does not follow pass %v", got.Score, got.Pass)
			}
		})
	}
}

func TestExpressionConfigIsCheckedOnSave(t *testing.T) {
	for name, expr := range map[string]string{
		"empty":          ``,
		"syntax":         `json.verdict ==`,
		"unknown name":   `verdict == "benign"`,
		"wrong result":   `1 + 2`,
		"over the limit": strings.Repeat("a", MaxExpressionBytes+1),
	} {
		if _, err := Normalize(exprSpec(expr)); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: Normalize error = %v, want ErrConfig", name, err)
		}
	}
	if _, err := Normalize(exprSpec(`json.verdict == reference`)); err != nil {
		t.Errorf("a dyn result is allowed: %v", err)
	}
}

func TestExpressionCostIsBounded(t *testing.T) {
	// A comprehension over a large list multiplies; the cost limit stops it.
	expr := `[1,2,3,4,5,6,7,8,9,10].all(a, [1,2,3,4,5,6,7,8,9,10].all(b, [1,2,3,4,5,6,7,8,9,10].all(c,
		[1,2,3,4,5,6,7,8,9,10].all(d, [1,2,3,4,5,6,7,8,9,10].all(e, [1,2,3,4,5,6,7,8,9,10].all(f, a+b+c+d+e+f > 0))))))`
	got := Grade(exprSpec(expr), Input{})
	if got.Pass || !strings.Contains(got.Detail, "cost") {
		t.Errorf("Grade = %+v, want a failure that names the cost limit", got)
	}
}

func TestCaseOutcome(t *testing.T) {
	pass := Graded{Result: Result{Pass: true, Score: 1}}
	fail := Graded{Result: Result{}}
	abstain := Graded{Result: Result{Abstained: true}}
	req := func(g Graded) Graded { g.Required = true; return g }
	cases := []struct {
		name string
		gs   []Graded
		want Outcome
	}{
		{"all pass", []Graded{pass, pass}, OutcomePass},
		{"a required abstention abstains", []Graded{req(pass), req(abstain)}, OutcomeAbstain},
		{"a failed required grader beats an abstention", []Graded{req(fail), req(abstain)}, OutcomeFail},
		{"an abstention beats the mean of the others", []Graded{fail, abstain}, OutcomeAbstain},
		{"abstention alone", []Graded{abstain}, OutcomeAbstain},
		{"nothing graded fails", []Graded{{Result: Result{NotGraded: true}}}, OutcomeFail},
	}
	for _, c := range cases {
		if got := CaseOutcome(c.gs); got != c.want {
			t.Errorf("%s: CaseOutcome = %q, want %q", c.name, got, c.want)
		}
		if CasePass(c.gs) != (c.want == OutcomePass) {
			t.Errorf("%s: CasePass disagrees with CaseOutcome", c.name)
		}
	}
}
