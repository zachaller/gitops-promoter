package webrequest

import (
	"context"
	"fmt"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Cache key prefixes; each prefix corresponds to one set of compile options.
const (
	prefixTrigger              = "trigger"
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

// newExpressionEvaluatorWithCompileCacheMax returns an evaluator whose LRU capacity is maxEntries.
func newExpressionEvaluatorWithCompileCacheMax(maxEntries int) *ExpressionEvaluator {
	return &ExpressionEvaluator{cache: newCompileCache(maxEntries)}
}

// defaultExpressionEvaluator is the process-wide evaluator used by the Reconciler methods.
var defaultExpressionEvaluator = NewExpressionEvaluator()

// triggerResult is the result of evaluateTriggerExpression.
type triggerResult struct {
	Trigger bool
}

// compile returns the cached program for (prefix, expression), compiling and caching it on a miss.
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

// evaluateMapExpression compiles (without options) and runs expression, requiring a map result.
// name is used in error messages ("failed to compile <name> expression", ...).
func (e *ExpressionEvaluator) evaluateMapExpression(prefix, name, runErrName, expression string, env map[string]any) (map[string]any, error) {
	program, err := e.compile(prefix, expression)
	if err != nil {
		return nil, fmt.Errorf("failed to compile %s expression: %w", name, err)
	}
	result, err := expr.Run(program, env)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate %s expression: %w", runErrName, err)
	}
	m, ok := result.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s expression must return a map/object, got %T", name, result)
	}
	return m, nil
}

// evaluateTriggerExpression evaluates a trigger.when expression, which must return a bool.
func (e *ExpressionEvaluator) evaluateTriggerExpression(_ context.Context, expression string, exprEnv map[string]any) (triggerResult, error) {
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
	return triggerResult{Trigger: b}, nil
}

// evaluateTriggerDataExpression evaluates a trigger.when.output expression, which must return a map.
func (e *ExpressionEvaluator) evaluateTriggerDataExpression(_ context.Context, expression string, exprEnv map[string]any) (map[string]any, error) {
	return e.evaluateMapExpression(prefixTriggerData, "trigger data", "trigger data", expression, exprEnv)
}

// evaluateResponseDataExpression evaluates trigger.response.output against the HTTP response only.
func (e *ExpressionEvaluator) evaluateResponseDataExpression(_ context.Context, expression string, resp HTTPResponse) (map[string]any, error) {
	env := map[string]any{"Response": responseExprValue(resp)}
	return e.evaluateMapExpression(prefixResponseData, "response data", "response", expression, env)
}

// evaluateSuccessDataExpression evaluates success.when.output, which must return a map.
func (e *ExpressionEvaluator) evaluateSuccessDataExpression(_ context.Context, expression string, exprData map[string]any) (map[string]any, error) {
	return e.evaluateMapExpression(prefixSuccessData, "success data", "success data", expression, exprData)
}

// enrichWhenExprEnv returns base unchanged when whenSpec has no variables expression; otherwise a copy
// of base with key Variables set to the result of the variables expression.
func (e *ExpressionEvaluator) enrichWhenExprEnv(_ context.Context, whenSpec promoterv1alpha1.WhenWithOutputSpec, base map[string]any) (map[string]any, error) {
	if whenSpec.Variables == nil || strings.TrimSpace(whenSpec.Variables.Expression) == "" {
		return base, nil
	}
	vars, err := e.evaluateMapExpression(prefixWhenVariables, "when.variables", "when.variables", whenSpec.Variables.Expression, base)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(base)+1)
	for k, v := range base {
		out[k] = v
	}
	out["Variables"] = vars
	return out, nil
}

// variablesFromEnv returns env["Variables"] when it is a map, else nil.
func variablesFromEnv(env map[string]any) map[string]any {
	if v, ok := env["Variables"].(map[string]any); ok {
		return v
	}
	return nil
}

// evaluateTriggerWhenBranch evaluates trigger.when (variables, expression and optional output).
func (e *ExpressionEvaluator) evaluateTriggerWhenBranch(ctx context.Context, trigger *promoterv1alpha1.TriggerModeSpec, td TemplateData) (shouldFire bool, newTriggerData map[string]any, triggerVariables map[string]any, err error) {
	if trigger == nil {
		return false, nil, nil, nil
	}
	env, err := e.enrichWhenExprEnv(ctx, trigger.When, td.triggerExprData())
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger.when.variables: %w", err)
	}
	triggerVariables = variablesFromEnv(env)

	result, err := e.evaluateTriggerExpression(ctx, trigger.When.Expression, env)
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger expression: %w", err)
	}
	shouldFire = result.Trigger

	if trigger.When.Output == nil || strings.TrimSpace(trigger.When.Output.Expression) == "" {
		return shouldFire, nil, triggerVariables, nil
	}
	newTriggerData, err = e.evaluateTriggerDataExpression(ctx, trigger.When.Output.Expression, env)
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger data expression: %w", err)
	}
	return shouldFire, newTriggerData, triggerVariables, nil
}

// runValidationExpression compiles and runs the success.when expression (prefix validation, no options).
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

// evaluateValidationExpressionForEnvironments evaluates success.when for one environment branch.
func (e *ExpressionEvaluator) evaluateValidationExpressionForEnvironments(_ context.Context, expression string, exprData map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
	result, err := e.runValidationExpression(expression, exprData)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, err
	}
	switch v := result.(type) {
	case bool:
		return boolPhase(v), nil
	case map[string]any:
		phase, err := parseEnvironmentsPhaseObject(v)
		if err != nil {
			return promoterv1alpha1.CommitPhasePending, err
		}
		return phase, nil
	default:
		return promoterv1alpha1.CommitPhasePending, fmt.Errorf("validation expression must return bool or object { phase }, got %T", result)
	}
}

