---
specmd: 1
id: internal.controller--timedcommitstatus
title: TimedCommitStatus controller (soak-time gate)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/timedcommitstatus_controller.go
generated: []
tests:
  - internal/controller/timedcommitstatus_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.utils
  - internal.settings
  - internal.types.constants
  - internal.types.conditions
  - internal.controller--core
---

## Purpose

A `TimedCommitStatus` (TCS) is a commit-status **gate**: for each configured environment branch it
reports whether the commit currently *active* (deployed) on that branch has been running for at
least a required duration ("soak time"). It does so by creating/updating one child `CommitStatus`
per environment for the active hydrated SHA, with phase `pending` until the duration has elapsed and
`success` afterwards. A PromotionStrategy that lists the TCS key under `activeCommitStatuses` therefore
blocks promotion *out of* an environment until that environment's current commit has soaked.
The reconciler is wired into the manager by `cmd/main.go` and by the shared envtest suite
(`suite_test.go`, `test_manager_test.go`, owned by [[internal.controller--core]]).

## Concepts

- **active hydrated commit** of an environment: `ps.Status.Environments[i].Active.Hydrated` of the
  referenced PromotionStrategy, matched by `Branch`. Its `Sha` and `CommitTime` drive the gate.
- **elapsed**: `time.Since(Active.Hydrated.CommitTime)` at reconcile time.
- **key**: the commit status key. `spec.key` (CRD default `timer`, i.e.
  `promoterv1alpha1.TimedCommitStatusDefaultKey`); when empty, `spec.CommitStatusKey()` supplies the default.
- **child CommitStatus**: a `CommitStatus` created via `utils.UpsertCommitStatus` ([[internal.utils]]),
  named `utils.CommitStatusResourceName(ctx, tcs, branch)`, controller-owned by the TCS, carrying the
  standard gate labels (including `promoterv1alpha1.CommitStatusLabel` = key) and `spec.name = <key>/<branch>`.

## API

```go
package controller

// TimedCommitStatusReconciler reconciles a TimedCommitStatus object.
// All four fields are set by callers (cmd/main.go, suite_test.go, test_manager_test.go).
type TimedCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=timedcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=timedcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=timedcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile implements reconcile.Reconciler (B1–B14).
func (r *TimedCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B15).
func (r *TimedCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// Internal helpers of the original (names free; listed because sibling reconcilers declare methods
// with the same names on their own receiver types, which do not conflict):
func (r *TimedCommitStatusReconciler) processEnvironments(ctx context.Context, tcs *promoterv1alpha1.TimedCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]*promoterv1alpha1.CommitStatus, error) // B5–B11
func (r *TimedCommitStatusReconciler) calculateRequeueDuration(ctx context.Context, tcs *promoterv1alpha1.TimedCommitStatus) time.Duration // B14

// timedCommitStatusPromotionStrategyPredicate filters the PromotionStrategy watch (B16). Called by the tests
// with no arguments; they exercise its Create/Delete/Generic/Update methods directly.
func timedCommitStatusPromotionStrategyPredicate() predicate.Funcs
```

Used from other units (not defined here): `CommitStatusGatePromotionStrategyWatchHandler`,
`emitCommitStatusPhaseChangedEvent`, `ensureControllerInstanceIDStable` ([[internal.controller--core]]),
`utils.RegisterControllerOwnerUIDFieldIndex` ([[internal.utils]]).

## Behavior

Reconcile skeleton

- **B1** At the start of `Reconcile`, defer
  `utils.HandleReconciliationResult(ctx, startTime, &tcs, r.Client, r.Recorder, constants.TimedCommitStatusControllerFieldOwner, &result, &err, &previousReady)`.
  This helper writes the whole `status` (environments, conditions, observedGeneration, instanceID) with
  Server-Side Apply at the end of every reconcile, sets the `Ready` condition (True on success, False with
  reason `ReconciliationError` when `err != nil`) and emits Ready-transition events. The reconciler MUST
  NOT write the TCS status itself; it only mutates `tcs.Status` in memory.
- **B2** Get the TCS by `req.NamespacedName`. Not found → return `(ctrl.Result{}, nil)` (no status write
  happens because the object is empty). Other error → return an error wrapping it.
- **B3** Immediately after the get, call `previousReady = utils.RemoveReadyCondition(&tcs)`, then
  `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`; on error return it.
- **B4** Get the PromotionStrategy named `spec.promotionStrategyRef.name` in the TCS namespace. If it is
  missing or the get fails, return an error (wrapping the cause, message naming the strategy). In that case
  `status.environments` MUST be left untouched (a freshly created TCS keeps an empty
  `status.environments`; only the Ready condition becomes False).

Per-environment evaluation (in `spec.environments` order)

