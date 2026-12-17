package webrequest

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Compile-cache key prefixes (L1). Each prefix corresponds to one set of compile options.
const (
	prefixTrigger              = "trigger" // compiled with expr.AsBool()
	prefixTriggerData          = "triggerdata"
	prefixValidation           = "validation"
	prefixResponseData         = "responsedata"
	prefixWhenVariables        = "whenvariables"
	prefixSuccessData          = "successdata"
	prefixHTTPRequestVariables = "httprequestvariables"
)

// ExpressionEvaluator compiles and runs expressions with an LRU compile cache. Safe for concurrent use.
type ExpressionEvaluator struct {
	cache *compileCache
}

// NewExpressionEvaluator returns an evaluator with an empty cache of capacity maxCompiledExpressionCacheEntries.
func NewExpressionEvaluator() *ExpressionEvaluator {
	return newExpressionEvaluatorWithCompileCacheMax(maxCompiledExpressionCacheEntries)
}

// newExpressionEvaluatorWithCompileCacheMax returns an evaluator whose LRU capacity is maxEntries (tests).
func newExpressionEvaluatorWithCompileCacheMax(maxEntries int) *ExpressionEvaluator {
	return &ExpressionEvaluator{cache: newCompileCache(maxEntries)}
}

// defaultExpressionEvaluator is the process-wide evaluator used by the Reconciler methods.
var defaultExpressionEvaluator = NewExpressionEvaluator()

// triggerResult is the result of evaluateTriggerExpression.
type triggerResult struct {
	Trigger bool
}

// compile returns the cached program for (prefix, expression), compiling and caching it on a miss (B4).
func (e *ExpressionEvaluator) compile(prefix, expression string, opts ...expr.Option) (*vm.Program, error) {
	key := expressionCacheKey{Prefix: prefix, Expression: expression}
	if program, ok := e.cache.get(key); ok {
		return program, nil
	}
	program, err := expr.Compile(expression, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to compile expression: %w", err)
	}
	e.cache.put(key, program)
	return program, nil
}

// evaluateMapExpression compiles and runs an expression that must return map[string]any (B6).
// name is used in error messages; runName is the name used in the run error message.
func (e *ExpressionEvaluator) evaluateMapExpression(prefix, name, runName, expression string, env map[string]any) (map[string]any, error) {
	program, err := e.compile(prefix, expression)
	if err != nil {
		return nil, fmt.Errorf("failed to compile %s expression: %w", name, err)
	}
	result, err := expr.Run(program, env)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate %s expression: %w", runName, err)
	}
	m, ok := result.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s expression must return a map/object, got %T", name, result)
	}
	return m, nil
}

// evaluateTriggerExpression runs a trigger.when expression that must return a bool (B5).
func (e *ExpressionEvaluator) evaluateTriggerExpression(ctx context.Context, expression string, exprEnv map[string]any) (triggerResult, error) {
	program, err := e.compile(prefixTrigger, expression, expr.AsBool())
	if err != nil {
		return triggerResult{}, fmt.Errorf("failed to compile trigger expression: %w", err)
	}
	result, err := expr.Run(program, exprEnv)
	if err != nil {
		return triggerResult{}, fmt.Errorf("failed to evaluate trigger expression: %w", err)
	}
	b, ok := result.(bool)
	if !ok {
		return triggerResult{}, fmt.Errorf("trigger expression must return bool, got %T", result)
	}
	log.FromContext(ctx).V(4).Info("Evaluated trigger expression", "trigger", b)
	return triggerResult{Trigger: b}, nil
}

// evaluateTriggerDataExpression runs a trigger.when.output expression (B6).
func (e *ExpressionEvaluator) evaluateTriggerDataExpression(_ context.Context, expression string, exprEnv map[string]any) (map[string]any, error) {
	return e.evaluateMapExpression(prefixTriggerData, "trigger data", "trigger data", expression, exprEnv)
}

// evaluateResponseDataExpression runs a trigger.response.output expression with only Response in scope (B7).
func (e *ExpressionEvaluator) evaluateResponseDataExpression(_ context.Context, expression string, resp HTTPResponse) (map[string]any, error) {
	env := map[string]any{"Response": responseExprValue(resp)}
	return e.evaluateMapExpression(prefixResponseData, "response data", "response", expression, env)
}

// evaluateSuccessDataExpression runs a success.when.output expression (B6).
func (e *ExpressionEvaluator) evaluateSuccessDataExpression(_ context.Context, expression string, exprData map[string]any) (map[string]any, error) {
	return e.evaluateMapExpression(prefixSuccessData, "success data", "success data", expression, exprData)
}

// EvaluateHTTPRequestVariables evaluates spec.httpRequest.httpRequestVariables (B12).
func (e *ExpressionEvaluator) EvaluateHTTPRequestVariables(_ context.Context, spec *promoterv1alpha1.HTTPRequestVariablesSpec, td TemplateData) (map[string]any, error) {
	if spec == nil || strings.TrimSpace(spec.Expression) == "" {
		return nil, nil
	}
	return e.evaluateMapExpression(prefixHTTPRequestVariables, "httpRequestVariables", "httpRequestVariables", spec.Expression, httpRequestVariablesExprData(td))
}

