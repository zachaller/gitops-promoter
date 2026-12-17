---
specmd: 1
id: internal.controller--scheduledcommitstatus
title: ScheduledCommitStatus controller (cron-based promotion windows)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/scheduledcommitstatus_controller.go
generated: []
tests:
  - internal/controller/scheduledcommitstatus_controller_test.go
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

A `ScheduledCommitStatus` (SCS) is a commit-status **gate** that opens and closes promotion by wall-clock
schedule. Each window is a 5-field cron expression marking window *starts* plus a duration. `allow` windows
open promotion (OR semantics); `exclude` windows (freezes) override everything. For each configured
environment the controller reports a child `CommitStatus` on that environment's **proposed** hydrated SHA:
`success` while promotion is allowed, `pending` while blocked. Spec-level (global) windows apply to every
listed environment in addition to the environment's own windows. The reconciler is wired by `cmd/main.go`,
`suite_test.go` and `test_manager_test.go` ([[internal.controller--core]]). The window evaluator is a pure
function, unit-tested directly.

## Concepts

- **window occurrence**: a time `s` produced by the cron schedule; the window covers `[s, s+duration)`
  (start inclusive, end exclusive).
- **timezone resolution**: a window's own `timezone` if non-empty, else `spec.timezone` (CRD default `UTC`).
  Cron expressions are evaluated in that location (`time.LoadLocation`).
- **cron dialect**: `github.com/robfig/cron/v3` parser with fields
  `cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow` (standard 5 fields, no seconds, no descriptors).
  `sched.Next(t)` returns the first activation strictly after `t` (zero time if none).

## API

```go
package controller

// cronParser parses standard 5-field cron expressions (minute hour dom month dow).
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ScheduledCommitStatusReconciler reconciles a ScheduledCommitStatus object.
type ScheduledCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scheduledcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile implements reconcile.Reconciler (B1–B11).
func (r *ScheduledCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B12).
func (r *ScheduledCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// windowEvalResult holds the result of evaluating scheduled windows for an environment.
// Field names and types are used directly by the unit tests.
type windowEvalResult struct {
	Active  *windowInfo                        // the window currently in force, nil if none (B15–B17)
	Next    *windowInfo                        // the next state change, nil if unknown
	Phase   promoterv1alpha1.CommitStatusPhase // success or pending
	Message string                             // CommitStatus description (L3)
}

// windowInfo describes a single window state (active or upcoming).
type windowInfo struct {
	Transition *time.Time // when this state ends (Active) / the next change happens (Next)
	Allow      string     // cron text of the responsible allow window, "" if none
	Exclude    string     // cron text of the responsible exclude window, "" if none
}

// mergeWindows combines global and per-environment windows (B13).
func mergeWindows(global, local []promoterv1alpha1.CronWindow) []promoterv1alpha1.CronWindow

// evaluateWindows evaluates allow/exclude windows at now (B14–B18).
func evaluateWindows(now time.Time, allow, exclude []promoterv1alpha1.CronWindow, defaultTimezone string) (windowEvalResult, error)

// Internal helpers of the original (names free; processEnvironments and calculateRequeueDuration are
// methods, and siblings declare same-named methods on their own receivers):
func (r *ScheduledCommitStatusReconciler) processEnvironments(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus, ps *promoterv1alpha1.PromotionStrategy) ([]*promoterv1alpha1.CommitStatus, error)
func (r *ScheduledCommitStatusReconciler) calculateRequeueDuration(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus) time.Duration

// scheduledCommitStatusPromotionStrategyPredicate filters the PromotionStrategy watch (B20). Called by the tests
// with no arguments; they exercise its Create/Delete/Generic/Update methods directly.
func scheduledCommitStatusPromotionStrategyPredicate() predicate.Funcs
```

Used from other units: `CommitStatusGatePromotionStrategyWatchHandler`, `emitCommitStatusPhaseChangedEvent`,
`ensureControllerInstanceIDStable` ([[internal.controller--core]]), `utils.RegisterControllerOwnerUIDFieldIndex`
([[internal.utils]]).

## Behavior

Reconcile

- **B1** Defer `utils.HandleReconciliationResult(ctx, startTime, &scs, r.Client, r.Recorder, constants.ScheduledCommitStatusControllerFieldOwner, &result, &err, &previousReady)`
  (writes the whole status by SSA at the end of every reconcile; `Ready=False` with message
  `Reconciliation failed: <err>` on error). The reconciler never writes status itself.
- **B2** Get the SCS; not found → `(ctrl.Result{}, nil)`; other error → `failed to get ScheduledCommitStatus %q: %w`
  (req.Name). Then
  `previousReady = utils.RemoveReadyCondition(&scs)` and `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`.