// evaluateValidationExpressionForPromotionStrategy evaluates success.when for the shared promotionstrategy request.
func (e *ExpressionEvaluator) evaluateValidationExpressionForPromotionStrategy(_ context.Context, expression string, exprData map[string]any) (phase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase, err error) {
	result, err := e.runValidationExpression(expression, exprData)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, nil, err
	}
	switch v := result.(type) {
	case bool:
		return boolPhase(v), nil, nil
	case map[string]any:
		return parsePromotionStrategyPhaseObject(v)
	default:
		return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression (promotionstrategy context) must return bool or object { defaultPhase?, environments? }, got %T", result)
	}
}

// EvaluateHTTPRequestVariables evaluates spec.httpRequest.httpRequestVariables. It returns (nil, nil)
// when the spec is nil or its expression is blank.
func (e *ExpressionEvaluator) EvaluateHTTPRequestVariables(_ context.Context, spec *promoterv1alpha1.HTTPRequestVariablesSpec, td TemplateData) (map[string]any, error) {
	if spec == nil || strings.TrimSpace(spec.Expression) == "" {
		return nil, nil
	}
	return e.evaluateMapExpression(prefixHTTPRequestVariables, "httpRequestVariables", "httpRequestVariables", spec.Expression, httpRequestVariablesExprData(td))
}

// ---- Phase parsing ----

func boolPhase(b bool) promoterv1alpha1.CommitStatusPhase {
	if b {
		return promoterv1alpha1.CommitPhaseSuccess
	}
	return promoterv1alpha1.CommitPhasePending
}

// stringField reads key from obj as a string; a missing or nil value reads as "".
func stringField(obj map[string]any, key string) (string, error) {
	v, ok := obj[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("field %q must be a string, got %T", key, v)
	}
	return s, nil
}

// parsePhaseString converts s to a phase; "" yields def.
func parsePhaseString(s string, def promoterv1alpha1.CommitStatusPhase) (promoterv1alpha1.CommitStatusPhase, error) {
	switch s {
	case "":
		return def, nil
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

// phaseField reads key from obj and parses it as a phase (default def).
func phaseField(obj map[string]any, key string, def promoterv1alpha1.CommitStatusPhase) (promoterv1alpha1.CommitStatusPhase, error) {
	s, err := stringField(obj, key)
	if err != nil {
		return "", err
	}
	return parsePhaseString(s, def)
}

// parseEnvironmentsPhaseObject parses a { phase } object returned in environments context.
func parseEnvironmentsPhaseObject(obj map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
	for _, k := range []string{"defaultPhase", "environments"} {
		if _, ok := obj[k]; ok {
			return promoterv1alpha1.CommitPhasePending, fmt.Errorf("validation expression object must be { phase } in environments context, got key %q, which is only supported with mode.context: promotionstrategy", k)
		}
	}
	phase, err := phaseField(obj, "phase", promoterv1alpha1.CommitPhasePending)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, err
	}
	return phase, nil
}

// phaseObjectError returns the error shape of every phase-object failure: pending phase and nil map.
func phaseObjectError(err error) (promoterv1alpha1.CommitStatusPhase, map[string]promoterv1alpha1.CommitStatusPhase, error) {
	return promoterv1alpha1.CommitPhasePending, nil, err
}

// parsePromotionStrategyPhaseObject parses a { defaultPhase?, environments? } object returned in
// promotionstrategy context.
func parsePromotionStrategyPhaseObject(obj map[string]any) (promoterv1alpha1.CommitStatusPhase, map[string]promoterv1alpha1.CommitStatusPhase, error) {
	defaultPhase, err := phaseField(obj, "defaultPhase", promoterv1alpha1.CommitPhasePending)
	if err != nil {
		return phaseObjectError(fmt.Errorf("validation expression defaultPhase: %w", err))
	}

	rawEnvs, ok := obj["environments"]
	if !ok || rawEnvs == nil {
		return defaultPhase, nil, nil
	}
	items, ok := rawEnvs.([]any)
	if !ok {
		return phaseObjectError(fmt.Errorf("validation expression environments must be an array, got %T", rawEnvs))
	}
	if len(items) == 0 {
		return defaultPhase, nil, nil
	}

	perBranch := make(map[string]promoterv1alpha1.CommitStatusPhase, len(items))
	for i, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			return phaseObjectError(fmt.Errorf("validation expression environments[%d] must be object with branch and phase, got %T", i, raw))
		}
		branch, err := stringField(item, "branch")
		if err != nil {
			return phaseObjectError(fmt.Errorf("validation expression environments[%d].branch: %w", i, err))
		}
		if branch == "" {
			return phaseObjectError(fmt.Errorf("validation expression environments[%d]: branch is required", i))
		}
		phase, err := phaseField(item, "phase", defaultPhase)
		if err != nil {
			return phaseObjectError(fmt.Errorf("validation expression environments[%d].phase: %w", i, err))
		}
		if _, dup := perBranch[branch]; dup {
			return phaseObjectError(fmt.Errorf("validation expression environments[%d]: duplicate branch %q", i, branch))
		}
		perBranch[branch] = phase
	}
	return defaultPhase, perBranch, nil
}