// enrichWhenExprEnv evaluates whenSpec.Variables against base and returns a copy of base with
// Variables set, or base itself when no variables expression is configured (B8).
func (e *ExpressionEvaluator) enrichWhenExprEnv(_ context.Context, whenSpec promoterv1alpha1.WhenWithOutputSpec, base map[string]any) (map[string]any, error) {
	if whenSpec.Variables == nil || strings.TrimSpace(whenSpec.Variables.Expression) == "" {
		return base, nil
	}
	vars, err := e.evaluateMapExpression(prefixWhenVariables, "when.variables", "when.variables", whenSpec.Variables.Expression, base)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(base)+1)
	maps.Copy(out, base)
	out["Variables"] = vars
	return out, nil
}

// evaluateTriggerWhenBranch evaluates trigger.when (variables, expression, output) for one decision (B9).
func (e *ExpressionEvaluator) evaluateTriggerWhenBranch(ctx context.Context, trigger *promoterv1alpha1.TriggerModeSpec, td TemplateData) (shouldFire bool, newTriggerData map[string]any, triggerVariables map[string]any, err error) {
	env, err := e.enrichWhenExprEnv(ctx, trigger.When, td.triggerExprData())
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger.when.variables: %w", err)
	}
	if vars, ok := env["Variables"].(map[string]any); ok {
		triggerVariables = vars
	}
	result, err := e.evaluateTriggerExpression(ctx, trigger.When.Expression, env)
	if err != nil {
		return false, nil, triggerVariables, fmt.Errorf("failed to evaluate trigger expression: %w", err)
	}
	shouldFire = result.Trigger
	if trigger.When.Output == nil || strings.TrimSpace(trigger.When.Output.Expression) == "" {
		return shouldFire, nil, triggerVariables, nil
	}
	newTriggerData, err = e.evaluateTriggerDataExpression(ctx, trigger.When.Output.Expression, env)
	if err != nil {
		return false, nil, triggerVariables, fmt.Errorf("failed to evaluate trigger data expression: %w", err)
	}
	return shouldFire, newTriggerData, triggerVariables, nil
}

// runValidationExpression compiles and runs a success.when expression (shared by B10 and B11).
func (e *ExpressionEvaluator) runValidationExpression(expression string, exprData map[string]any) (any, error) {
	program, err := e.compile(prefixValidation, expression)
	if err != nil {
		return nil, fmt.Errorf("failed to compile validation expression: %w", err)
	}
	result, err := expr.Run(program, exprData)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate validation expression: %w", err)
	}
	return result, nil
}

// evaluateValidationExpressionForEnvironments evaluates success.when in environments context (B10).
func (e *ExpressionEvaluator) evaluateValidationExpressionForEnvironments(_ context.Context, expression string, exprData map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
	result, err := e.runValidationExpression(expression, exprData)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, err
	}
	switch v := result.(type) {
	case bool:
		if v {
			return promoterv1alpha1.CommitPhaseSuccess, nil
		}
		return promoterv1alpha1.CommitPhasePending, nil
	case map[string]any:
		phase, err := parsePhaseObjectForEnvironments(v)
		if err != nil {
			return promoterv1alpha1.CommitPhasePending, err
		}
		return phase, nil
	default:
		return promoterv1alpha1.CommitPhasePending, fmt.Errorf("validation expression must return bool or object { phase }, got %T", result)
	}
}

// evaluateValidationExpressionForPromotionStrategy evaluates success.when in promotionstrategy context (B11).
func (e *ExpressionEvaluator) evaluateValidationExpressionForPromotionStrategy(_ context.Context, expression string, exprData map[string]any) (phase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase, err error) {
	result, err := e.runValidationExpression(expression, exprData)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, nil, err
	}
	switch v := result.(type) {
	case bool:
		if v {
			return promoterv1alpha1.CommitPhaseSuccess, nil, nil
		}
		return promoterv1alpha1.CommitPhasePending, nil, nil
	case map[string]any:
		return parsePhaseObjectForPromotionStrategy(v)
	default:
		return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression (promotionstrategy context) must return bool or object { defaultPhase?, environments? }, got %T", result)
	}
}

// ---- Phase parsing (B20–B21a) ----

// stringField reads key from m as a string: missing or nil reads as "" (B21a).
func stringField(m map[string]any, key string) (string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("field %q must be a string, got %T", key, v)
	}
	return s, nil
}

