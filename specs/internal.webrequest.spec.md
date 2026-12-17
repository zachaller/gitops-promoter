---
specmd: 1
id: internal.webrequest
title: WebRequestCommitStatus reconcile core (expressions, templates, HTTP decision, status)
package: github.com/argoproj-labs/gitops-promoter/internal/webrequest
dir: internal/webrequest
implements:
  - internal/webrequest/cache.go
  - internal/webrequest/environments.go
  - internal/webrequest/evaluator.go
  - internal/webrequest/reconcile.go
  - internal/webrequest/state.go
  - internal/webrequest/templatedata.go
generated: []
tests:
  - internal/webrequest/evaluator_test.go
  - internal/webrequest/reconcile_test.go
  - internal/webrequest/suite_test.go
test_cmd: go test ./internal/webrequest/
depends_on:
  - api.v1alpha1
  - internal.types.constants
  - internal.utils
---

## Purpose

Pure reconcile logic for `WebRequestCommitStatus` (WRCS): decides per reconcile whether to send the
configured HTTP request (polling interval or trigger expression), evaluates
[expr](https://github.com/expr-lang/expr) expressions (`trigger.when`, `success.when`, outputs,
variables), renders the request's Go templates, computes the commit-status phase per environment
branch, writes `wrcs.Status.Environments` / `wrcs.Status.PromotionStrategyContext`, and emits one
CommitStatus per applicable environment through an injected emitter. It has no dependency on a
Kubernetes client or HTTP transport: the WRCS controller
([[internal.controller--webrequestcommitstatus]]) injects a real HTTP executor and SSA CommitStatus
upsert; the simulator (`webrequestsimulator/internal/simulate`) injects mocks.

## Concepts

- **applicable environments**: `utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)`
  (environments whose proposed/active commit-status selectors include the key), in PromotionStrategy order.
- **reported SHA** of a branch: from the PromotionStrategy status entry of that branch:
  `Active.Hydrated.Sha` when `ReportOn == constants.CommitRefActive` (`active`), else
  `Proposed.Hydrated.Sha`.
- **context**: `wrcs.Spec.Mode.Context` — `environments` (one decision/request per branch; the default)
  or `promotionstrategy` (`promoterv1alpha1.ContextPromotionStrategy`: one shared decision/request for
  all branches, optionally per-branch phases).
- **mode**: `Spec.Mode.Polling` (`Interval`) or `Spec.Mode.Trigger` (`When`, `Response`, `RequeueDuration`).
- **expression env**: map of variables passed to `expr.Run`. Expressions are compiled with
  `expr.Compile(expression, opts...)` WITHOUT a typed env (variables are dynamic, so `{"threshold": 3}`
  yields Go `int` 3; unknown identifiers are nil at run time, not compile errors).

## API

