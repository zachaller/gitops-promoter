package webrequest

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Cache key prefixes, one per expression kind / option set.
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

// evaluateMapExpression compiles and runs expression with env and requires a map result.
// name is used in error messages (e.g. "trigger data"); runName overrides the name in run errors.
func (e *ExpressionEvaluator) evaluateMapExpression(prefix, name, runName, expression string, env any) (map[string]any, error) {
	program, err := e.compile(prefix, expression)
	if err != nil {
		return nil, fmt.Errorf("failed to compile %s expression: %w", name, err)
	}
	out, err := expr.Run(program, env)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate %s expression: %w", runName, err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s expression must return a map/object, got %T", name, out)
	}
	return m, nil
}

// evaluateTriggerExpression runs a trigger.when expression, which must return a bool.
func (e *ExpressionEvaluator) evaluateTriggerExpression(ctx context.Context, expression string, exprEnv map[string]any) (triggerResult, error) {
	_ = ctx
	program, err := e.compile(prefixTrigger, expression, expr.AsBool())
	if err != nil {
		return triggerResult{}, fmt.Errorf("failed to compile trigger expression: %w", err)
	}
	out, err := expr.Run(program, exprEnv)
	if err != nil {
		return triggerResult{}, fmt.Errorf("failed to evaluate trigger expression: %w", err)
	}
	b, ok := out.(bool)
	if !ok {
		return triggerResult{}, fmt.Errorf("trigger expression must return bool, got %T", out)
	}
	return triggerResult{Trigger: b}, nil
}

// evaluateTriggerDataExpression runs a trigger.when.output expression, which must return a map.
func (e *ExpressionEvaluator) evaluateTriggerDataExpression(ctx context.Context, expression string, exprEnv map[string]any) (map[string]any, error) {
	_ = ctx
	return e.evaluateMapExpression(prefixTriggerData, "trigger data", "trigger data", expression, exprEnv)
}

// evaluateResponseDataExpression runs a trigger.response.output expression with only Response in scope.
func (e *ExpressionEvaluator) evaluateResponseDataExpression(ctx context.Context, expression string, resp HTTPResponse) (map[string]any, error) {
	_ = ctx
	env := map[string]any{
		"Response": responseToExprValue(resp),
	}
	return e.evaluateMapExpression(prefixResponseData, "response data", "response", expression, env)
}

// evaluateSuccessDataExpression runs a success.when.output expression, which must return a map.
func (e *ExpressionEvaluator) evaluateSuccessDataExpression(ctx context.Context, expression string, exprData map[string]any) (map[string]any, error) {
	_ = ctx
	return e.evaluateMapExpression(prefixSuccessData, "success data", "success data", expression, exprData)
}

// enrichWhenExprEnv evaluates whenSpec.Variables (if set) against base and returns a copy of base with
// the result bound to Variables. When no variables expression is configured, base is returned as is.
func (e *ExpressionEvaluator) enrichWhenExprEnv(ctx context.Context, whenSpec promoterv1alpha1.WhenWithOutputSpec, base map[string]any) (map[string]any, error) {
	_ = ctx
	if whenSpec.Variables == nil || strings.TrimSpace(whenSpec.Variables.Expression) == "" {
		return base, nil
	}
	vars, err := e.evaluateMapExpression(prefixWhenVariables, "when.variables", "when.variables", whenSpec.Variables.Expression, base)
	if err != nil {
		return nil, err
	}
	env := make(map[string]any, len(base)+1)
	for k, v := range base {
		env[k] = v
	}
	env["Variables"] = vars
	return env, nil
}

