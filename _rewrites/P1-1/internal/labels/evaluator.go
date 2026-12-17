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

// Evaluator compiles and evaluates label expressions, caching compiled programs.
// The zero value is ready to use and is safe for concurrent use.
type Evaluator struct {
	cache sync.Map // expression string -> *vm.Program
}

// Evaluate returns the label names produced by expression.
func (e *Evaluator) Evaluate(expression string, evalCtx ExpressionContext) ([]string, error) {
	program, err := e.compile(expression)
	if err != nil {
		return nil, err
	}

	result, err := expr.Run(program, evalCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate expression: %w", err)
	}

	list, ok := result.([]any)
	if !ok {
		return nil, fmt.Errorf("expression must return []string, got %T", result)
	}
	names := make([]string, 0, len(list))
	for i, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("expression must return []string, got %T at index %d", item, i)
		}
		names = append(names, s)
	}

	if err := ValidateLabelNames(names); err != nil {
		return nil, fmt.Errorf("expression returned invalid label names: %w", err)
	}
	return names, nil
}

// compile returns the cached program for expression, compiling it on first use.
func (e *Evaluator) compile(expression string) (*vm.Program, error) {
	if cached, ok := e.cache.Load(expression); ok {
		program, ok := cached.(*vm.Program)
		if ok {
			return program, nil
		}
		return nil, errors.New("unexpected cached program type")
	}

	// The environment is the ExpressionContext struct itself, so its field names
	// (Spec, PromotionStrategy, Status) are the expression variables and unknown
	// fields are rejected at compile time.
	program, err := expr.Compile(expression, expr.Env(ExpressionContext{}))
	if err != nil {
		return nil, fmt.Errorf("failed to compile expression: %w", err)
	}
	actual, _ := e.cache.LoadOrStore(expression, program)
	if p, ok := actual.(*vm.Program); ok {
		return p, nil
	}
	return program, nil
}