```go
package webrequest

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"github.com/golang/groupcache/lru"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// ErrHTTPResponseRequiredWhenTriggerFires is returned by a simulator HTTPEXecutor when the trigger fires
// but no mock response was provided. Message verbatim (L2).
var ErrHTTPResponseRequiredWhenTriggerFires = errors.New("HTTPResponse is required when the trigger fires (fill in a mock response, or craft inputs so the trigger does not fire)")

// TemplateData is the data for Go templates (URL, method, headers, body, description, URL) and, via
// triggerExprData / successWhenExprData, for expressions. Field names are user-facing (templates use
// {{ .Branch }}, {{ index .HTTPRequestVariables "k" }} …).
type TemplateData struct {
	NamespaceMetadata      NamespaceMetadata
	PromotionStrategy      *promoterv1alpha1.PromotionStrategy
	WebRequestCommitStatus *promoterv1alpha1.WebRequestCommitStatus
	TriggerOutput          map[string]any // last persisted trigger.when.output result
	ResponseOutput         map[string]any // last persisted trigger.response.output result
	SuccessOutput          map[string]any // last persisted success.when.output result
	TriggerVariables       map[string]any // trigger.when.variables result this reconcile (nil if unset)
	SuccessVariables       map[string]any // success.when.variables result this reconcile (nil if unset)
	HTTPRequestVariables   map[string]any // httpRequest.httpRequestVariables result (nil if unset)
	Branch                 string         // environment branch being processed ("" for the shared promotionstrategy request)
	Phase                  string         // previous phase for expressions; current phase for CommitStatus templates
}

// NamespaceMetadata holds the WRCS namespace's labels and annotations.
type NamespaceMetadata struct {
	Labels      map[string]string
	Annotations map[string]string
}

// HTTPResponse is the raw HTTP response, exposed to expressions as Response.
type HTTPResponse struct {
	Body       any
	Headers    map[string][]string
	StatusCode int
}

// HTTPEXecutor performs the HTTP round-trip (auth, transport) for a request the engine already rendered
// (B27). The executor MUST NOT re-render templates: status lastRequest.url is the URL passed here.
type HTTPEXecutor interface {
	Execute(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, rendered RenderedHTTPRequest) (HTTPResponse, error)
}

// CommitStatusEmitter creates or updates one CommitStatus per environment per reconcile.
type CommitStatusEmitter interface {
	EmitCommitStatus(
		ctx context.Context,
		wrcs *promoterv1alpha1.WebRequestCommitStatus,
		repositoryRefName, branch, sha string,
		phase promoterv1alpha1.CommitStatusPhase,
		td TemplateData,
	) (*promoterv1alpha1.CommitStatus, error)
}

// RenderedHTTPRequest is a fully rendered HTTP request (diagnostics / executor input).
type RenderedHTTPRequest struct {
	Branch  string
	Method  string
	URL     string
	Headers map[string]string
	Body    string
}

// BuildRenderedHTTPRequestFromTemplates renders spec.httpRequest (B30–B34).
func BuildRenderedHTTPRequestFromTemplates(wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) (RenderedHTTPRequest, error)

// Reconciler runs reconcile logic with injected HTTP execution and CommitStatus emission.
type Reconciler struct {
	httpExec      HTTPEXecutor
	commitEmitter CommitStatusEmitter
}

func NewReconciler(httpExec HTTPEXecutor, commitEmitter CommitStatusEmitter) *Reconciler

// Context=environments reconcile (B40–B49).
func (r *Reconciler) ReconcileWebRequestCommitStatusEnvironments(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, requeueAfter time.Duration, err error)

// Context=promotionstrategy reconcile (B50–B58).
func (r *Reconciler) ReconcileWebRequestCommitStatusPromotionStrategy(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, requeueAfter time.Duration, err error)

// ---- Expression evaluator ----

// ExpressionEvaluator compiles and runs expressions with an LRU compile cache. Safe for concurrent use.
type ExpressionEvaluator struct {
	cache *compileCache
}

// NewExpressionEvaluator returns an evaluator with an empty cache of capacity maxCompiledExpressionCacheEntries.
func NewExpressionEvaluator() *ExpressionEvaluator

// newExpressionEvaluatorWithCompileCacheMax returns an evaluator whose LRU capacity is maxEntries (tests).
func newExpressionEvaluatorWithCompileCacheMax(maxEntries int) *ExpressionEvaluator

// defaultExpressionEvaluator is the process-wide evaluator used by the Reconciler methods.
var defaultExpressionEvaluator = NewExpressionEvaluator()

const maxCompiledExpressionCacheEntries = 4096

// expressionCacheKey identifies a compiled program; Prefix separates option sets (L1).
type expressionCacheKey struct {
	Prefix     string
	Expression string
}

// compileCache is a mutex-guarded github.com/golang/groupcache/lru cache of *vm.Program.
// Both get and put take the exclusive lock (lru.Get mutates recency state; see S1).
type compileCache struct {
	lru *lru.Cache
	mu  sync.Mutex
}

func newCompileCache(maxEntries int) *compileCache                      // maxEntries < 1 → maxCompiledExpressionCacheEntries
func (c *compileCache) get(key expressionCacheKey) (*vm.Program, bool)  // LRU get (updates recency)
func (c *compileCache) put(key expressionCacheKey, program *vm.Program) // LRU add

// EvaluateHTTPRequestVariables evaluates spec.httpRequest.httpRequestVariables (B12).
func (e *ExpressionEvaluator) EvaluateHTTPRequestVariables(ctx context.Context, spec *promoterv1alpha1.HTTPRequestVariablesSpec, td TemplateData) (map[string]any, error)

// Unexported evaluator methods used by the unit's tests (B4–B11).
func (e *ExpressionEvaluator) evaluateTriggerExpression(ctx context.Context, expression string, exprEnv map[string]any) (triggerResult, error)
func (e *ExpressionEvaluator) evaluateTriggerDataExpression(ctx context.Context, expression string, exprEnv map[string]any) (map[string]any, error)
func (e *ExpressionEvaluator) evaluateTriggerWhenBranch(ctx context.Context, trigger *promoterv1alpha1.TriggerModeSpec, td TemplateData) (shouldFire bool, newTriggerData map[string]any, triggerVariables map[string]any, err error)
func (e *ExpressionEvaluator) evaluateValidationExpressionForEnvironments(ctx context.Context, expression string, exprData map[string]any) (promoterv1alpha1.CommitStatusPhase, error)
func (e *ExpressionEvaluator) evaluateValidationExpressionForPromotionStrategy(ctx context.Context, expression string, exprData map[string]any) (phase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase, err error)
func (e *ExpressionEvaluator) evaluateResponseDataExpression(ctx context.Context, expression string, resp HTTPResponse) (map[string]any, error)
func (e *ExpressionEvaluator) evaluateSuccessDataExpression(ctx context.Context, expression string, exprData map[string]any) (map[string]any, error)
func (e *ExpressionEvaluator) enrichWhenExprEnv(ctx context.Context, whenSpec promoterv1alpha1.WhenWithOutputSpec, base map[string]any) (map[string]any, error)

// triggerResult is the result of evaluateTriggerExpression.
type triggerResult struct {
	Trigger bool
}

// ---- Pure helpers used by the unit's tests ----

func urlValuesEncode(params map[string]any) string                     // B13
func (td TemplateData) triggerExprData() map[string]any                 // B1
func successWhenExprData(td TemplateData, resp *HTTPResponse) map[string]any // B2
func aggregatePhase(phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) string // B22
func resolvePhaseForBranch(branch string, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) promoterv1alpha1.CommitStatusPhase // B23
func getPhasesByBranch(envs []promoterv1alpha1.Environment, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) map[string]promoterv1alpha1.CommitStatusPhase // B24
```

