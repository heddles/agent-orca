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

package graders

// CasePassMean is the weighted mean score the non-required graders must reach.
const CasePassMean = 0.5

// Graded is one grader's result with the weight and required flag of the grader.
type Graded struct {
	Result
	Weight   float64
	Required bool
}

// Outcome is a case's verdict.
type Outcome string

// Case outcomes. An abstention is neither a pass nor a fail: a grader declined
// to call it (an answer that hands the case to a person). It is counted apart,
// and left out of the pass rate.
const (
	OutcomePass    Outcome = "pass"
	OutcomeFail    Outcome = "fail"
	OutcomeAbstain Outcome = "abstain"
)

// CaseOutcome applies the case rule of docs/evaluations.md. A required grader
// that fails fails the case. Otherwise a grader that abstained, required or not,
// makes the case abstain. Otherwise the case passes when every required grader
// passes and the weighted mean score of the others is at least CasePassMean. A
// grader that was not graded is a failure when required and is left out of the
// mean otherwise. A case with nothing graded fails.
func CaseOutcome(gs []Graded) Outcome {
	var sum, weights float64
	graded, abstained := false, false
	for _, g := range gs {
		switch {
		case g.Abstained:
			abstained = true
		case g.Required:
			if !g.Pass {
				return OutcomeFail
			}
			graded = true
		case g.NotGraded:
		default:
			graded = true
			w := g.Weight
			if w <= 0 {
				w = 1
			}
			sum += w * g.Score
			weights += w
		}
	}
	switch {
	case abstained:
		return OutcomeAbstain
	case !graded:
		return OutcomeFail
	case weights == 0 || sum/weights >= CasePassMean:
		return OutcomePass
	}
	return OutcomeFail
}

// CasePass reports whether the case passes (CaseOutcome is a pass).
func CasePass(gs []Graded) bool { return CaseOutcome(gs) == OutcomePass }

// Grade statuses, as stored in eval_grades.status.
const (
	StatusOK            = "ok"
	StatusError         = "error"
	StatusInvalid       = "invalid"
	StatusPendingReview = "pending_review"
)

// GradedFor adapts a stored grade to the case rule. A grade that is ok counts as
// it is. One that is pending review is not graded yet: it fails a required
// grader and is left out of the mean of the others. An error or an invalid judge
// reply counts as a failure with score 0, never as a pass.
func GradedFor(status string, res Result, weight float64, required bool) Graded {
	switch status {
	case StatusPendingReview:
		res = Result{NotGraded: true, Detail: res.Detail}
	case StatusError, StatusInvalid:
		res = Result{Detail: res.Detail}
	}
	return Graded{Result: res, Weight: weight, Required: required}
}