- **B3** Get the PromotionStrategy `spec.promotionStrategyRef.name` (SCS namespace); NotFound →
  `referenced PromotionStrategy %q not found: %w`, other errors → `failed to get PromotionStrategy %q: %w` (Ready
  becomes False). `ensureControllerInstanceIDStable`'s error (B2) is returned unwrapped.
- **B3a** Steps B4–B9 run inside `processEnvironments`; Reconcile wraps any error it returns as
  `failed to process environments: %w`. So the B4 branch error reaches the Ready message as
  `Reconciliation failed: failed to process environments: branches not found in PromotionStrategy ...`, B7's as
  `... failed to process environments: failed to evaluate windows for environment "<branch>": ...`, and a B9 upsert
  error as `... failed to process environments: failed to upsert CommitStatus for environment "<branch>": ...`.
  The B10 cleanup error is wrapped `failed to cleanup orphaned CommitStatus resources: %w`.
- **B4** Branch validation: every `spec.environments[].branch` MUST appear in `ps.Spec.Environments[].Branch`. Otherwise
  return an error `branches not found in PromotionStrategy "<ps name>": <b1>, <b2>` (missing branches in spec order,
  joined with `, `), before touching status; the Ready message therefore contains the missing branch names.
- **B5** Remember the previous phase per branch from `status.environments`, then reset `status.environments` to an
  empty list. Take `now := time.Now()` once per reconcile.
- **B6** For each `spec.environments[i]` in order: find the PS **status** environment with that branch; skip
  (no status entry, no CommitStatus) when absent or when its `Proposed.Hydrated.Sha` is empty.
- **B7** `allow = mergeWindows(spec.allow, env.allow)`, `exclude = mergeWindows(spec.exclude, env.exclude)`,
  `result, err = evaluateWindows(now, allow, exclude, spec.timezone)`; error → wrapped error
  (`failed to evaluate windows for environment "<branch>": ...`).
- **B8** Append `ScheduledEnvironmentStatus{Branch, Sha: proposedSha, Phase: string(result.Phase), Active, Next}` where
  `Active`/`Next` are nil when the result's are nil, else `WindowStatus{Allow, Exclude, Transition}` with
  `Transition = &metav1.Time{Time: t.UTC()}` when the result's transition is non-nil.
- **B9** Upsert the child CommitStatus with `utils.UpsertCommitStatus`: `Parent` = SCS, `RepoRefName` =
  `ps.Spec.RepositoryReference.Name`, `Branch`, `Sha` = proposed hydrated SHA, `Key` = `spec.key`, `Description` =
  `result.Message`, `Phase` = `result.Phase`, `PublishTo` = `spec.publishTo` unchanged (explicit empty list stays empty),
  `FieldOwner` = `constants.ScheduledCommitStatusControllerFieldOwner`. Error → wrapped. After success call
  `emitCommitStatusPhaseChangedEvent(r.Recorder, scs, spec.key, branch, previousPhase, newPhase)`, where
  `previousPhase` is the phase remembered in B5 for the branch (`""` if none).
- **B10** After the loop: `utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &scs, upserted)` (removes children
  of environments removed from the spec); `utils.InheritNotReadyConditionFromObjects(&scs, conditions.CommitStatusesNotReady, upserted...)`.
  The gate does not enqueue ChangeTransferPolicies itself (the CTP controller watches CommitStatuses).
- **B11** Requeue: the earliest `Transition` among all `status.environments[].active` and `.next`. If there is one:
  `d = time.Until(earliest)`; return `RequeueAfter: 1s` if `d <= 0`, else `d + 1s`. If none:
  `settings.GetRequeueDuration[promoterv1alpha1.ScheduledCommitStatusConfiguration]`, or `time.Hour` if that errors.

Setup

- **B12** First `utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{})`
  (`CleanupOrphanedCommitStatuses` lists children by controller owner; error → `ScheduledCommitStatus controller: <cause>`).
  Then rate limiter and max concurrency from `settings.GetRateLimiterDirect[promoterv1alpha1.ScheduledCommitStatusConfiguration, ctrl.Request]`
  / `settings.GetMaxConcurrentReconcilesDirect[...]` (errors wrapped);
  `For(&ScheduledCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`;
  `Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.ScheduledCommitStatusList](r.Client), builder.WithPredicates(scheduledCommitStatusPromotionStrategyPredicate()))`;
  `Named("scheduledcommitstatus")`; `WithOptions(controller.Options{MaxConcurrentReconciles, RateLimiter})`.
- **B20** `scheduledCommitStatusPromotionStrategyPredicate()` returns a `predicate.Funcs` whose Create, Delete and
  Generic return `true` (unset funcs) and whose Update returns `true` iff any of: either object is not a
  `*PromotionStrategy`; `metadata.generation` differs; `len(status.environments)` differs; some new
  `status.environments[]` entry has a `Branch` not present in the old list; or, for some branch,
  `Proposed.Hydrated` differs (`equality.Semantic.DeepEqual` on the whole `CommitShaState`). Otherwise it returns
  `false` — in particular changes only to `Active.Hydrated`, `Active.Dry`/`Proposed.Dry`, `PullRequest`, history or
  `status.conditions` are dropped.