## Behavior

### Expression environments

- **B1** `td.triggerExprData()` returns a new map with exactly the keys `Branch` (string), `Phase`
  (string), `PromotionStrategy`, `WebRequestCommitStatus`, `TriggerOutput`, `ResponseOutput`,
  `SuccessOutput` (the map values, possibly nil) and `NamespaceMetadata` (the `NamespaceMetadata` struct
  value, not a map). This env is used for `trigger.when.variables`, `trigger.when.expression` and
  `trigger.when.output`.
- **B2** `successWhenExprData(td, resp)` = `triggerExprData()` plus key `Response`: when `resp != nil` a
  `map[string]any{"StatusCode": int, "Body": any, "Headers": map[string][]string}`; otherwise the key is
  present with value nil.
- **B3** HTTP-request-variables env = `triggerExprData()` plus `TriggerVariables` (td.TriggerVariables)
  and `urlValuesEncode` (the Go function of B13, callable from expressions).

### Evaluator

- **B4** Compilation: look up `expressionCacheKey{Prefix, Expression}` in the evaluator's cache; on miss
  `expr.Compile(expression, opts...)` (compile error → `failed to compile expression: %w`), then store.
  Only trigger expressions use the option `expr.AsBool()`; all others use no options. Prefixes per L1.
- **B5** `evaluateTriggerExpression`: compile (error → `failed to compile trigger expression: %w`), run
  with `exprEnv` (error → `failed to evaluate trigger expression: %w`); a non-bool result →
  `trigger expression must return bool, got %T`. Returns `triggerResult{Trigger: b}`.
- **B6** `evaluateTriggerDataExpression`, `evaluateResponseDataExpression`,
  `evaluateSuccessDataExpression`, when.variables and httpRequestVariables evaluation all require a
  `map[string]any` result, else `<name> expression must return a map/object, got %T` where `<name>` is
  `trigger data`, `response data`, `success data`, `when.variables`, `httpRequestVariables` respectively.
  Compile/run failures are wrapped as `failed to compile <name> expression: %w` /
  `failed to evaluate <name> expression: %w` (response data run error reads
  `failed to evaluate response expression: %w`).
- **B7** `evaluateResponseDataExpression(expression, resp)` runs with env
  `{"Response": {"StatusCode", "Body", "Headers"}}` only (no other variables).
- **B8** `enrichWhenExprEnv(whenSpec, base)`: if `whenSpec.Variables` is nil or its `Expression` is blank
  after `strings.TrimSpace`, return `base` itself unchanged. Otherwise evaluate the variables expression
  against `base` (B6, name `when.variables`; errors returned unwrapped beyond B6) and return a NEW map =
  copy of base + key `Variables` set to the result (base MUST NOT be mutated).