// evaluateTriggerWhenBranch evaluates trigger.when (variables, expression, output) against td.
func (e *ExpressionEvaluator) evaluateTriggerWhenBranch(ctx context.Context, trigger *promoterv1alpha1.TriggerModeSpec, td TemplateData) (shouldFire bool, newTriggerData map[string]any, triggerVariables map[string]any, err error) {
	env, err := e.enrichWhenExprEnv(ctx, trigger.When, td.triggerExprData())
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger.when.variables: %w", err)
	}
	if v, ok := env["Variables"].(map[string]any); ok {
		triggerVariables = v
	}
	result, err := e.evaluateTriggerExpression(ctx, trigger.When.Expression, env)
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger expression: %w", err)
	}
	if trigger.When.Output == nil || strings.TrimSpace(trigger.When.Output.Expression) == "" {
		return result.Trigger, nil, triggerVariables, nil
	}
	data, err := e.evaluateTriggerDataExpression(ctx, trigger.When.Output.Expression, env)
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger data expression: %w", err)
	}
	return result.Trigger, data, triggerVariables, nil
}

// runValidationExpression compiles and runs a success.when expression (no AsBool option).
func (e *ExpressionEvaluator) runValidationExpression(expression string, exprData map[string]any) (any, error) {
	program, err := e.compile(prefixValidation, expression)
	if err != nil {
		return nil, fmt.Errorf("failed to compile validation expression: %w", err)
	}
	out, err := expr.Run(program, exprData)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate validation expression: %w", err)
	}
	return out, nil
}

// evaluateValidationExpressionForEnvironments evaluates success.when for one environment.
func (e *ExpressionEvaluator) evaluateValidationExpressionForEnvironments(ctx context.Context, expression string, exprData map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
	_ = ctx
	out, err := e.runValidationExpression(expression, exprData)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, err
	}
	switch v := out.(type) {
	case bool:
		if v {
			return promoterv1alpha1.CommitPhaseSuccess, nil
		}
		return promoterv1alpha1.CommitPhasePending, nil
	case map[string]any:
		phase, err := parseEnvironmentsPhaseObject(v)
		if err != nil {
			return promoterv1alpha1.CommitPhasePending, err
		}
		return phase, nil
	default:
		return promoterv1alpha1.CommitPhasePending, fmt.Errorf("validation expression must return bool or object { phase }, got %T", out)
	}
}

// evaluateValidationExpressionForPromotionStrategy evaluates success.when once for all environments.
func (e *ExpressionEvaluator) evaluateValidationExpressionForPromotionStrategy(ctx context.Context, expression string, exprData map[string]any) (phase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase, err error) {
	_ = ctx
	out, err := e.runValidationExpression(expression, exprData)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, nil, err
	}
	switch v := out.(type) {
	case bool:
		if v {
			return promoterv1alpha1.CommitPhaseSuccess, nil, nil
		}
		return promoterv1alpha1.CommitPhasePending, nil, nil
	case map[string]any:
		def, perBranch, err := parsePromotionStrategyPhaseObject(v)
		if err != nil {
			return promoterv1alpha1.CommitPhasePending, nil, err
		}
		return def, perBranch, nil
	default:
		return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression (promotionstrategy context) must return bool or object { defaultPhase?, environments? }, got %T", out)
	}
}

// EvaluateHTTPRequestVariables evaluates spec.httpRequest.httpRequestVariables against td.
// It returns (nil, nil) when no expression is configured.
func (e *ExpressionEvaluator) EvaluateHTTPRequestVariables(ctx context.Context, spec *promoterv1alpha1.HTTPRequestVariablesSpec, td TemplateData) (map[string]any, error) {
	_ = ctx
	if spec == nil || strings.TrimSpace(spec.Expression) == "" {
		return nil, nil
	}
	env := td.triggerExprData()
	env["TriggerVariables"] = td.TriggerVariables
	env["urlValuesEncode"] = urlValuesEncode
	return e.evaluateMapExpression(prefixHTTPRequestVariables, "httpRequestVariables", "httpRequestVariables", spec.Expression, env)
}

// urlValuesEncode encodes params as a URL query string (keys sorted, values percent-encoded).
func urlValuesEncode(params map[string]any) string {
	vals := url.Values{}
	for k, v := range params {
		vals.Set(k, fmt.Sprint(v))
	}
	return vals.Encode()
}
