package compare

import "testing"

// An answer that hands the case to a person is neither a pass nor a fail: it
// is counted apart and left out of the pass rate and of the comparison.
func TestAbstainedCasesAreCountedApart(t *testing.T) {
	g := func(pass, abstained bool) []Grade {
		score := 0.0
		if pass {
			score = 1
		}
		return []Grade{{GraderID: 1, Score: score, Pass: pass, Status: GradeOK, Required: true, Abstained: abstained}}
	}
	row := func(arm string, c int64, pass, abstained bool) Row {
		return Row{CaseID: c, Arm: arm, Phase: PhaseSucceeded, CostComplete: true, Grades: g(pass, abstained)}
	}
	rows := []Row{
		row("a", 1, true, false), row("a", 2, false, false), row("a", 3, false, true), row("a", 4, false, true),
		row("b", 1, true, false), row("b", 2, true, false), row("b", 3, true, false), row("b", 4, false, true),
	}
	sum, err := Summarize(rows, "a", Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := sum.Arms[0]
	if a.Cases != 2 || a.Passed != 1 || a.Abstained != 2 || a.Skipped != 0 || a.PassRate != 0.5 || a.AbstainRate != 0.5 {
		t.Errorf("arm a = %+v, want 1 of 2 decided cases passed and 2 of 4 abstained", a)
	}
	if c := sum.Comparisons[0]; c.Pairs != 2 {
		t.Errorf("comparison pairs = %d, want 2 (cases decided in both arms)", c.Pairs)
	}
	// An abstention reported by a grader in error is the error, not an abstention.
	bad := []Row{{CaseID: 1, Arm: "a", Phase: PhaseSucceeded, CostComplete: true,
		Grades: []Grade{{GraderID: 1, Status: GradeError, Abstained: true}}}}
	if s, err := Summarize(bad, "a", Options{}); err != nil || s.Arms[0].Abstained != 0 || s.Arms[0].ExcludedError != 1 {
		t.Errorf("grade in error: %+v %v", s.Arms[0], err)
	}
}