- **B9** `evaluateTriggerWhenBranch(trigger, td)`: env = `enrichWhenExprEnv(trigger.When,
  td.triggerExprData())` (error → `failed to evaluate trigger.when.variables: %w`); triggerVariables =
  env["Variables"] if it is a `map[string]any`, else nil; run `trigger.When.Expression` via B5 (error →
  `failed to evaluate trigger expression: %w`); if `trigger.When.Output` is nil or its expression blank,
  return `(shouldFire, nil, triggerVariables, nil)`; else run the output expression with the same env
  via `evaluateTriggerDataExpression` (error → `failed to evaluate trigger data expression: %w`) and
  return its map as newTriggerData.
- **B10** `evaluateValidationExpressionForEnvironments` (prefix `validation`, no AsBool): compile error →
  `failed to compile validation expression: %w`; run error → `failed to evaluate validation expression: %w`.
  Result `bool`: true → `success`, false → `pending`. Result `map[string]any` → parsed with B20.
  Anything else → error `validation expression must return bool or object { phase }, got %T`.
  On error the returned phase is `pending`.
- **B11** `evaluateValidationExpressionForPromotionStrategy` (same prefix/cache entry as B10): bool true →
  (`success`, nil); false → (`pending`, nil); map → B21 (defaultPhase, per-branch map); anything else →
  error `validation expression (promotionstrategy context) must return bool or object { defaultPhase?, environments? }, got %T`.
- **B12** `EvaluateHTTPRequestVariables(spec, td)`: spec nil or blank (TrimSpace) expression →
  `(nil, nil)`. Otherwise evaluate (prefix `httprequestvariables`) with the env of B3; result must be a
  map (B6).
- **B13** `urlValuesEncode(params)`: build `url.Values`, `Set(k, fmt.Sprint(v))` for each entry, return
  `vals.Encode()` (keys sorted, spaces as `+`, e.g. `{"limit":"25","q":"hello world"}` →
  `limit=25&q=hello+world`; `{"query": "Namespace:petclinic-dev+Violation State:ACTIVE"}` →
  `query=Namespace%3Apetclinic-dev%2BViolation+State%3AACTIVE`; empty map → `""`; `{"limit": 25}` → `limit=25`).
- **B14** Compile cache: an LRU (`github.com/golang/groupcache/lru`) with capacity
  `maxCompiledExpressionCacheEntries` (4096) by default; `get` updates recency (so it must take an
  exclusive lock or otherwise be race-free); adding beyond capacity evicts the least recently used
  entry. E.g. capacity 2, evaluate trigger `true`, `false`, `1==1` → key (`trigger`,`true`) is gone,
  (`trigger`,`false`) present.

### Phase parsing

- **B20** `{ phase }` object (environments context): if the object has key `defaultPhase` or
  `environments` → error `validation expression object must be { phase } in environments context, got key "<k>", which is only supported with mode.context: promotionstrategy`
  (keys checked in that order). Otherwise `phase` via the string rules below, empty/missing → `pending`.
- **B21** `{ defaultPhase?, environments? }` object (promotionstrategy context): `defaultPhase` string
  (missing/nil/empty → `pending`). If `environments` missing or nil or an empty array → (default, nil).
  If not `[]any` → `validation expression environments must be an array, got %T`. Each item must be a
  `map[string]any` (`validation expression environments[%d] must be object with branch and phase, got %T`);
  `branch` must be a non-empty string (`validation expression environments[%d]: branch is required`);
  `phase` string, empty → defaultPhase; duplicate branch →
  `validation expression environments[%d]: duplicate branch "<b>"`. Returns (default, map).
  Errors on `defaultPhase` are prefixed `validation expression defaultPhase: `.
  - **B21.1** Check order: defaultPhase (type, then value) before `environments`; per item: object
    check, `branch` type (prefix `validation expression environments[%d].branch: `), empty branch,
    `phase` type and value (prefix `validation expression environments[%d].phase: `), then duplicate.
    The first failure is returned; every error path returns phase `pending` and a nil map.
- **B21a** String fields: a missing or nil key reads as `""`; a non-string value →
  `field "<key>" must be a string, got %T`. Phase strings: `success`, `pending`, `failure`; `""` → the
  given default; anything else → `unrecognized phase "<s>", must be one of: success, pending, failure`.