// parsePhaseString maps a phase string to a CommitStatusPhase; "" yields defaultPhase (B21a).
func parsePhaseString(s string, defaultPhase promoterv1alpha1.CommitStatusPhase) (promoterv1alpha1.CommitStatusPhase, error) {
	switch s {
	case "":
		return defaultPhase, nil
	case string(promoterv1alpha1.CommitPhaseSuccess):
		return promoterv1alpha1.CommitPhaseSuccess, nil
	case string(promoterv1alpha1.CommitPhasePending):
		return promoterv1alpha1.CommitPhasePending, nil
	case string(promoterv1alpha1.CommitPhaseFailure):
		return promoterv1alpha1.CommitPhaseFailure, nil
	default:
		return "", fmt.Errorf("unrecognized phase %q, must be one of: success, pending, failure", s)
	}
}

// parsePhaseField reads and parses a phase field of m.
func parsePhaseField(m map[string]any, key string, defaultPhase promoterv1alpha1.CommitStatusPhase) (promoterv1alpha1.CommitStatusPhase, error) {
	s, err := stringField(m, key)
	if err != nil {
		return "", err
	}
	return parsePhaseString(s, defaultPhase)
}

// parsePhaseObjectForEnvironments parses a { phase } object (B20).
func parsePhaseObjectForEnvironments(m map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
	for _, k := range []string{"defaultPhase", "environments"} {
		if _, ok := m[k]; ok {
			return promoterv1alpha1.CommitPhasePending, fmt.Errorf("validation expression object must be { phase } in environments context, got key %q, which is only supported with mode.context: promotionstrategy", k)
		}
	}
	phase, err := parsePhaseField(m, "phase", promoterv1alpha1.CommitPhasePending)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, err
	}
	return phase, nil
}

// parsePhaseObjectForPromotionStrategy parses a { defaultPhase?, environments? } object (B21, B21.1).
func parsePhaseObjectForPromotionStrategy(m map[string]any) (promoterv1alpha1.CommitStatusPhase, map[string]promoterv1alpha1.CommitStatusPhase, error) {
	fail := func(err error) (promoterv1alpha1.CommitStatusPhase, map[string]promoterv1alpha1.CommitStatusPhase, error) {
		return promoterv1alpha1.CommitPhasePending, nil, err
	}

	defaultPhase, err := parsePhaseField(m, "defaultPhase", promoterv1alpha1.CommitPhasePending)
	if err != nil {
		return fail(fmt.Errorf("validation expression defaultPhase: %w", err))
	}

	raw, ok := m["environments"]
	if !ok || raw == nil {
		return defaultPhase, nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return fail(fmt.Errorf("validation expression environments must be an array, got %T", raw))
	}
	if len(items) == 0 {
		return defaultPhase, nil, nil
	}

	perBranch := make(map[string]promoterv1alpha1.CommitStatusPhase, len(items))
	for i, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			return fail(fmt.Errorf("validation expression environments[%d] must be object with branch and phase, got %T", i, item))
		}
		branch, err := stringField(obj, "branch")
		if err != nil {
			return fail(fmt.Errorf("validation expression environments[%d].branch: %w", i, err))
		}
		if branch == "" {
			return fail(fmt.Errorf("validation expression environments[%d]: branch is required", i))
		}
		phase, err := parsePhaseField(obj, "phase", defaultPhase)
		if err != nil {
			return fail(fmt.Errorf("validation expression environments[%d].phase: %w", i, err))
		}
		if _, dup := perBranch[branch]; dup {
			return fail(fmt.Errorf("validation expression environments[%d]: duplicate branch %q", i, branch))
		}
		perBranch[branch] = phase
	}
	return defaultPhase, perBranch, nil
}

// aggregatePhase summarizes per-branch phases (B22).
func aggregatePhase(phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) string {
	if len(phasePerBranch) == 0 {
		return string(promoterv1alpha1.CommitPhasePending)
	}
	allSuccess := true
	for _, p := range phasePerBranch {
		if p == promoterv1alpha1.CommitPhaseFailure {
			return string(promoterv1alpha1.CommitPhaseFailure)
		}
		if p != promoterv1alpha1.CommitPhaseSuccess {
			allSuccess = false
		}
	}
	if allSuccess {
		return string(promoterv1alpha1.CommitPhaseSuccess)
	}
	return string(promoterv1alpha1.CommitPhasePending)
}

// resolvePhaseForBranch returns the per-branch phase when present, else defaultPhase (B23).
func resolvePhaseForBranch(branch string, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) promoterv1alpha1.CommitStatusPhase {
	if phasePerBranch != nil {
		if p, ok := phasePerBranch[branch]; ok {
			return p
		}
	}
	return defaultPhase
}

// getPhasesByBranch resolves the phase of every environment branch (B24).
func getPhasesByBranch(envs []promoterv1alpha1.Environment, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) map[string]promoterv1alpha1.CommitStatusPhase {
	out := make(map[string]promoterv1alpha1.CommitStatusPhase, len(envs))
	for _, env := range envs {
		out[env.Branch] = resolvePhaseForBranch(env.Branch, defaultPhase, phasePerBranch)
	}
	return out
}
