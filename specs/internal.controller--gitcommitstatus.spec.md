---
specmd: 1
id: internal.controller--gitcommitstatus
title: GitCommitStatus controller (expression gate on commit metadata)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/gitcommitstatus_controller.go
generated: []
tests:
  - internal/controller/gitcommitstatus_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.git
  - internal.utils
  - internal.settings
  - internal.types.constants
  - internal.types.conditions
  - internal.controller--core
  - internal.controller--changetransferpolicy
---

## Purpose

A `GitCommitStatus` (GCS) is a commit-status **gate** that evaluates a user-supplied boolean
[expr](https://github.com/expr-lang/expr) expression against metadata (subject, body, author, trailers)
of a hydrated commit of each applicable environment, and reports the result as a child `CommitStatus`
on that environment's **proposed** hydrated SHA (so it gates the promotion PR). `spec.target` chooses
whose metadata is evaluated: the `active` (deployed, default) or the `proposed` commit. The commit
metadata is read from the PromotionStrategy status — the controller performs no clone or fetch.
The reconciler is wired by `cmd/main.go` and by the shared envtest suite owned by
[[internal.controller--core]].

## Concepts

- **applicable environments**: `utils.GetApplicableEnvironments(ps, gcs.Spec.Key, constants.CommitRefProposed)`
  ([[internal.utils]]): every `ps.Spec.Environments` entry (in spec order) when `spec.key` appears in
  `ps.Spec.ProposedCommitStatuses`, otherwise only the environments whose own `ProposedCommitStatuses`
  contain the key. Note: always the *proposed* selectors, regardless of `spec.target`.
- **PS environment status**: the `ps.Status.Environments[]` entry with the same `Branch`; it supplies
  `Proposed.Hydrated` and `Active.Hydrated` (`CommitShaState` with `Sha`, `Subject`, `Body`, `Author`, ...).
- **child CommitStatus**: created by `utils.UpsertCommitStatus` ([[internal.utils]]), named
  `utils.CommitStatusResourceName(ctx, gcs, branch)`, controller-owned by the GCS (owner reference
  `Name` = GCS name), `spec.name = <key>/<branch>`.

## API

```go
package controller

// GitCommitStatusReconciler reconciles a GitCommitStatus object.
// Callers set Client, Scheme, Recorder, SettingsMgr, EnqueueCTP; the zero value of the rest MUST be usable.
type GitCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// EnqueueCTP is a function to enqueue CTP reconcile requests without modifying the CTP object.
	EnqueueCTP CTPEnqueueFunc

	// expressionCache caches compiled programs keyed by expression text (see S1).
	expressionCache sync.Map
}

// CommitData is the value bound to the expression variable `Commit` (B7).
// The expr tags define the field names usable in expressions.
type CommitData struct {
	Trailers map[string][]string `expr:"Trailers"`
	SHA      string              `expr:"SHA"`
	Subject  string              `expr:"Subject"`
	Body     string              `expr:"Body"`
	Author   string              `expr:"Author"`
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile implements reconcile.Reconciler (B1–B13).
func (r *GitCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B14).
func (r *GitCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// Internal helper of the original (name free; listed because sibling reconcilers declare a method
// with the same name on their own receiver types):
func (r *GitCommitStatusReconciler) processEnvironments(ctx context.Context, gcs *promoterv1alpha1.GitCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]string, []*promoterv1alpha1.CommitStatus, error) // B5–B10
```

Used from other units: `CTPEnqueueFunc` ([[internal.controller--changetransferpolicy]]),
`CommitStatusGatePromotionStrategyWatchHandler`, `emitCommitStatusPhaseChangedEvent`,
`ensureControllerInstanceIDStable` ([[internal.controller--core]]), `git.ParseTrailersFromMessage` ([[internal.git]]).

## Behavior

Reconcile skeleton

- **B1** At the start of `Reconcile`, defer
  `utils.HandleReconciliationResult(ctx, startTime, &gcs, r.Client, r.Recorder, constants.GitCommitStatusControllerFieldOwner, &result, &err, &previousReady)`.
  It server-side-applies the whole status at the end of every reconcile and sets `Ready`: True on success;
  on a returned error, `Ready=False`, reason `ReconciliationError`, message `Reconciliation failed: <err>`.
  The reconciler MUST NOT write status itself.
- **B2** Get the GCS. Not found → `(ctrl.Result{}, nil)`. Other error → wrapped error.
- **B3** `previousReady = utils.RemoveReadyCondition(&gcs)`; then `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`,
  returning its error.
- **B4** Get the PromotionStrategy `spec.promotionStrategyRef.name` in the GCS namespace; missing or failed →
  return a wrapped error. `status.environments` MUST be left untouched in that case (a new GCS keeps an
  empty list).

Per-environment evaluation

- **B5** Snapshot the previous `status.environments` (for transitions), reset `status.environments` to an
  empty list and rebuild it in applicable-environment order.
- **B6** For each applicable environment:
  1. Find its PS environment status by branch; absent → return error
     `environment "<branch>" not found in PromotionStrategy status` (whole reconcile fails).
  2. `proposedSha = Proposed.Hydrated.Sha`, `activeSha = Active.Hydrated.Sha`. `targetedSha` = `proposedSha`
     when `spec.target == "proposed"` (`constants.CommitRefProposed`), else `activeSha` (`"active"` is the
     CRD default; any other value is treated as active).
  3. If `targetedSha` is empty → return an error (`commit SHA not yet available for branch ...`); the
     reconcile is retried by controller-runtime backoff.
- **B7** Build `CommitData` from the targeted `CommitShaState` (`Proposed.Hydrated` for target proposed, else
  `Active.Hydrated`): `SHA` = targetedSha, `Subject`, `Body`, `Author` copied, `Trailers` =
  `git.ParseTrailersFromMessage(ctx, state.Body)` (error → wrapped error). No git clone/fetch is done.
- **B8** Evaluate `spec.expression`:
  - compile with `expr.Compile(expression, expr.Env(map[string]any{"Commit": (*CommitData)(nil)}), expr.AsBool())`,
    so unknown fields/invalid syntax and non-boolean expressions are compile errors;
  - run with env `map[string]any{"Commit": commitData}`;
  - result `true` → phase `success`, `ExpressionResult = &true`; `false` → phase `failure`, `ExpressionResult = &false`;
  - any compile or run error MUST make the reconcile fail with an error whose text contains
    `failed to evaluate expression` (the original wraps it as
    `failed to evaluate expression for branch "<branch>": failed to compile expression: <cause>`), which
    therefore appears in the Ready condition message.
- **B9** Append `GitCommitStatusEnvironmentStatus{Branch, ProposedHydratedSha: proposedSha, ActiveHydratedSha: activeSha,
  TargetedSha: targetedSha, Phase: "success"|"failure", ExpressionResult}` to status, then upsert the child CommitStatus
  with `utils.UpsertCommitStatus` params: `Parent` = GCS, `RepoRefName` = `ps.Spec.RepositoryReference.Name`,
  `Branch`, **`Sha` = proposedSha (always, even for target active)**, `Key` = `spec.key`,
  `Description` = `spec.description` verbatim (empty stays empty), `Phase`, `PublishTo` = `spec.publishTo`
  unchanged (an explicit empty list stays an explicit empty list), `FieldOwner` =
  `constants.GitCommitStatusControllerFieldOwner`. Upsert error → wrapped error.
- **B10** Transition: previous phase for the branch (`""` if none) is not `success` and new phase is `success`
  → record the branch. After each successful upsert call
  `emitCommitStatusPhaseChangedEvent(r.Recorder, gcs, gcs.Spec.Key, branch, previousPhase, newPhase)`
  (event reason `CommitStatusPhaseChanged`, message `Commit status "<key>" for environment branch <branch> changed from <prev|<none>> to <new>`;
  nothing when unchanged).

After the loop

- **B11** `utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &gcs, upserted)` — deletes this GCS's
  child CommitStatuses for environments that are no longer applicable (e.g. the key moved from the PS-global
  `proposedCommitStatuses` to one environment's list). Error → wrapped error.
- **B12** `utils.InheritNotReadyConditionFromObjects(&gcs, conditions.CommitStatusesNotReady, upserted...)`.
- **B13** `utils.EnqueueChangeTransferPolicies(ctx, r.EnqueueCTP, &ps, transitioned, "validation transition")`,
  then return `ctrl.Result{}` (no periodic requeue: the gate is re-evaluated on GCS spec changes and on
  every PromotionStrategy change).

Setup

- **B14** `SetupWithManager`: read rate limiter and max concurrency with
  `settings.GetRateLimiterDirect[promoterv1alpha1.GitCommitStatusConfiguration, ctrl.Request]` and
  `settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.GitCommitStatusConfiguration]` (errors wrapped);
  `For(&GitCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`;
  `Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.GitCommitStatusList](r.Client))`;
  `Named("gitcommitstatus")`; `WithOptions(controller.Options{MaxConcurrentReconciles, RateLimiter})`.
  Child CommitStatuses are not watched. Spec edits (expression, description) MUST trigger re-evaluation;
  status-only writes MUST NOT.

## Literals

| Id | Literal | Value |
|---|---|---|
| **L1** | expression variable | `Commit` with fields `SHA`, `Subject`, `Body`, `Author`, `Trailers` |
| **L2** | field owner | `constants.GitCommitStatusControllerFieldOwner` |
| **L3** | target values | `active` (default), `proposed` (`constants.CommitRefActive`, `constants.CommitRefProposed`) |
| **L4** | error substring for compile/run failures | `failed to evaluate expression` |
| **L5** | enqueue log reason | `validation transition` |
| **L6** | controller name | `gitcommitstatus` |

## State and Concurrency

- **S1** Compiled programs SHOULD be cached per reconciler, keyed by expression text, safe for concurrent
  reconciles (the original uses `sync.Map`). Compile errors need not be cached.

## Side Effects

- **X1** Server-side-applies one CommitStatus per applicable environment; deletes orphaned children
  (`OrphanedCommitStatusDeleted` events via the helper).
- **X2** `CommitStatusPhaseChanged` events (B10); Ready-transition events (B1).
- **X3** Enqueues CTP `utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(ps.Name, branch))` for each
  branch that transitioned to success.

## Examples

- **EX1** `expression: Commit.Author != ""`, `description: Test validation check`, key `gcs-simple` in PS-global
  proposed selectors, 3 environments → 3 status entries, each `success`, `expressionResult: true`,
  non-empty proposed/active SHAs; dev CommitStatus `spec.phase: success`, `spec.description: Test validation check`,
  `spec.name: gcs-simple/environment/development`; an event `CommitStatusPhaseChanged` containing `to success`.
- **EX2** `expression: false` → every env `failure`, `expressionResult: false`, CommitStatus `failure`.
- **EX3** `expression: Commit.Invalid..Field` → Ready=False, message contains `failed to evaluate expression`.
- **EX4** PS dev proposed subject `feat: new feature content`, active subject different;
  `Commit.Subject startsWith "feat:"` with target `active` → dev `failure`, `targetedSha` = active SHA;
  with target `proposed` → dev `success`, `targetedSha` = proposed SHA.
- **EX5** `!(Commit.Subject startsWith "Revert")`, target active; a `git revert` commit pushed to staging's active
  branch → staging `failure` once the PS status shows it, dev and prod stay `success`.
- **EX6** Per-environment keys (`dev-gate`, `staging-gate`, `prod-gate` each only in its env's
  `proposedCommitStatuses`) → each GCS has exactly one status entry for its env; CommitStatus `spec.sha` equals that
  env's proposed hydrated SHA. Changing prod's expression from failing to passing flips the prod entry and its
  CommitStatus to `success`.

## Freedom

- Log messages and levels; helper decomposition (`getCommitData`, `getCompiledExpression`, `evaluateExpression`).
- Exact wording of error messages other than the `failed to evaluate expression` substring.
- Cache implementation (S1).

## Notes

- The status entry is appended before the upsert, so a failed upsert may leave a status entry without a CommitStatus.
- `ExpressionResult` is a `*bool`; it is set on every successfully evaluated environment.
