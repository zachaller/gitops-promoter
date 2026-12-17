package webrequest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Compile-cache prefixes; each prefix corresponds to one option set / expression kind.
const (
	prefixTrigger              = "trigger"
	prefixTriggerData          = "triggerdata"
	prefixValidation           = "validation"
	prefixResponseData         = "responsedata"
	prefixWhenVariables        = "whenvariables"
	prefixSuccessData          = "successdata"
	prefixHTTPRequestVariables = "httprequestvariables"
)

// ErrHTTPResponseRequiredWhenTriggerFires is returned by a simulator HTTPEXecutor when the trigger fires
// but no mock response was provided.
var ErrHTTPResponseRequiredWhenTriggerFires = errors.New("HTTPResponse is required when the trigger fires (fill in a mock response, or craft inputs so the trigger does not fire)")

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

// evaluateMapExpression compiles and runs expression with env, requiring a map[string]any result.
// name is used in error messages; runName (when non-empty) replaces it in the evaluation error message.
func (e *ExpressionEvaluator) evaluateMapExpression(prefix, name, runName, expression string, env map[string]any) (map[string]any, error) {
	program, err := e.compile(prefix, expression)
	if err != nil {
		return nil, fmt.Errorf("failed to compile %s expression: %w", name, err)
	}
	out, err := expr.Run(program, env)
	if err != nil {
		if runName == "" {
			runName = name
		}
		return nil, fmt.Errorf("failed to evaluate %s expression: %w", runName, err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s expression must return a map/object, got %T", name, out)
	}
	return m, nil
}

// evaluateTriggerExpression evaluates a trigger.when.expression; it must return a bool.
func (e *ExpressionEvaluator) evaluateTriggerExpression(_ context.Context, expression string, exprEnv map[string]any) (triggerResult, error) {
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

// evaluateTriggerDataExpression evaluates trigger.when.output.expression; it must return a map.
func (e *ExpressionEvaluator) evaluateTriggerDataExpression(_ context.Context, expression string, exprEnv map[string]any) (map[string]any, error) {
	return e.evaluateMapExpression(prefixTriggerData, "trigger data", "", expression, exprEnv)
}

// evaluateResponseDataExpression evaluates trigger.response.output.expression with only Response in scope.
func (e *ExpressionEvaluator) evaluateResponseDataExpression(_ context.Context, expression string, resp HTTPResponse) (map[string]any, error) {
	env := map[string]any{"Response": responseExprValue(resp)}
	return e.evaluateMapExpression(prefixResponseData, "response data", "response", expression, env)
}

// evaluateSuccessDataExpression evaluates success.when.output.expression; it must return a map.
func (e *ExpressionEvaluator) evaluateSuccessDataExpression(_ context.Context, expression string, exprData map[string]any) (map[string]any, error) {
	return e.evaluateMapExpression(prefixSuccessData, "success data", "", expression, exprData)
}

// enrichWhenExprEnv evaluates whenSpec.Variables (when set) against base and returns a copy of base with
// key Variables set to the result. When no variables expression is configured, base is returned as is.
func (e *ExpressionEvaluator) enrichWhenExprEnv(_ context.Context, whenSpec promoterv1alpha1.WhenWithOutputSpec, base map[string]any) (map[string]any, error) {
	if whenSpec.Variables == nil || strings.TrimSpace(whenSpec.Variables.Expression) == "" {
		return base, nil
	}
	vars, err := e.evaluateMapExpression(prefixWhenVariables, "when.variables", "", whenSpec.Variables.Expression, base)
	if err != nil {
		return nil, err
	}
	env := make(map[string]any, len(base)+1)
	maps.Copy(env, base)
	env["Variables"] = vars
	return env, nil
}

// variablesFromEnv returns env["Variables"] when it is a map, else nil.
func variablesFromEnv(env map[string]any) map[string]any {
	if vars, ok := env["Variables"].(map[string]any); ok {
		return vars
	}
	return nil
}

// evaluateTriggerWhenBranch evaluates trigger.when (variables, expression, output) for td.
func (e *ExpressionEvaluator) evaluateTriggerWhenBranch(ctx context.Context, trigger *promoterv1alpha1.TriggerModeSpec, td TemplateData) (shouldFire bool, newTriggerData map[string]any, triggerVariables map[string]any, err error) {
	env, err := e.enrichWhenExprEnv(ctx, trigger.When, td.triggerExprData())
	if err != nil {
		return false, nil, nil, fmt.Errorf("failed to evaluate trigger.when.variables: %w", err)
	}
	triggerVariables = variablesFromEnv(env)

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

// runValidationExpression compiles and runs a success.when.expression.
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

// evaluateValidationExpressionForEnvironments evaluates success.when.expression in environments context:
// bool (true → success, false → pending) or object { phase }.
func (e *ExpressionEvaluator) evaluateValidationExpressionForEnvironments(_ context.Context, expression string, exprData map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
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

// evaluateValidationExpressionForPromotionStrategy evaluates success.when.expression in promotionstrategy
// context: bool or object { defaultPhase?, environments? }.
func (e *ExpressionEvaluator) evaluateValidationExpressionForPromotionStrategy(_ context.Context, expression string, exprData map[string]any) (phase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase, err error) {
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

// EvaluateHTTPRequestVariables evaluates spec.httpRequest.httpRequestVariables. A nil spec or blank
// expression yields (nil, nil).
func (e *ExpressionEvaluator) EvaluateHTTPRequestVariables(_ context.Context, spec *promoterv1alpha1.HTTPRequestVariablesSpec, td TemplateData) (map[string]any, error) {
	if spec == nil || strings.TrimSpace(spec.Expression) == "" {
		return nil, nil
	}
	return e.evaluateMapExpression(prefixHTTPRequestVariables, "httpRequestVariables", "", spec.Expression, httpRequestVariablesExprData(td))
}

// ---- Phase parsing ----

// stringField reads key from m as a string; missing or nil reads as "".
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

// parsePhaseString converts s to a CommitStatusPhase; "" yields def.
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

// phaseField reads key from m as a phase string, defaulting to def when empty.
func phaseField(m map[string]any, key string, def promoterv1alpha1.CommitStatusPhase) (promoterv1alpha1.CommitStatusPhase, error) {
	s, err := stringField(m, key)
	if err != nil {
		return "", err
	}
	return parsePhaseString(s, def)
}

// parseEnvironmentsPhaseObject parses the { phase } object returned in environments context.
func parseEnvironmentsPhaseObject(m map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
	for _, k := range []string{"defaultPhase", "environments"} {
		if _, ok := m[k]; ok {
			return "", fmt.Errorf("validation expression object must be { phase } in environments context, got key %q, which is only supported with mode.context: promotionstrategy", k)
		}
	}
	return phaseField(m, "phase", promoterv1alpha1.CommitPhasePending)
}

// parsePromotionStrategyPhaseObject parses the { defaultPhase?, environments? } object returned in
// promotionstrategy context.
func parsePromotionStrategyPhaseObject(m map[string]any) (promoterv1alpha1.CommitStatusPhase, map[string]promoterv1alpha1.CommitStatusPhase, error) {
	def, err := phaseField(m, "defaultPhase", promoterv1alpha1.CommitPhasePending)
	if err != nil {
		return "", nil, fmt.Errorf("validation expression defaultPhase: %w", err)
	}

	rawEnvs, ok := m["environments"]
	if !ok || rawEnvs == nil {
		return def, nil, nil
	}
	items, ok := rawEnvs.([]any)
	if !ok {
		return "", nil, fmt.Errorf("validation expression environments must be an array, got %T", rawEnvs)
	}
	if len(items) == 0 {
		return def, nil, nil
	}

	perBranch := make(map[string]promoterv1alpha1.CommitStatusPhase, len(items))
	for i, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			return "", nil, fmt.Errorf("validation expression environments[%d] must be object with branch and phase, got %T", i, item)
		}
		branch, err := stringField(obj, "branch")
		if err != nil {
			return "", nil, fmt.Errorf("validation expression environments[%d]: %w", i, err)
		}
		if branch == "" {
			return "", nil, fmt.Errorf("validation expression environments[%d]: branch is required", i)
		}
		phase, err := phaseField(obj, "phase", def)
		if err != nil {
			return "", nil, fmt.Errorf("validation expression environments[%d]: %w", i, err)
		}
		if _, dup := perBranch[branch]; dup {
			return "", nil, fmt.Errorf("validation expression environments[%d]: duplicate branch %q", i, branch)
		}
		perBranch[branch] = phase
	}
	return def, perBranch, nil
}

// aggregatePhase folds per-branch phases: empty → pending, any failure → failure, all success → success,
// else pending.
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

// resolvePhaseForBranch returns phasePerBranch[branch] when present, else defaultPhase.
func resolvePhaseForBranch(branch string, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) promoterv1alpha1.CommitStatusPhase {
	if phasePerBranch != nil {
		if p, ok := phasePerBranch[branch]; ok {
			return p
		}
	}
	return defaultPhase
}

// getPhasesByBranch returns the resolved phase for every environment branch in envs.
func getPhasesByBranch(envs []promoterv1alpha1.Environment, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) map[string]promoterv1alpha1.CommitStatusPhase {
	out := make(map[string]promoterv1alpha1.CommitStatusPhase, len(envs))
	for _, env := range envs {
		out[env.Branch] = resolvePhaseForBranch(env.Branch, defaultPhase, phasePerBranch)
	}
	return out
}