Window evaluation (pure)

- **B13** `mergeWindows(global, local)`: if `len(global) == 0` return `local` as is (so nil,nil → nil); else if
  `len(local) == 0` return `global`; else a new slice `global...` followed by `local...`.
- **B14** *Covering occurrence* of a window at `now` (in the window's location): walk occurrences starting at
  `c = sched.Next(now - duration)` while `c` is non-zero and `c <= now` (at most `min(minutes(duration)+1, 525600)`
  steps, also stop if `Next` does not advance); every `c` with `c + duration > now` covers `now`; the window is
  **active** if any covers, and its start is the **latest** covering occurrence (so `* * * * *` for 2h at 10:30 starts at
  10:30, ending 12:30). Consequences: `now == start` is inside; `now == start + duration` is outside.
- **B15** Exclusions first, in order. For each exclude window: duration `<= 0` → error
  `exclude cron "<cron>" has non-positive duration <d>`; parse failure → error containing `invalid exclude cron "<cron>"`;
  bad timezone → error `invalid timezone "<tz>" for exclude cron "<cron>": ...`. If active, its end is `start+duration`;
  track the active exclusion with the **latest end** (first one wins ties). If not active and `sched.Next(localNow)` is
  non-zero, add a next-transition candidate `{time: that start, exclude: cron}`.
  If any exclusion is active → return `Phase: pending`, `Message: Promotion blocked by exclusion window (cron: <cron>)`,
  `Active` and `Next` both set to `&windowInfo{Exclude: cron, Transition: &latestEnd}` (Allow empty; two separate
  structs with equal content in the original — sharing one pointer is not observable). Allow windows are not evaluated.
- **B16** No allow windows (exclusion-only mode) → `Phase: success`, `Message: Promotion allowed (no active exclusion)`,
  `Active: nil`, `Next` = earliest exclusion candidate as `&windowInfo{Exclude: cron, Transition: &t}` or nil.
- **B17** Allow windows, in order: same validation as B15 with `allow` in the messages
  (`allow cron "<cron>" has non-positive duration <d>`, `invalid allow cron "<cron>": ...`,
  `invalid timezone "<tz>" for allow cron "<cron>": ...`). An active allow window adds a candidate
  `{time: start+duration, allow: cron}` and the one with the latest end (first wins ties) becomes the active one. An
  inactive allow window with non-zero `sched.Next(localNow)` competes for *nearest next start* (strictly earlier wins).
  - Any active → `Phase: success`, `Message: Promotion allowed (inside window: cron <cron of latest-ending active window>)`,
    `Active = &windowInfo{Allow: cron, Transition: &latestEnd}`, `Next` = earliest of all candidates (exclusion starts and
    active-allow ends) as `&windowInfo{Allow, Exclude, Transition}` copied from the candidate.
  - None active → `Phase: pending`, `Message: Promotion blocked (outside all allow windows)`, `Active: nil`; add the
    nearest next allow start (if any) as candidate `{allow: cron}`; `Next` = earliest candidate or nil.
  - When at least one allow window is active, the next starts of the *inactive* allow windows are NOT candidates
    (only exclusion starts and active-allow ends compete for `Next`).
- **B19** Timezones: each window is evaluated in `time.LoadLocation(window.timezone, or defaultTimezone when empty)`;
  when both are empty `time.LoadLocation("")` yields UTC. Validation order per window is duration, then cron parse,
  then timezone (as in B15/B17); the `<d>` in the duration message is `time.Duration.String()` (e.g. `0s`, `-1h0m0s`).
  Returned `Transition` times are in the window's own location; B8 converts them to UTC for the status.
  `minutes(duration)` in B14 is `int(duration.Minutes())` (truncated). Steps stop as soon as the next occurrence does
  not lie strictly after the current one.
- **B18** *Earliest candidate*: smallest time; on ties the earlier-added candidate wins. Candidates are added in the
  order: exclusion candidates (exclude order), then allow candidates (allow order), then the nearest allow start.

## Literals

| Id | Literal | Value |
|---|---|---|
| **L1** | field owner | `constants.ScheduledCommitStatusControllerFieldOwner` |
| **L3** | messages | `Promotion blocked by exclusion window (cron: %s)`; `Promotion allowed (no active exclusion)`; `Promotion allowed (inside window: cron %s)`; `Promotion blocked (outside all allow windows)` |
| **L4** | error substrings asserted | `invalid allow cron`, `invalid exclude cron` |
| **L5** | branch mismatch error | `branches not found in PromotionStrategy %q: %s` |
| **L6** | iteration cap | `525_600` occurrences |
| **L7** | controller name | `scheduledcommitstatus` |

## Side Effects

- **X1** SSA of one CommitStatus per evaluated environment; deletes orphaned children; `CommitStatusPhaseChanged`,
  `OrphanedCommitStatusDeleted` and Ready-transition events.
- **X2** Registers the CommitStatus controller-owner-UID field index on the manager's field indexer (B12).

## Examples

All times UTC, default timezone `UTC` unless stated. 2026-07-06 is a Monday.

| Id | now | allow | exclude | phase | Active.Allow | Active.Exclude | other |
|---|---|---|---|---|---|---|---|
| **EX1** | Mon 10:00 | `0 9 * * 1-5` 8h | – | success | `0 9 * * 1-5` | | Active.Transition = Next.Transition = Mon 17:00, Next.Allow = `0 9 * * 1-5` |
| **EX2** | Mon 06:00 | `0 9 * * 1-5` 8h | – | pending | | | Next.Transition = Mon 09:00, Next.Allow = `0 9 * * 1-5` |
| **EX3** | Mon 10:00 | – | `0 0 25 12 *` 48h | success | (Active nil) | | |
| **EX4** | 2026-12-25 12:00 | – | `0 0 25 12 *` 48h | pending | | `0 0 25 12 *` | |
| **EX5** | Mon 10:00 | `0 9 * * 1-5` 8h | `* * * * *` 24h | pending | | `* * * * *` | |
| **EX6** | Sat 2026-07-11 11:00 | `0 9 * * 1-5` 8h, `0 10 * * 6` 4h | – | success | `0 10 * * 6` | | |
| **EX7** | Mon 10:00 | `0 9 * * 1` 1h | – | pending | | | exact end is outside |
| **EX8** | Mon 09:00 | `0 9 * * 1` 1h | – | success | `0 9 * * 1` | | exact start is inside |
| **EX9** | Mon 10:30 | `* * * * *` 2h | – | success | `* * * * *` | | Next.Transition = Mon 12:30 |
| **EX10** | Mon 14:00 | `0 9 * * 1-5` 8h tz `America/New_York` | – (default tz `Europe/London`) | success | `0 9 * * 1-5` | | per-window tz wins |
| **EX11** | Mon 10:00 | `0 11 * * 1-5` 6h | – (default tz `Europe/Paris`) | success | `0 11 * * 1-5` | | 12:00 Paris (CEST), inside 11:00–17:00 |
| **EX12** | Mon 07:00 | merge(`0 6 * * 1-5` 2h, `0 9 * * 1-5` 8h) | – | success | `0 6 * * 1-5` | | |
| **EX13** | Fri 2026-12-25 10:00 | `0 9 * * 1-5` 8h | `0 0 25 12 *` 48h | pending | | `0 0 25 12 *` | |
| **EX14** | Sun 2026-07-05 12:00 | `0 0 * * *` 24h | `0 0 * * 0` 24h | pending | | `0 0 * * 0` | |

- **EX15** `evaluateWindows` with allow cron `invalid` → error containing `invalid allow cron`; exclude cron `not-a-cron`
  → error containing `invalid exclude cron`.
- **EX16** In the cluster: allow `* * * * *` for 24h on development → status entry `{phase: success, sha: <proposed>,
  active.allow: "* * * * *"}` and CommitStatus `success`; exclude-only with `0 0 29 2 *` → `success`, `active` nil;
  allow and exclude both `* * * * *` 24h → `pending`, `active.exclude: "* * * * *"`; spec environments reduced from
  three to one → the other two CommitStatuses are deleted; branch `environment/nonexistent` → `Ready=False` whose
  message contains `environment/nonexistent`; missing PromotionStrategy → `Ready=False`.
- **EX17** Predicate (B20), base PS generation 1 with one env `environment/development` (active dry/hydrated
  `dry-a`/`hyd-a`, proposed `dry-p`/`hyd-p`): Create/Delete/Generic → true; unchanged update → false;
  generation+1 → true; an env `environment/staging` appended → true; proposed hydrated SHA changed → true;
  active hydrated SHA changed → false; active dry SHA changed → false; `PullRequest = {ID: "7"}` → false;
  `status.conditions` set → false.

## Freedom

- Helper decomposition (`resolveTimezone`, `isInsideCronWindow`, `earliestTransition`, a `transitionCandidate` type) and
  log messages.
- Error wording other than L4/L5 and the B15/B17 prefixes.
- Whether `time.LoadLocation` results are cached.

## Notes

- Environments of the PromotionStrategy that are not listed in `spec.environments` get no CommitStatus from this gate.
- The latest-covering-occurrence rule (B14) avoids requeue churn for frequent crons with long durations.