- **B5** Remember the previous `status.environments` (for the phase-change events of B11), then reset
  `status.environments` to an empty list and rebuild it from scratch in `spec.environments` order.
- **B6** For each `spec.environments[i]`, find the PromotionStrategy status environment with the same
  `Branch`. Skip the environment (no status entry, no CommitStatus) when: no such PS environment
  exists, or its `Active.Hydrated.Sha` is empty, or its `Active.Hydrated.CommitTime` is zero.
- **B7** Otherwise compute `elapsed = time.Since(commitTime)` and
  `remaining = max(spec.duration - elapsed, 0)`. Phase is `success` when `elapsed >= duration`,
  else `pending`. Description:
  - success: `Time-based gate requirement met for <branch> environment`
  - pending: `Waiting for <duration.String()> duration gate to complete on <branch> environment`
    (e.g. `Waiting for 1h0m0s duration gate to complete on environment/development environment`).
- **B8** Append a `TimedCommitStatusEnvironmentsStatus` with `Branch`, `Sha` = active hydrated SHA,
  `CommitTime` = active hydrated commit time, `RequiredDuration` = `spec.environments[i].duration`,
  `Phase` = `"pending"`/`"success"`, `AtMostDurationRemaining` = `remaining` (0 when success, > 0 when
  pending). The status entry is appended **before** the CommitStatus upsert (so if the upsert fails, the
  persisted status may show the environment while the CommitStatus is missing).
- **B9** Upsert the child CommitStatus with `utils.UpsertCommitStatus` and params:
  `Parent` = the TCS, `RepoRefName` = `ps.Spec.RepositoryReference.Name`, `Branch` = env branch,
  `Sha` = active hydrated SHA, `Key` = `tcs.Spec.CommitStatusKey()` (the API marks this method Deprecated; keep
  using it here, with `//nolint:staticcheck // SA1019`, until spec.key becomes required), `Description` from B7,
  `Phase` from B7, `PublishTo` = `tcs.Spec.PublishTo` (passed through unchanged; a non-nil empty list
  MUST stay an explicit empty list on the CommitStatus), `FieldOwner` =
  `constants.TimedCommitStatusControllerFieldOwner`. On error return an error wrapping it
  (`failed to upsert CommitStatus for environment "<branch>"`).
- **B10** The **previous phase** of an environment is the `Phase` of the remembered status entry with the same
  branch, `""` when there is none.
- **B11** After a successful upsert, call
  `emitCommitStatusPhaseChangedEvent(r.Recorder, tcs, tcs.Spec.Key, branch, previousPhase, newPhase)`
  (the raw `tcs.Spec.Key`, which may be empty — intentionally NOT the defaulted `CommitStatusKey()` used in B9;
  preserve this difference),
  where `previousPhase` is `""` when the branch had no previous status entry. That helper emits nothing
  when phases are equal and otherwise emits an event with reason `CommitStatusPhaseChanged` on the TCS
  whose message contains `changed from <prev> to <new>` (`<none>` for an empty previous phase), e.g.
  `changed from pending to success`.

After the loop

- **B12** Delete orphaned children: `utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &tcs, upserted)`
  where `upserted` is the list of CommitStatus objects returned by B9. CommitStatuses for environments removed
  from the spec (or skipped by B6) are thereby deleted. Error → return wrapped error.
- **B13** `utils.InheritNotReadyConditionFromObjects(&tcs, conditions.CommitStatusesNotReady, upserted...)`
  so the TCS Ready condition reflects child readiness.
- **B14** Return `ctrl.Result{RequeueAfter: d}` where
  `d` = `time.Minute` if any status environment is `pending` with `AtMostDurationRemaining > 0`;
  otherwise `settings.GetRequeueDuration[promoterv1alpha1.TimedCommitStatusConfiguration](ctx, r.SettingsMgr)`,
  falling back to `time.Hour` if that lookup errors. The gate does not enqueue ChangeTransferPolicies itself
  (the CTP controller watches CommitStatuses).

Setup

- **B15** `SetupWithManager`:
  - first calls `utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{})`
    (`CleanupOrphanedCommitStatuses` lists children by controller owner); error → return
    `TimedCommitStatus controller: <cause>`;
  - reads the rate limiter with `settings.GetRateLimiterDirect[promoterv1alpha1.TimedCommitStatusConfiguration, ctrl.Request]`
    and max concurrency with `settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.TimedCommitStatusConfiguration]`
    (the *Direct* variants: the cache is not started yet); errors are wrapped and returned;
  - `For(&TimedCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))` — status-only
    updates MUST NOT trigger reconciles (the status is rewritten every reconcile), but spec edits (e.g.
    a changed duration or removed environment) MUST;
  - `Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.TimedCommitStatusList](r.Client), builder.WithPredicates(timedCommitStatusPromotionStrategyPredicate()))`
    so a relevant PromotionStrategy change (spec, or a new active hydrated commit; see B16) re-reconciles every
    TCS that references it;
  - `WithOptions(controller.Options{MaxConcurrentReconciles: ..., RateLimiter: ...})`;
  - child CommitStatuses are not watched.
