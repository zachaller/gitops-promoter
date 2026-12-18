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
// Callers set Client, Scheme, Recorder, SettingsMgr; the zero value of the rest MUST be usable
// (the tests build one directly with exactly those four fields and call Reconcile).
type GitCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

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
func (r *GitCommitStatusReconciler) processEnvironments(ctx context.Context, gcs *promoterv1alpha1.GitCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]*promoterv1alpha1.CommitStatus, error) // B5–B10

// gitCommitStatusPromotionStrategyPredicate filters the PromotionStrategy watch (B15). Called by the tests
// with no arguments; they exercise its Create/Delete/Generic/Update methods directly.
func gitCommitStatusPromotionStrategyPredicate() predicate.Funcs
```

Used from other units: `CommitStatusGatePromotionStrategyWatchHandler`, `emitCommitStatusPhaseChangedEvent`,
`ensureControllerInstanceIDStable` ([[internal.controller--core]]), `git.ParseTrailersFromMessage` ([[internal.git]]),
`utils.RegisterControllerOwnerUIDFieldIndex` ([[internal.utils]]).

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
- **B10** Previous phase for the branch = the phase in the snapshotted status (`""` if none). After each
  successful upsert (never before it, so the event describes persisted state) call
  `emitCommitStatusPhaseChangedEvent(r.Recorder, gcs, gcs.Spec.Key, branch, previousPhase, newPhase)`
  (event reason `CommitStatusPhaseChanged`, message `Commit status "<key>" for environment branch <branch> changed from <prev|<none>> to <new>`;
  nothing when unchanged).

After the loop

- **B11** `utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &gcs, upserted)` — deletes this GCS's
  child CommitStatuses for environments that are no longer applicable (e.g. the key moved from the PS-global
  `proposedCommitStatuses` to one environment's list). Error → wrapped error.
- **B12** `utils.InheritNotReadyConditionFromObjects(&gcs, conditions.CommitStatusesNotReady, upserted...)`.
- **B13** Read `settings.GetRequeueDuration[promoterv1alpha1.GitCommitStatusConfiguration](ctx, r.SettingsMgr)`;
  error → return error `failed to get requeue duration for GitCommitStatus "<name>": <cause>`. Return
  `ctrl.Result{RequeueAfter: <that duration>}` (exactly the configured value; a test calls `Reconcile` directly and
  compares `RequeueAfter` with `settings.GetRequeueDuration` for `GitCommitStatusConfiguration`). The controller does
  not watch its CommitStatuses, so this periodic requeue is what restores a child that was deleted or edited out of
  band. The gate does not enqueue ChangeTransferPolicies itself (the CTP controller watches CommitStatuses).

Setup

- **B14** `SetupWithManager`: first call
  `utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{})`
  (needed by `CleanupOrphanedCommitStatuses`, which lists children by controller owner; error → return
  `GitCommitStatus controller: <cause>`); then read rate limiter and max concurrency with
  `settings.GetRateLimiterDirect[promoterv1alpha1.GitCommitStatusConfiguration, ctrl.Request]` and
  `settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.GitCommitStatusConfiguration]` (errors wrapped);
  `For(&GitCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`;
  `Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.GitCommitStatusList](r.Client), builder.WithPredicates(gitCommitStatusPromotionStrategyPredicate()))`;
  `Named("gitcommitstatus")`; `WithOptions(controller.Options{MaxConcurrentReconciles, RateLimiter})`.
  Child CommitStatuses are not watched. Spec edits (expression, description) MUST trigger re-evaluation;
  status-only writes MUST NOT.
- **B15** `gitCommitStatusPromotionStrategyPredicate()` returns a `predicate.Funcs` whose Create, Delete and
  Generic return `true` (unset funcs) and whose Update returns `true` iff any of:
  either object is not a `*PromotionStrategy`; `metadata.generation` differs; `len(status.environments)` differs;
  some new `status.environments[]` entry has a `Branch` not present in the old list; or, for some branch,
  `Active.Hydrated` or `Proposed.Hydrated` differ (`equality.Semantic.DeepEqual` on the whole `CommitShaState`).
  Otherwise (e.g. only `Active.Dry`/`Proposed.Dry`, `PullRequest`, history or `status.conditions` changed, or nothing
  changed) it returns `false`.

## Literals

| Id | Literal | Value |
|---|---|---|
| **L1** | expression variable | `Commit` with fields `SHA`, `Subject`, `Body`, `Author`, `Trailers` |
| **L2** | field owner | `constants.GitCommitStatusControllerFieldOwner` |
| **L3** | target values | `active` (default), `proposed` (`constants.CommitRefActive`, `constants.CommitRefProposed`) |
| **L4** | error substring for compile/run failures | `failed to evaluate expression` |
| **L6** | controller name | `gitcommitstatus` |

## State and Concurrency

- **S1** Compiled programs SHOULD be cached per reconciler, keyed by expression text, safe for concurrent
  reconciles (the original uses `sync.Map`). Compile errors need not be cached.

## Side Effects

- **X1** Server-side-applies one CommitStatus per applicable environment; deletes orphaned children
  (`OrphanedCommitStatusDeleted` events via the helper).
- **X2** `CommitStatusPhaseChanged` events (B10); Ready-transition events (B1).
- **X4** Registers the CommitStatus controller-owner-UID field index on the manager's field indexer (B14).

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
- **EX7** Predicate (B15), base PS generation 1 with one env `environment/development` (active dry/hydrated
  `dry-a`/`hyd-a`, proposed `dry-p`/`hyd-p`): Create/Delete/Generic → true; unchanged update → false;
  generation+1 → true; an env `environment/staging` appended → true; active hydrated SHA changed → true;
  proposed hydrated SHA changed → true; active dry SHA changed → false; `PullRequest = {ID: "7"}` → false;
  `status.conditions` set → false.
- **EX8** After the `gcs-simple` GCS has 3 status entries, a reconciler built directly as
  `&GitCommitStatusReconciler{Client: managerClient, Scheme: managerClient.Scheme(), Recorder: events.NewFakeRecorder(100), SettingsMgr}`
  (the suite's cache-backed manager client: the plain `k8sClient` has no controller-owner-UID field index, so B11's
  orphan cleanup fails with `field label not supported`) and called with
  `Reconcile(ctx, {Name: <gcs>, Namespace: "default"})` (retried until it returns no error) returns
  `RequeueAfter` equal to `settings.GetRequeueDuration[GitCommitStatusConfiguration]` (> 0).

## Freedom

- Log messages and levels; helper decomposition (`getCommitData`, `getCompiledExpression`, `evaluateExpression`).
- Exact wording of error messages other than the `failed to evaluate expression` substring.
- Cache implementation (S1).

## Notes

- Test setup: a PromotionStrategy made with `promotionStrategyResource` also needs its ordering gate
  (`declareDependentsSuccessfulGate` + `createDependentsSuccessfulCommitStatus`, see
  [[internal.controller--promotionstrategy]] B5); without it the PS status never fills in and B6.1 fails on every reconcile.
- The field comments on `GitCommitStatusEnvironmentStatus` in the API types mention a `pending` phase and a nil
  `ExpressionResult` on compile failure; the implemented behaviour is this spec's (an expression that fails to
  compile or evaluate fails the whole reconcile, EX3). Follow the spec.
- The status entry is appended before the upsert, so a failed upsert may leave a status entry without a CommitStatus.
- `ExpressionResult` is a `*bool`; it is set on every successfully evaluated environment.