- **B22** `aggregatePhase(m)`: empty/nil → `"pending"`; any `failure` → `"failure"`; all `success` →
  `"success"`; else `"pending"`.
- **B23** `resolvePhaseForBranch(b, def, m)`: `m[b]` if m non-nil and contains b, else `def`.
- **B24** `getPhasesByBranch(envs, def, m)`: map with one entry per env branch, value per B23.

### HTTP decision and outcome (shared by both contexts)

- **B25** Decision: `shouldFire` starts true. If `Mode.Polling != nil` and the last request time is
  non-nil and `time.Since(last) < Polling.Interval` → false. If `Mode.Trigger != nil`, the decision is
  entirely B9's result (polling ignored): shouldFire, newTriggerData, triggerVariables; a B9 error →
  `failed to evaluate trigger.when: %w`. Then `td.TriggerVariables` = triggerVariables.
- **B26** Not firing ("carry forward"): env = `enrichWhenExprEnv(Success.When, successWhenExprData(td,
  nil))` (error → `failed to evaluate success.when.variables: %w`); successVariables = env["Variables"]
  if a map; phase via B10/B11 according to context (error → `failed to evaluate success.when expression: %w`);
  success output via B28. The previous status's `lastRequest` (`method`, `url`, `time`,
  `responseStatusCode`) and ResponseOutput are carried over unchanged (B42 state).
- **B27** Firing: first `EvaluateHTTPRequestVariables(Spec.HTTPRequest.HTTPRequestVariables, td)` (error →
  `failed to evaluate httpRequestVariables: %w`) and set `td.HTTPRequestVariables`; then render the
  request once with `BuildRenderedHTTPRequestFromTemplates(wrcs, td)` (B30–B34; error →
  `failed to render HTTP request: %w`, no `Execute` call — e.g. an empty or invalid method fails here, so
  specs used with a firing request MUST carry a valid method and URL); then
  `exec.Execute(ctx, wrcs, rendered)` (error → `HTTP request execution: %w`, propagated to the caller
  unchanged). With the response: last request time = now, last response status code = response.StatusCode,
  last request URL = `rendered.URL`, last request method = `rendered.Method`. Errors of the response
  evaluation below (response data, success.when.variables, validation, success output) are additionally
  wrapped `failed to evaluate httpResponse for status: %w`.
  If `Mode.Trigger != nil && Mode.Trigger.Response != nil`, run `evaluateResponseDataExpression(
  Trigger.Response.Output.Expression, response)` (error → `failed to evaluate response data expression: %w`),
  JSON-marshal the map as the new ResponseOutput and also set `td.ResponseOutput` to it. Otherwise the
  new ResponseOutput is nil. Then as B26 but with `successWhenExprData(td, &response)` (phase error →
  `failed to evaluate validation expression: %w`).
- **B28** Success output: if `Success.When.Output` is nil or its expression is empty → nil; else
  `evaluateSuccessDataExpression` with the same env (error → `failed to evaluate success.when.output expression: %w`)
  and JSON-marshal the map.
- **B29** Requeue: `Mode.Polling.Interval` if polling; else `Mode.Trigger.RequeueDuration` if trigger;
  else 0.

### Request rendering

- **B30** Method: start from deprecated `Spec.HTTPRequest.Method`. If `MethodTemplate != ""`, render it
  with `utils.RenderStringTemplate(tmpl, td)` (error → `failed to render method template: %w`) and use
  `strings.ToUpper(strings.TrimSpace(rendered))`.
- **B31** The method MUST be one of `GET`, `POST`, `PUT`, `PATCH`, `DELETE`, else error
  `invalid HTTP method "<m>" (must be one of GET, POST, PUT, PATCH, DELETE)` (also for empty).
- **B32** URL: render `URLTemplate` (error → `failed to render URL template: %w`). `Branch` = `td.Branch`.
- **B33** Body: if `BodyTemplate != ""` render it (error → `failed to render body template: %w`), else `""`.
- **B34** Headers: nil when `HeaderTemplates` is empty; else a map rendering each value (error →
  `failed to render header template "<name>": %w`).
  Headers are rendered in map iteration order, so when several header templates fail, which name is
  reported is unspecified.

### Context = environments