- **B16** `timedCommitStatusPromotionStrategyPredicate()` returns a `predicate.Funcs` whose Create, Delete and
  Generic return `true` (unset funcs) and whose Update returns `true` iff any of: either object is not a
  `*PromotionStrategy`; `metadata.generation` differs; `len(status.environments)` differs; some new
  `status.environments[]` entry has a `Branch` not present in the old list; or, for some branch,
  `Active.Hydrated` differs (`equality.Semantic.DeepEqual` on the whole `CommitShaState`). Otherwise it returns
  `false` — in particular changes only to `Proposed.Hydrated`, `Active.Dry`/`Proposed.Dry`, `PullRequest`,
  history or `status.conditions` are dropped.

## Literals

| Id | Literal | Value |
|---|---|---|
| **L1** | default key | `timer` (`promoterv1alpha1.TimedCommitStatusDefaultKey`) |
| **L2** | field owner | `constants.TimedCommitStatusControllerFieldOwner` = `promoter.argoproj.io/timedcommitstatus-controller` |
| **L3** | success description | `Time-based gate requirement met for %s environment` |
| **L4** | pending description | `Waiting for %s duration gate to complete on %s environment` (duration via `time.Duration.String()`, then branch) |
| **L5** | (retired; IDs are not reused) | — |
| **L6** | pending requeue | `time.Minute` |
| **L7** | requeue fallback on settings error | `time.Hour` |

## Side Effects

- **X1** Server-side-applies one CommitStatus per evaluated environment (B9); deletes orphaned ones (B12)
  and emits `OrphanedCommitStatusDeleted` events via the helper.
- **X2** Emits `CommitStatusPhaseChanged` events (B11) and Ready-transition events (via B1).
- **X4** Registers the CommitStatus controller-owner-UID field index on the manager's field indexer (B15).

## Examples

- **EX1** dev active commit 2 minutes old, duration `1h` → status `{phase: pending, atMostDurationRemaining ≈ 58m,
  requiredDuration: 1h}`, CommitStatus phase `pending`, description contains `1h0m0s` and
  `duration gate to complete on environment/development`; requeue after 1 minute.
- **EX2** duration `1s`, commit older than 1s → status phase `success`, `atMostDurationRemaining` = 0;
  CommitStatus phase `success`, description contains `Time-based gate requirement met`, label
  `promoter.argoproj.io/commit-status` = `timer`, `spec.name` = `timer/environment/development`. It stays
  success on later reconciles.
- **EX3** spec duration changed from `2h` to `10s` on a pending env whose commit is older than 10s → next
  reconcile (triggered by the generation change) reports `success`, emits
  `CommitStatusPhaseChanged` with `... changed from pending to success`.
- **EX4** spec environments reduced from dev/staging/prod to dev → staging and prod CommitStatuses deleted,
  dev kept.
- **EX5** `spec.key: soak-time` → CommitStatus label `soak-time`, `spec.name` `soak-time/<branch>`.
- **EX6** `spec.publishTo: []` → child `spec.publishTo` is a non-nil empty list.
- **EX7** referenced PromotionStrategy does not exist → `status.environments` stays empty; Ready=False.
- **EX8** Predicate (B16), base PS generation 1 with one env `environment/development` (active dry/hydrated
  `dry-a`/`hyd-a`, proposed `dry-p`/`hyd-p`): Create/Delete/Generic → true; unchanged update → false;
  generation+1 → true; an env `environment/staging` appended → true; active hydrated SHA changed → true;
  proposed hydrated SHA changed → false; active dry SHA changed → false; `PullRequest = {ID: "7"}` → false;
  `status.conditions` set → false.

## Freedom

- Log messages, log levels and helper/method decomposition (`processEnvironments`,
  `calculateCommitStatusPhase`, `calculateRequeueDuration` are not required names; they are
  methods, so they never clash with same-named methods of sibling reconcilers).
- Exact wording of returned error messages (only the event and description strings above are observed).
- Whether a map or a loop is used to look up PS environments and previous phases.

## Notes

- Because the gate is evaluated on the *current environment's active* commit, merging a new commit
  naturally resets the timer: the active SHA and commit time change and the phase returns to pending.
- If `spec.environments[i].duration` is extended while pending, the new duration counts from the original
  commit time.
