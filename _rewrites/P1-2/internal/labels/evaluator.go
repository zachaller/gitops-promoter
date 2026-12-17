package labels

import (
	"errors"
	"fmt"
	"sync"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// ExpressionContext is the evaluation environment for pull request label expressions.
// Field names are part of the expression language: expressions refer to them as
// `Spec`, `PromotionStrategy` and `Status`.
type ExpressionContext struct {
	Spec              promoterv1alpha1.ChangeTransferPolicySpec
	PromotionStrategy *promoterv1alpha1.PromotionStrategy
	Status            promoterv1alpha1.ChangeTransferPolicyStatus
}

// errNotStringList prefixes errors for expressions whose result is not a list of strings.
var errNotStringList = errors.New("expression must return []string")

// Evaluator compiles and evaluates label expressions, caching compiled programs by expression
// text. The zero value is ready to use and safe for concurrent use.
type Evaluator struct {
	programs sync.Map // expression string -> *vm.Program
}

// Evaluate returns the label names produced by expression, in expression order.
func (e *Evaluator) Evaluate(expression string, evalCtx ExpressionContext) ([]string, error) {
	program, err := e.compile(expression)
	if err != nil {
		return nil, err
	}

	env := map[string]any{
		"Status":            evalCtx.Status,
		"Spec":              evalCtx.Spec,
		"PromotionStrategy": evalCtx.PromotionStrategy,
	}
	result, err := expr.Run(program, env)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate expression: %w", err)
	}

	list, ok := result.([]any)
	if !ok {
		return nil, fmt.Errorf("%w, got %T", errNotStringList, result)
	}
	names := make([]string, 0, len(list))
	for i, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%w, got %T at index %d", errNotStringList, item, i)
		}
		names = append(names, s)
	}

	if err := ValidateLabelNames(names); err != nil {
		return nil, fmt.Errorf("expression returned invalid label names: %w", err)
	}
	return names, nil
}

// compile returns the cached program for expression, compiling and caching it on first use.
// Compile errors are not cached.
func (e *Evaluator) compile(expression string) (*vm.Program, error) {
	if cached, ok := e.programs.Load(expression); ok {
		//nolint:forcetypeassert // only *vm.Program values are stored
		return cached.(*vm.Program), nil
	}
	program, err := expr.Compile(expression, expr.Env(map[string]any{
		"Status":            promoterv1alpha1.ChangeTransferPolicyStatus{},
		"Spec":              promoterv1alpha1.ChangeTransferPolicySpec{},
		"PromotionStrategy": (*promoterv1alpha1.PromotionStrategy)(nil),
	}))
	if err != nil {
		return nil, fmt.Errorf("failed to compile expression: %w", err)
	}
	actual, _ := e.programs.LoadOrStore(expression, program)
	//nolint:forcetypeassert // only *vm.Program values are stored
	return actual.(*vm.Program), nil
}
