---
specmd: 1
id: internal.labels
title: Pull request label validation, diffing and expression evaluation
package: github.com/argoproj-labs/gitops-promoter/internal/labels
dir: internal/labels
implements:
  - internal/labels/evaluator.go
  - internal/labels/validate.go
generated: []
tests:
  - internal/labels/labels_test.go
  - internal/labels/suite_test.go
test_cmd: go test ./internal/labels/
depends_on:
  - api.v1alpha1
---

## Purpose

Helpers for the SCM labels that the promoter puts on pull requests. The ChangeTransferPolicy
controller computes desired labels by evaluating a user expression ([[internal.controller--changetransferpolicy]]);
the PullRequest controller validates them, diffs them against what it previously applied, and only
ever removes labels it owns ([[internal.controller--pullrequest]]).

## Concepts

- **desired**: labels the PullRequest spec asks for (`pr.Spec.Labels`).
- **applied**: labels the promoter previously applied (`pr.Status.AppliedLabels`). Only these are the
  promoter's to remove; any other label on the SCM belongs to someone else.
- **managed set**: desired ∪ applied.

## API

```go
package labels

import (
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

// Evaluator compiles and evaluates label expressions, caching compiled programs (see S1).
// The zero value MUST be ready to use (callers write `&Evaluator{}` or embed it by value).
type Evaluator struct{ /* unexported fields only */ }

// Evaluate returns the label names produced by expression (see B5–B9).
func (e *Evaluator) Evaluate(expression string, evalCtx ExpressionContext) ([]string, error)

// ValidateLabelNames checks names against PullRequest CRD admission rules (B1–B4).
func ValidateLabelNames(names []string) error

// SetsEqual reports whether a and b contain the same elements, ignoring order (B10).
func SetsEqual(a, b []string) bool

// Diff returns sorted labels to add and to remove when moving from applied to desired (B11).
func Diff(desired, applied []string) (toAdd, toRemove []string)

// ObservedManaged returns the SCM labels that are inside the managed set, sorted (B12).
func ObservedManaged(desired, applied, scm []string) []string
```

## Behavior

- **B1** `ValidateLabelNames` MUST return an error when more than 10 names are given:
  `at most 10 labels allowed, got <n>`.
- **B2** Names are checked in index order; the first failing name determines the error. For each name:
  1. empty → `label at index <i> must not be empty`;
  2. more than 50 **runes** (not bytes) → `label "<name>" exceeds maximum length of 50 characters`;
  3. contains `\n`, `\r` or NUL (`\x00`) → `label "<name>" contains invalid characters (newlines and NUL are not allowed)`;
  4. equal to an earlier name → `duplicate label "<name>"`.
- **B3** A nil or empty slice is valid.
- **B4** Exactly 50 multi-byte runes (e.g. 50 × `é`) is valid.
- **B5** `Evaluate` MUST compile the expression with the `github.com/expr-lang/expr` library, declaring an
  environment whose variables are `Status` (`ChangeTransferPolicyStatus`), `Spec`
  (`ChangeTransferPolicySpec`) and `PromotionStrategy` (`*PromotionStrategy`, may be nil at run time),
  so unknown fields are compile errors. Compile failure → error wrapping the cause with prefix
  `failed to compile expression: `.
- **B6** The program runs against the values from `evalCtx` under the same three names. Runtime failure
  (e.g. index out of range) → error with prefix `failed to evaluate expression: `.
- **B7** The result MUST be a list (`[]any` as produced by expr). Anything else, including `nil`, →
  `expression must return []string, got <%T of value>` (for nil: `expression must return []string, got <nil>`).
  A non-string element → `expression must return []string, got <%T of element> at index <i>` (e.g.
  `expression must return []string, got int at index 0`).
- **B8** The converted names are validated with `ValidateLabelNames`; a failure →
  `expression returned invalid label names: <validation error>` (wrapped).
- **B9** On success the result keeps expression order. An empty list expression (`[]`) MUST return a
  non-nil empty slice `[]string{}`.
- **B10** `SetsEqual` MUST NOT mutate its arguments. Different lengths → false; both empty (nil and
  `[]string{}` are equivalent) → true; otherwise compare sorted copies element by element, so inputs are
  compared as multisets (`[a a b]` ≠ `[a b b]`).
- **B11** `Diff`: `toAdd` = elements of desired not in applied; `toRemove` = elements of applied not in
  desired. Both sorted ascending; each is nil when empty. Duplicates in an input are not removed (a
  label appearing twice in desired and absent from applied appears twice in toAdd). Labels on the SCM
  that are not in applied are never removed (ownership rule).
- **B12** `ObservedManaged`: if desired ∪ applied is empty, return nil. Otherwise return, sorted
  ascending, the elements of scm that are in desired ∪ applied, keeping duplicates from scm (so a label
  still applied but no longer desired is reported until it is removed). When the managed set is
  non-empty but nothing in scm matches, return a non-nil empty slice.
- **B13** Whenever `Evaluate` returns an error, the returned slice is nil.

## Errors

- **E1** All error strings in B1, B2, B5–B8 are normative; tests match some exactly and others by substring.

## State and Concurrency

- **S1** `Evaluator` MUST be safe for concurrent use by multiple goroutines and SHOULD cache compiled
  programs keyed by expression text, so repeated evaluation does not recompile.

## Examples

- **EX1** `Diff([a c], [a b])` → toAdd `[c]`, toRemove `[b]`.
- **EX2** `ObservedManaged([lgtm approved], [lgtm approved], [approved tide/merge])` → `[approved]`.
- **EX3** `ObservedManaged([lgtm], [lgtm approved], [lgtm approved])` → `[approved lgtm]`.
- **EX4** `ObservedManaged(nil, nil, [tide/merge])` → `nil`.
- **EX5** Expression
  `len(Status.Proposed.CommitStatuses) > 0 && all(Status.Proposed.CommitStatuses, {.Phase == 'success'}) ? ['lgtm', 'approved'] : []`
  with one proposed commit status in phase `success` → `[lgtm approved]`.
- **EX6** `PromotionStrategy == nil ? ['lgtm'] : ['other']` with a zero context → `[lgtm]`.

## Freedom

- Whether the expr environment is declared with a map or a struct, as long as the three variable names
  and their types match B5 and `PromotionStrategy` can be nil.
- Whether errors use sentinels or `%w` wrapping, as long as the message text matches.
- Cache data structure (`sync.Map`, mutex+map, LRU) and whether compile errors are cached.
- File split between evaluator and validation code; helper names.
- Implementation of the newline/NUL check (regexp or byte scan).