- **B40** Take a deep-copy snapshot of wrcs (used as `td.WebRequestCommitStatus`) and index the previous
  `Status.Environments` by branch. Resolve applicable envs and the reported SHA for each; a missing PS
  status entry → `environment "<b>" not found in PromotionStrategy status`; empty SHA →
  `no SHA available for environment "<b>" (reportOn: "<r>")`; both wrapped as
  `failed to resolve current SHAs: %w` and returned before touching status.
- **B41** Then set `Status.PromotionStrategyContext = nil` and rebuild `Status.Environments` from scratch
  in applicable order, starting from a non-nil empty slice (so zero applicable envs leaves `[]`, which
  serializes like nil). In both contexts every `EmitCommitStatus` call passes
  `ps.Spec.RepositoryReference.Name` as `repositoryRefName`.
- **B42** Previous state per branch: Phase, `LastRequest.{Time, ResponseStatusCode, URL, Method}`, ResponseOutput,
  SuccessOutput, LastSuccessfulSha, and TriggerOutput/ResponseOutput/SuccessOutput unmarshalled to maps
  (unmarshal errors are logged and leave the map nil). td = `{Branch, Phase: previous phase,
  PromotionStrategy: ps, WebRequestCommitStatus: snapshot, NamespaceMetadata, TriggerOutput,
  ResponseOutput, SuccessOutput}` from previous state.
  - **B42.1** With no previous entry for the branch, the previous state is the zero value: Phase is
    `""` (not `pending`), all outputs and maps nil. So `td.Phase` is `""` on a branch's first reconcile.
- **B43** Skip fast path (B43 and B52 compare `ReportOn` literally to `proposed`; `""` never skips, as
  the CRD defaults it to `proposed`): if `Mode.Polling != nil` and `ReportOn == "proposed"` and a previous entry
  exists with Phase `success` and LastSuccessfulSha == the current reported SHA: append the previous
  entry unchanged to Status.Environments; set `td.SuccessVariables` by evaluating
  `enrichWhenExprEnv(Success.When, successWhenExprData(td, nil))` (on error log at info and use nil);
  emit the CommitStatus with phase `success` and that td (td.Phase stays the previous phase, `success`);
  no HTTP request. Emit error → `failed to upsert CommitStatus for skipped environment "<b>": %w`.
- **B44** Otherwise decide (B25; error → `trigger decision for environment "<b>": %w`) and fire or carry
  forward (B26/B27; errors returned as is).
- **B45** LastSuccessfulSha := reported SHA when the new phase is `success`, else keep the previous
  value. (The engine does not report phase transitions; callers compare phases themselves.)
- **B46** Append `{Branch, ReportedSha, LastSuccessfulSha, Phase, LastRequest:
  WebRequestCommitStatusLastRequest{Method, URL, Time, ResponseStatusCode} (from B26/B27: this request's values
  when fired, else the previous ones), TriggerOutput: JSON(newTriggerData) or nil, ResponseOutput, SuccessOutput}`.
  Note TriggerOutput is nil when no trigger output expression ran this reconcile (it is NOT carried).
- **B47** Emit with td' = td with ResponseOutput / TriggerOutput / SuccessOutput replaced by the new
  values when non-nil (and JSON decodes to a non-nil map), `Phase` = new phase, `TriggerVariables`,
  `SuccessVariables` = this reconcile's results. Emit error →
  `failed to upsert CommitStatus for environment "<b>": %w`.
- **B48** On any error after B41, before returning, `Status.Environments` MUST be completed with the
  previous status entries of applicable branches not yet appended (in applicable order), so HTTP
  dedupe/trigger state of unreached environments is not lost.
- **B49** Success returns (commitStatuses in applicable order, B29 requeue, nil).

### Context = promotionstrategy

- **B50** If there are no applicable envs: set `Status.Environments = nil`,
  `Status.PromotionStrategyContext = nil`, return (nil, 0, nil).
- **B51** Resolve SHAs as B40 (wrapped `failed to resolve current SHAs (context=promotionstrategy): %w`).
  Previous state comes from `Status.PromotionStrategyContext`: Phase = `aggregatePhase` of its
  PhasePerBranch, PhasePerBranch map, `LastRequest.{Time, ResponseStatusCode, URL, Method}`, outputs (as B42).
  - **B51.1** When `Status.PromotionStrategyContext` is nil the previous state is the zero value
    (Phase `""`, PhasePerBranch nil), so B53's td.Phase and B55's previous resolved phase are `""`.
    Only a non-nil context with an empty PhasePerBranch gives `aggregatePhase(nil)` = `pending`.
