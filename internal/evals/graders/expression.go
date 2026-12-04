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

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/ext"
)

// KindExpression is a grader whose rule is a CEL expression (the language of
// Kubernetes validation rules). It decides what counts as success when no fixed
// kind fits: several valid answers, rules that depend on a workflow's route, or
// an answer that hands the case to a person. See docs/evaluations.md.
//
// The expression sees:
//
//	output     string            the graded output
//	json       dyn               output parsed as JSON (a code block is found), or null
//	reference  string            the case's reference, "" when it has none
//	ref        dyn               reference parsed as JSON, else the reference string
//	steps      map(string, dyn)  workflow steps by name: {output, route, phase};
//	                             route is set on a decision step. Empty for an agent run.
//	toolCalls  list(string)      the tools the run called, in order
//	costUsd    double            the run's cost
//	latencyMs  int               the run's wall-clock time
//
// It returns true (pass) or false (fail), or one of the strings "pass", "fail"
// and "abstain". An abstention is neither: the case is set aside and counted
// apart, as when an answer hands the case to a person.
const KindExpression = "expression"

// Expression limits. The cost limit is CEL's estimate of work, about one unit
// per operation, so a runaway comprehension stops long before it is slow.
const (
	MaxExpressionBytes = 4 << 10
	exprCostLimit      = 100_000
	exprCacheSize      = 256
)

// Expression results.
const (
	exprPass    = "pass"
	exprFail    = "fail"
	exprAbstain = "abstain"
)

type expressionConfig struct {
	Expression string `json:"expression"`
}

var exprEnv = sync.OnceValues(func() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("output", cel.StringType),
		cel.Variable("json", cel.DynType),
		cel.Variable("reference", cel.StringType),
		cel.Variable("ref", cel.DynType),
		cel.Variable("steps", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("toolCalls", cel.ListType(cel.StringType)),
		cel.Variable("costUsd", cel.DoubleType),
		cel.Variable("latencyMs", cel.IntType),
		ext.Strings(),
	)
})

// exprPrograms caches compiled expressions: an experiment grades every case
// with the same few.
var exprPrograms = struct {
	sync.Mutex
	m map[string]cel.Program
}{m: map[string]cel.Program{}}

func compileExpression(expr string) (cel.Program, error) {
	if strings.TrimSpace(expr) == "" || len(expr) > MaxExpressionBytes {
		return nil, configErr("expression is required and at most %d bytes", MaxExpressionBytes)
	}
	exprPrograms.Lock()
	p, ok := exprPrograms.m[expr]
	exprPrograms.Unlock()
	if ok {
		return p, nil
	}
	env, err := exprEnv()
	if err != nil {
		return nil, fmt.Errorf("%w: the expression environment: %v", ErrConfig, err)
	}
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		return nil, configErr("the expression does not compile: %s", iss.Err())
	}
	switch out := ast.OutputType(); {
	case out.IsExactType(cel.BoolType), out.IsExactType(cel.StringType), out.IsExactType(cel.DynType):
	default:
		return nil, configErr("the expression returns %s; it must return a bool or one of \"pass\", \"fail\", \"abstain\"", out)
	}
	p, err = env.Program(ast, cel.CostLimit(exprCostLimit))
	if err != nil {
		return nil, configErr("the expression cannot run: %s", err)
	}
	exprPrograms.Lock()
	if len(exprPrograms.m) >= exprCacheSize {
		clear(exprPrograms.m)
	}
	exprPrograms.m[expr] = p
	exprPrograms.Unlock()
	return p, nil
}

func parseExpressionConfig(raw json.RawMessage) (expressionConfig, error) {
	var c expressionConfig
	if err := decodeConfig(raw, &c); err != nil {
		return c, err
	}
	_, err := compileExpression(c.Expression)
	return c, err
}

func gradeExpression(c expressionConfig, in Input) Result {
	if len(in.Output) > MaxTextBytes {
		return tooBig("the output", len(in.Output))
	}
	if len(in.Reference) > MaxTextBytes {
		return tooBig("the reference", len(in.Reference))
	}
	p, err := compileExpression(c.Expression)
	if err != nil {
		return fail("grader config is invalid: %s", err.Error())
	}
	doc, ok := ExtractJSON(in.Output)
	if !ok {
		doc = nil
	}
	var ref any = in.Reference
	if r := strings.TrimSpace(in.Reference); r != "" {
		var parsed any
		if json.Unmarshal([]byte(r), &parsed) == nil {
			ref = parsed
		}
	}
	steps := make(map[string]any, len(in.Trace.Steps))
	for name, s := range in.Trace.Steps {
		steps[name] = map[string]any{"output": s.Output, "route": s.Route, "phase": s.Phase}
	}
	tools := in.Trace.ToolCalls
	if tools == nil {
		tools = []string{}
	}
	val, _, err := p.Eval(map[string]any{
		"output": in.Output, "json": doc, "reference": in.Reference, "ref": ref,
		"steps": steps, "toolCalls": tools, "costUsd": in.Trace.CostUSD, "latencyMs": in.Trace.LatencyMs,
	})
	if err != nil {
		return fail("the expression failed: %s", err.Error())
	}
	switch v := val.(type) {
	case types.Bool:
		return verdict(bool(v), "the expression is true", "the expression is false")
	case types.String:
		switch string(v) {
		case exprPass:
			return pass(`the expression returned "pass"`)
		case exprFail:
			return fail(`the expression returned "fail"`)
		case exprAbstain:
			return Result{Abstained: true, Detail: `the expression returned "abstain"`}
		}
		return fail("the expression returned %q; return true, false, \"pass\", \"fail\" or \"abstain\"", string(v))
	}
	return fail("the expression returned a %s; return true, false, \"pass\", \"fail\" or \"abstain\"", val.Type().TypeName())
}
