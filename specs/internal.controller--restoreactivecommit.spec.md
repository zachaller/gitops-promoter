---
specmd: 1
id: internal.controller--restoreactivecommit
title: RestoreActiveCommit controller (one-shot restore of an environment's active branch)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/restoreactivecommit_controller.go
generated: []
tests:
  - internal/controller/restoreactivecommit_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - applyconfiguration.api.v1alpha1
  - internal.git
  - internal.gitauth
  - internal.settings
  - internal.utils
  - internal.types.constants
  - internal.controller--core
  - internal.controller--changetransferpolicy
  - internal.controller--promotionstrategy
---

## Purpose

A `RestoreActiveCommit` (RAC) asks the promoter to roll one environment's **active** branch back to
the content of an earlier commit (`spec.sha`), exactly once, by pushing a new "restore" commit on top
of the current tip. The controller resolves `spec.promotionStrategyRef` + `spec.branch` to the
environment's ChangeTransferPolicy (CTP), makes that CTP the controller owner of the RAC, performs the
git restore through [[internal.git]] (`EnvironmentOperations.RestoreActiveBranch`), records the result
in status, and holds the environment blocked until the user sets `spec.blockEnvironment: false`. At
that point the controller stamps `Promoter-restore-unblocked-at` on the restore commit's
promotion-history git note and deletes the RAC. The CTP controller
([[internal.controller--changetransferpolicy]]) reads the RAC and the note to decide whether a
promotion PR may open or merge; this controller never touches pull requests or the proposed branch.

## Concepts

- **restore recorded**: `status.restoredFrom == spec.sha` (set only after a successful restore).
- **blocks environment**: `spec.BlocksEnvironment()` — true when `spec.blockEnvironment` is nil
  (default) or true.
- **restore clone identity**: the git clone identity `"<rac.namespace>/<rac.name>-revert"`, distinct
  from the CTP controller's long-lived clone of the same repository.
- **unblock stamp**: the `Promoter-restore-unblocked-at` key (`constants.TrailerRestoreUnblockedAt`)
  in the JSON promotion-history note (`git.PromoterHistoryNotesRef`) of the restore commit, written by
  `EnvironmentOperations.UnblockRestore`.

## API

```go
package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// RestoreActiveCommitReconciler reconciles a RestoreActiveCommit object.
// Constructed by cmd/ and by suite_test.go with exactly these exported fields.
type RestoreActiveCommitReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile implements B1–B14.
func (r *RestoreActiveCommitReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B15).
func (r *RestoreActiveCommitReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// handleFinalizer implements B3. The first result is true when the object is terminating and
// Reconcile must stop. (Other reconcilers in the package have their own methods with this name;
// keeping the name is optional but conventional.)
func (r *RestoreActiveCommitReconciler) handleFinalizer(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) (bool, error)

// strategyHasBranch reports whether ps.Spec.Environments contains an entry with Branch == branch.
func strategyHasBranch(ps *promoterv1alpha1.PromotionStrategy, branch string) bool
```

## Behavior

Reconcile order (each step runs only if the previous ones did not return):

- **B1** Status pattern: capture start time and `defer utils.HandleReconciliationResult(ctx, startTime,
  &rc, r.Client, r.Recorder, constants.RestoreActiveCommitControllerFieldOwner, &result, &err,
  &previousReady)`. Reconcile never writes status directly; all `rc.Status` changes are persisted by
  that deferred call (Ready=True with reason `ReconciliationSuccess` on nil error, Ready=False with
  reason `ReconciliationError` and message `Reconciliation failed: <err>` on error — see
  [[internal.utils]]).
- **B2** Get the RAC. Not found → return `ctrl.Result{}`, nil. Other errors → wrapped error
  (`failed to get RestoreActiveCommit: %w`).
- **B3** Finalizer handling (`promoterv1alpha1.RestoreActiveCommitFinalizer`), **before** the Ready
  condition is cleared:
  1. Not terminating and finalizer absent → add it with a single `r.Update` (no Get-retry loop; a
     conflict is returned as the reconcile error, wrapped `failed to add finalizer: %w`), then continue
     with B4.
  2. Not terminating and finalizer present → continue with B4.
  3. Terminating and finalizer absent → return `ctrl.Result{}`, nil (nothing else).
  4. Terminating and finalizer present → if the RAC does **not** block the environment, run the
     unblock procedure (B12) first; an unblock error is returned and the finalizer is kept. Then
     remove the finalizer with a single `r.Update` and return (error wrapped
     `failed to remove finalizer: %w`). On either error Reconcile returns `ctrl.Result{}` and that
     error immediately (no further steps, Ready not cleared). When the RAC still blocks the environment, the finalizer is
     removed **without** any git write (deleting the RAC, or deleting the PromotionStrategy, does not
     release the hold).
- **B4** `previousReady = utils.RemoveReadyCondition(&rc)`.
- **B5** `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`; an error is returned.
- **B6** Resolve the CTP: Get the PromotionStrategy `rc.Spec.PromotionStrategyRef.Name` in the RAC's
  namespace; error → `failed to get PromotionStrategy %q: %w` (so the Ready message contains the
  strategy name). If no entry of `ps.Spec.Environments` has `Branch == rc.Spec.Branch` → error
  `branch %q is not an environment on PromotionStrategy %q` (branch, strategy name). Then Get the CTP
  named `utils.ChangeTransferPolicyNameForEnvironment(ps.Name, rc.Spec.Branch)`; error →
  `failed to get ChangeTransferPolicy %q for PromotionStrategy %q branch %q: %w`.
- **B7** Owner reference, before any git work and even if the restore later fails: unless
  `rc.OwnerReferences` already contains an entry whose UID equals the CTP's UID, Server-Side Apply a
  `RestoreActiveCommit` apply configuration that declares **only** `metadata.ownerReferences` with one
  entry {apiVersion `promoter.argoproj.io/v1alpha1`, kind `ChangeTransferPolicy`, name, uid,
  controller=true, blockOwnerDeletion=true}, using `utils.ApplyPatch`, field owner
  `constants.RestoreActiveCommitControllerFieldOwner` and `client.ForceOwnership`. Patch a fresh bare
  object (name/namespace only) so the response does not overwrite the in-memory status; copy the
  resulting `OwnerReferences` back into `rc`. Error → `failed to set owner reference on
  RestoreActiveCommit %q: %w`.
- **B8** WHEN the restore is already recorded (`status.restoredFrom == spec.sha`, a plain string
  comparison; `spec.sha` is required by the CRD to be a 40/64-hex SHA, so it is never empty):
  - and the RAC blocks the environment → do nothing (no clone, no git write) and return the periodic
    requeue result (B14);
  - and it does not block → **unblock and self-delete**: run the unblock procedure (B12; error
    returned unchanged), then `r.Delete(rc)` ignoring NotFound (other errors wrapped
    `failed to delete RestoreActiveCommit after blockEnvironment was set false: %w`), return
    `ctrl.Result{}`, nil. Stamping before deleting means a CTP reconcile in between never sees a blocked note without a
    RAC.
- **B9** Otherwise perform the restore: resolve ScmProvider, Secret and GitRepository with
  `utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr,
  ctp.Spec.RepositoryReference, ctp)`; create the git auth provider with
  `gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, ObjectKey{ctp.Namespace,
  ctp.Spec.RepositoryReference.Name})`; build `git.NewEnvironmentOperations(gitRepo, gap,
  rc.Namespace+"/"+rc.Name+"-revert")`; `CloneRepo`; then
  `RestoreActiveBranch(ctx, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, rc.Spec.Sha)`. The clone
  MUST be removed (`RemoveClone`, error only logged) when this reconcile ends; the removal is
  deferred right after `NewEnvironmentOperations`, so it also runs when `CloneRepo` itself fails. Each
  failure is returned wrapped with context (repo name / ScmProvider name / branch and sha); the
  original's prefixes are `failed to get ScmProvider and secret for repo %q: %w`,
  `failed to create git auth provider for ScmProvider %q: %w`, `failed to clone repo %q: %w` and
  `failed to restore %q to %q: %w` (branch, sha).
- **B10** WHEN `RestoreActiveBranch` fails with a `*git.RestoreAlreadyReleasedError` (the active tip
  already is a restore of `spec.sha` whose note already carries the unblock stamp) THEN emit a
  `Normal` event, reason `constants.RestoreAlreadyReleasedReason`, action `Deleting`, message
  `fmt.Sprintf(constants.RestoreAlreadyReleasedMessage, rc.Name, err.ActiveTip)`, delete the RAC
  (NotFound ignored), and return `ctrl.Result{}`, nil. Because `blockEnvironment` is still true, the
  subsequent finalizer pass does not write the note, so the existing stamp is left unchanged.
- **B11** On success set `status.activeSha = result.ActiveSha`, `status.blockedDrySha =
  result.BlockedDrySha`, `status.restoredFrom = spec.sha`; emit a `Normal` event with action
  `Restoring` — reason `AlreadyRestored` when `result.Unchanged` (message
  `<activeBranch> already matches <sha> at <activeSha>; nothing was written`), else reason `Restored`
  (message `Restored <activeBranch> to <sha> as <activeSha>`); return the periodic requeue result
  (B14). The RAC is **not** deleted in this pass even when `blockEnvironment` is false: the status is
  persisted first so the next pass (B8) or the finalizer sees `activeSha` and can stamp the note.
- **B12** Unblock procedure (used by B3.4 and B8):
  1. If the restore is not recorded (`status.restoredFrom != spec.sha`) or `status.activeSha` is
     empty → log and return nil (nothing to unblock).
  2. Load the CTP named `utils.ChangeTransferPolicyNameForEnvironment(spec.promotionStrategyRef.name,
     spec.branch)` directly, **without** requiring the PromotionStrategy or the branch to still exist
     on it (empty ref name or branch → error `RestoreActiveCommit %q has empty promotionStrategyRef or
     branch`; Get error → `failed to get ChangeTransferPolicy %q: %w`). If the CTP is NotFound (checked
     with `IsNotFound` through the wrap) → log and return nil so the finalizer can still be released;
     any other error → `failed to resolve ChangeTransferPolicy for unblock: %w`.
  3. Resolve provider/secret/repo and auth as in B9, build operations with the same
     `-revert` clone identity, `CloneRepo`, then `FetchNotes`, then
     `UnblockRestore(ctx, status.activeSha, time.Now())`. Remove the clone when done.
  4. If `UnblockRestore` returns true, emit `Normal` event reason `RestoreUnblocked`, action
     `Unblocking`, message `Stamped Promoter-restore-unblocked-at on <activeSha> so promotion may
     resume`. [[internal.git#B58]] returns true both when it wrote the stamp and when the note
     already carried it, so the event is emitted again on an idempotent second pass (e.g. the
     finalizer pass after B8's self-delete); it returns false only when `activeSha` is not a restore
     commit. Writing is idempotent (an existing stamp is not rewritten).
- **B13** The restore runs at most once per RAC: after B11 has been persisted, every later reconcile
  takes the B8 path and never clones or calls `RestoreActiveBranch` again, so a later promotion on the
  active branch is never overwritten.
- **B14** Periodic requeue result: `ctrl.Result{RequeueAfter: d}` where `d` is
  `settings.GetRequeueDuration[promoterv1alpha1.RestoreActiveCommitConfiguration](ctx, r.SettingsMgr)`
  (ControllerConfiguration `spec.restoreActiveCommit.workQueue.requeueDuration`; shipped default 5m,
  tests shorten it to 200ms). Error → `failed to get requeue duration for RestoreActiveCommit: %w`
  (returned with `ctrl.Result{}`). This requeue is what drives the B8 unblock when `blockEnvironment` was
  already false at creation.
- **B15** `SetupWithManager` reads the rate limiter (`settings.GetRateLimiterDirect[RestoreActiveCommitConfiguration,
  ctrl.Request]`) and max concurrent reconciles (`settings.GetMaxConcurrentReconcilesDirect[...]`)
  directly from the API server (errors wrapped), then registers
  `For(&RestoreActiveCommit{})` with predicate `predicate.Or(GenerationChangedPredicate{}, an update
  predicate that is true when the old object has no deletionTimestamp and the new one has one)`
  (that second predicate is a `predicate.Funcs` with only `UpdateFunc` set, so its Create, Delete and
  Generic events return true by default), and
  `controller.Options{MaxConcurrentReconciles, RateLimiter}`. (Create events pass through
  GenerationChangedPredicate; metadata-only updates such as label or ownerReference edits do not
  trigger a reconcile; a delete request does.)

## Errors

- **E1** Ready=False messages observed by tests (all prefixed `Reconciliation failed: ` by the
  status handler): missing strategy → contains the strategy name (e.g. `does-not-exist`); branch not
  on strategy → contains both the branch and the strategy name.
- **E2** Spec immutability (`promotionStrategyRef, branch, and sha are immutable`) is enforced by CRD
  CEL validation in [[api.v1alpha1]], not by this controller.

## Literals

| Thing | Value |
|---|---|
| Finalizer | `promoterv1alpha1.RestoreActiveCommitFinalizer` (`restoreactivecommit.promoter.argoproj.io/finalizer`) |
| Field owner | `constants.RestoreActiveCommitControllerFieldOwner` (`promoter.argoproj.io/restoreactivecommit-controller`) |
| Clone identity | `<namespace>/<name>-revert` |
| Event reasons | `Restored`, `AlreadyRestored` (action `Restoring`); `RestoreUnblocked` (action `Unblocking`); `RestoreAlreadyReleased` (action `Deleting`). Only `RestoreAlreadyReleased` has a constant (`constants.RestoreAlreadyReleasedReason`/`...Message`); the other three reasons and their messages are string literals in the controller — do not add constants to [[internal.types.constants]]. |
| Owner ref | apiVersion `promoter.argoproj.io/v1alpha1`, kind `ChangeTransferPolicy`, controller=true, blockOwnerDeletion=true |

## State and Concurrency

- **S1** No in-memory state across reconciles. Every finalizer add/remove is a single Update attempt;
  conflicts surface as reconcile errors and are retried by the workqueue with a fresh Get (re-Getting
  inside the reconcile would resurrect a stale Ready condition).

## Side Effects

- **X1** Git (via [[internal.git]]): one temporary clone per pass that needs git, pushed restore
  commit on the CTP's active branch (proposed branch untouched), promotion-history note writes
  (`Promoter-restored-from` on restore by `RestoreActiveBranch`; `Promoter-restore-unblocked-at` by
  `UnblockRestore`).
- **X2** Kubernetes: Update (finalizer), SSA patch of ownerReferences, Delete of the RAC itself, status
  SSA by the deferred handler, Events listed in Literals.

## Examples

- **EX1** blockEnvironment unset: create RAC → finalizer added, owner ref set, restore pushed, status
  `{restoredFrom: spec.sha, activeSha: <new tip>, blockedDrySha: <dry sha of old tip's
  hydrator.metadata>}`, Ready=True. User sets `blockEnvironment: false` → (generation change) stamp
  note, delete RAC → finalizer pass stamps again idempotently (no rewrite) → object gone.
- **EX2** blockEnvironment false at creation: pass 1 restores and records status (Ready=True); pass 2
  (periodic requeue) stamps and deletes; finalizer pass releases.
- **EX3** Tip already a released restore of spec.sha: pass 1 gets `RestoreAlreadyReleasedError` →
  event + delete; finalizer pass releases without touching the note (its original timestamp stays).
- **EX4** CTP deleted while RAC (restore recorded, blocking) remains, then RAC deleted → finalizer
  released without git work.

## Freedom

- Helper decomposition and names (other than `strategyHasBranch`), log messages and levels.
- Exact wording of wrapped error messages beyond what E1 requires.
- Whether the clone/auth setup is shared between the restore and unblock paths.

## Notes

- Held-out test helpers used by other units' tests. They are defined in
  `internal/controller/restoreactivecommit_controller_test.go` (held out with this unit) and called by
  `changetransferpolicy_controller_test.go`; a rewriter of this unit who wants to compile or vet the
  package before verification must provide stand-ins with exactly these signatures (import
  `"k8s.io/apimachinery/pkg/types"`):
  ```go
  // Eventually: Get the RestoreActiveCommit at key, set spec.blockEnvironment = ptr(false), Update.
  func clearRevertBlockEnvironment(ctx context.Context, key types.NamespacedName)
  // Returns (does not create) a PromotionStrategy name/"default" on repoName with one environment
  // {Branch: branch} and orderCommitStatusRef {promoter.argoproj.io, DependentsSuccessfulCommitStatus,
  // "missing-order-gate"} (a gate that does not exist, so the PS controller never creates a CTP).
  func promotionStrategyForRestore(name, repoName, branch string) *promoterv1alpha1.PromotionStrategy
  ```
- Test helpers used by this unit's tests but defined elsewhere: `changeTransferPolicyNameForRevert`,
  `deleteRestoreActiveCommitsForPolicy`, `fetchPromotionHistoryNote` (CTP unit tests/impl),
  `restoreActiveBranchViaGit`, `unblockRestoreViaGit` (suite_test.go), and `scmTarget.prName`
  (scmtarget_test.go; returns the PullRequest object name `utils.PullRequestName(...)` directly, so the
  development PR key is `{scmTarget.prName(gitRepo, proposed, active), "default"}`). Integration tests in this file
  also rely on the CTP controller adopting replacement RACs and refusing to re-promote the blocked dry
  SHA; that behavior is specified in [[internal.controller--changetransferpolicy]].