- **B52** Skip fast path: if `Mode.Polling != nil` and `ReportOn == "proposed"` and a previous context
  exists with non-empty `LastSuccessfulShas` and for every applicable branch the previous phase is
  `success` and the last successful SHA equals the current SHA: build base td `{Phase: "success",
  Branch: "", ps, snapshot, ns, previous outputs}`, compute SuccessVariables once as in B43, emit
  `success` for each env with td.Branch set to that env; then `Status.Environments = nil`, context =
  copy of the previous; return (statuses, requeue, nil). Emit error →
  `failed to upsert CommitStatus for skipped environment "<b>" (context=promotionstrategy): %w`.
- **B53** Otherwise one shared td with `Branch: ""` and previous aggregate phase; decide (error →
  `trigger decision (context=promotionstrategy): %w`) and fire or carry forward once (B26/B27, using B11).
- **B54** Last successful SHAs: start from the previous context's `LastSuccessfulShas`; for each
  applicable branch whose resolved phase (B23 with the result's default and per-branch map) is
  `success`, set it to the current SHA.
- **B55** (No transition list is computed or returned; callers compare per-branch phases themselves.)
- **B56** Before emitting, set `Status.Environments = nil` and `Status.PromotionStrategyContext =
  {PhasePerBranch: entries for every applicable branch (B24) sorted by branch, LastRequest:
  {Method, URL, Time, ResponseStatusCode} (as B46), TriggerOutput: JSON(newTriggerData) or nil, ResponseOutput, SuccessOutput,
  LastSuccessfulShas: sorted by branch, nil when empty}` — so a failing emit still records that the
  request was sent.
- **B57** Emit per applicable env with td' (as B47) where Branch = env branch and Phase = that branch's
  resolved phase. Emit error → `failed to upsert CommitStatus for environment "<b>" (context=promotionstrategy): %w`.
- **B58** Success returns (statuses, B29 requeue, nil).

## Literals

- **L1** Cache prefixes: `trigger` (with `expr.AsBool()`), `triggerdata`, `validation`, `responsedata`,
  `whenvariables`, `successdata`, `httprequestvariables`.
- **L2** `ErrHTTPResponseRequiredWhenTriggerFires` message:
  `HTTPResponse is required when the trigger fires (fill in a mock response, or craft inputs so the trigger does not fire)`.
- **L3** Allowed methods, in order: `GET, POST, PUT, PATCH, DELETE`.

## State and Concurrency

- **S1** `defaultExpressionEvaluator` is a package-level singleton used by both reconcile methods; its
  cache is shared across goroutines and MUST be safe for concurrent use. `compileCache.get` MUST take the
  exclusive lock (not a read lock), because `lru.Get` moves the entry to the front; a test runs 8 goroutines
  doing interleaved `get`/`put` on a `newCompileCache(8)` holding 4 keys (every `get` must hit) under `-race`.
- **S2** The reconcile methods mutate only `wrcs.Status`; everything else is read-only.

## Examples

- **EX1** Environments context, polling 1m, ReportOn `proposed`, success expression
  `Response != nil ? Response.StatusCode == 200 : Phase == "success"`, success.when.variables
  `{"tag": "v1.2.3", "branch": Branch}`, executor answering 200: first reconcile sends a request and
  emits one CommitStatus whose td.SuccessVariables has `tag: v1.2.3`; the second reconcile (same SHA)
  takes the skip path, sends nothing, emits td.Phase `success` with identical SuccessVariables. Same for
  promotionstrategy context.
- **EX2** Trigger mode over 3 environments with trigger `(TriggerOutput["trackedSha"] ?? "") != "abc123"`
  and output `{ trackedSha: "abc123" }`: first reconcile sends 3 requests; second sends none and the
  staging emit fails → error returned and `Status.Environments` still has 3 entries; third reconcile
  sends none.
- **EX3** Promotionstrategy polling: first reconcile sends 1 request and an emit fails → error; the next
  reconcile (within the interval) sends no request because `lastRequest.time` was recorded (B56).
- **EX4** The tests' WRCS fixtures that fire a request set `httpRequest.methodTemplate: GET` and
  `urlTemplate: https://example.com`; the test executors' `Execute(ctx, wrcs, RenderedHTTPRequest)` ignore
  the rendered request and return a canned `HTTPResponse` (200).

## Freedom

- File split, helper names other than those in the API block, log wording and verbosity.
- Internal representation of the previous state.
