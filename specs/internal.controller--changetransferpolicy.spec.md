---
specmd: 1
id: internal.controller--changetransferpolicy
title: ChangeTransferPolicy controller (per-environment promotion state, pull request lifecycle, promotion history notes, restore gate)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/changetransferpolicy_controller.go
generated: []
tests:
  - internal/controller/changetransferpolicy_controller_test.go
  - internal/controller/changetransferpolicy_labels_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - applyconfiguration.api.v1alpha1
  - internal.git
  - internal.gitauth
  - internal.labels
  - internal.settings
  - internal.utils
  - internal.types.constants
  - internal.types.conditions
  - internal.controller--core
  - internal.controller--pullrequest
  - internal.controller--changetransferpolicyhistory
---

## Purpose

A `ChangeTransferPolicy` (CTP) is created by the PromotionStrategy controller
([[internal.controller--promotionstrategy]]) for one environment. It moves hydrated commits from
`spec.proposedBranch` (e.g. `environment/dev-next`) to `spec.activeBranch` (e.g. `environment/dev`).
Each reconcile:

1. clones and fetches the repository ([[internal.git]]);
2. computes `status.active` and `status.proposed` (hydrated SHAs, dry metadata, commit statuses);
3. keeps a single owned `PullRequest` object (handled by [[internal.controller--pullrequest]]) open
   while proposed and active dry SHAs differ;
4. sets that PullRequest's `spec.state` to `merged` when every proposed commit status is `success` and
   `spec.autoMerge` is true;
5. writes a promotion-history git note on the merge commit before it lets the PullRequest be deleted;
6. keeps one owned `ChangeTransferPolicyHistory` object, whose status the
   [[internal.controller--changetransferpolicyhistory]] controller fills;
7. honours restores made through `RestoreActiveCommit` objects ([[internal.controller--restoreactivecommit]]).

It is woken by its own spec/annotation changes, by owned PullRequest and history changes, by
RestoreActiveCommits, by an in-process enqueue channel, and directly by CommitStatus changes on the
hydrated SHAs it has recorded (B60–B64).

All status is written once per reconcile by `utils.HandleReconciliationResult` ([[internal.utils]]),
which uses Server-Side Apply (SSA). Tests observe the behavior through Kubernetes objects, the fake SCM
([[internal.scms.fake]]), git, and events.

## Concepts

- **PR labels of a CTP**: `promoterv1alpha1.PromotionStrategyLabel = KubeSafeLabel(ctp.Labels[PromotionStrategyLabel])`,
  `ChangeTransferPolicyLabel = KubeSafeLabel(ctp.Name)`, `EnvironmentLabel = KubeSafeLabel(ctp.Spec.ActiveBranch)`.
  The "CTP's PRs" are the PullRequests in `ctp.Namespace` that match all three labels; the list
  options are built by `ctpPullRequestListOptions(ctp)` (namespace + that label selector), which the
  tests also call.
- **CTP finalizer on PR**: `promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer`.
- **CTP cleanup finalizer**: `promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer`, which
  is placed on the CTP itself.
- **apply**: SSA Patch via `utils.ApplyPatch{ApplyConfig: ...}` with
  `client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner)` and `client.ForceOwnership`.
- **owned-PR apply config**: the result of `pullRequestApplyOwnedByChangeTransferPolicy` (B40).
- **history name**: `utils.GetChangeTransferPolicyHistoryName(ctp.Name)`.
- **revert gate**: the restore state for one reconcile (type `revertGate`, B47).
- **trailers**: the `trailers map[string]string` type with `String()`. It is declared in
  `pullrequest_controller.go`. `String()` prints the keys sorted, one `key: value\n` line each.

## API

```go
package controller

import (
	"context"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	prlabels "github.com/argoproj-labs/gitops-promoter/internal/labels"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// CTPEnqueueFunc enqueues a CTP reconcile request without modifying the object.
type CTPEnqueueFunc func(namespace, name string)

type ChangeTransferPolicyReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	enqueueFunc CTPEnqueueFunc // set by SetupWithManager

	// EnqueuePR / EnqueueCTPH may be nil (tests build reconcilers without them).
	EnqueuePR   PREnqueueFunc   // declared in pullrequest_controller.go
	EnqueueCTPH CTPHEnqueueFunc // declared in changetransferpolicyhistory_controller.go

	// legacyPullRequestNameOnly: when non-nil and it returns true for a policy, the policy names its
	// PullRequest with the legacy (pre-0.52) name only (B63). suite_test.go sets this field by name.
	legacyPullRequestNameOnly func(*promoterv1alpha1.ChangeTransferPolicy) bool

	labelEvaluator prlabels.Evaluator // zero value usable
}

func (r *ChangeTransferPolicyReconciler) GetEnqueueFunc() CTPEnqueueFunc
func (r *ChangeTransferPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)
func (r *ChangeTransferPolicyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

type TooManyMatchingShaError struct {
	commitStatusKey string
	commitStatuses  []promoterv1alpha1.CommitStatus
}

func NewTooManyMatchingShaError(commitStatusKey string, commitStatuses []promoterv1alpha1.CommitStatus) error // returns *TooManyMatchingShaError
func (e *TooManyMatchingShaError) Error() string

func TemplatePullRequest(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, string, error) // title, description
func TemplateCommitMessage(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, error)

// ---- unexported, called by tests or by other files of the package ----

type revertGate struct {
	pendingRevert string // name of a RestoreActiveCommit whose restore is not recorded yet
	blockedDrySha string
	isRestoreTip  bool
	unblocked     bool
}

// Field-index names on ChangeTransferPolicy (B60, B64).
const (
	ctpProposedHydratedShaIndex = ".status.proposed.hydrated.sha"
	ctpActiveHydratedShaIndex   = ".status.active.hydrated.sha"
)

func (r *ChangeTransferPolicyReconciler) calculateStatus(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error
func (r *ChangeTransferPolicyReconciler) emitPromotionLifecycleEvents(ctp *promoterv1alpha1.ChangeTransferPolicy, prev *promoterv1alpha1.ChangeTransferPolicyStatus)
func (r *ChangeTransferPolicyReconciler) setCommitStatusState(ctx context.Context, targetCommitBranchState *promoterv1alpha1.CommitBranchState, commitStatuses []promoterv1alpha1.CommitStatusSelector) error // B13
func (r *ChangeTransferPolicyReconciler) setPullRequestState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error
func (r *ChangeTransferPolicyReconciler) pullRequestName(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitRepo *promoterv1alpha1.GitRepository) (string, error) // B63
func (r *ChangeTransferPolicyReconciler) handlePRFinalizerRemoval(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error
func (r *ChangeTransferPolicyReconciler) writePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error
func (r *ChangeTransferPolicyReconciler) createOrUpdatePullRequest(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, gate revertGate) (*promoterv1alpha1.PullRequest, error)
func (r *ChangeTransferPolicyReconciler) skipPullRequestAfterRevert(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, gitOperations *git.EnvironmentOperations) (bool, error)
func (r *ChangeTransferPolicyReconciler) deleteSupersededRestoreActiveCommits(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error
func (r *ChangeTransferPolicyReconciler) evaluateRevertGate(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (revertGate, error)
func (r *ChangeTransferPolicyReconciler) handleFinalizer(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (bool, error)

func changeTransferPolicyNameForRevert(rc *promoterv1alpha1.RestoreActiveCommit) string
func restoreActiveCommitSuperseded(activeSha, tip string, isAncestor bool) bool
func commitNotInClone(err error) bool
func tooManyPRsError(pr *promoterv1alpha1.PullRequestList) error
func assembleCommitMessageWithTrailers(base string, commitTrailers trailers) string
func encodeTrailerDescription(description string) (string, error)
func getFirstTrailerValue(trailers map[string][]string, key string) string // used by the CTPH controller
func removeKnownTrailers(input string) string                             // used by the CTPH controller
func pullRequestUpdateEnqueuesChangeTransferPolicyPredicate() predicate.Predicate // B61
func commitStatusPhaseChangedPredicate() predicate.Funcs                       // B62
func changeTransferPoliciesForShas(ctx context.Context, c client.Client, shas ...string) []types.NamespacedName // B64
func ctpPullRequestListOptions(ctp *promoterv1alpha1.ChangeTransferPolicy) *client.ListOptions                // Concepts

// recommended internal helpers (names free)
func pullRequestApplyOwnedByChangeTransferPolicy(pr *promoterv1alpha1.PullRequest, specStateOverride *promoterv1alpha1.PullRequestState, includeCTPFinalizer bool) *acv1alpha1.PullRequestApplyConfiguration
func changeTransferPolicyPredicate() predicate.Predicate                          // B60 For predicate
func enqueueChangeTransferPoliciesForCommitStatus(c client.Client) handler.Funcs   // B64
func readyConditionStatus(pr *promoterv1alpha1.PullRequest) metav1.ConditionStatus // B61
func readyConditionCurrent(pr *promoterv1alpha1.PullRequest) bool                  // B61
```

RBAC markers (verbatim, on the reconciler):

```
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch;patch;create
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch;create;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
```

## Behavior

### Reconcile (order is normative)

- **B1** Defer `utils.HandleReconciliationResult(ctx, start, &ctp, r.Client, r.Recorder,
  constants.ChangeTransferPolicyControllerFieldOwner, &result, &err, &previousReady)`. This applies
  status and sets the Ready condition. On error the Ready message is `"Reconciliation failed: " + err.Error()`.
  The reconciler MUST NOT write status any other way.
- **B2** Get the CTP. On NotFound, return `{}`, nil. Any other error is wrapped as
  `"failed to get ChangeTransferPolicy: %w"`.
- **B3** Call `handleFinalizer` (B44). If it reports deleted or returns an error, return that error.
- **B4** Set `previousReady = utils.RemoveReadyCondition(&ctp)`. Then call
  `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)` and return its error unchanged.
- **B5** Upsert the ChangeTransferPolicyHistory (B42) on every reconcile, before any git work, so that a
  deleted history object is recreated on the next reconcile.
- **B6** Resolve the repository:
  - `utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, &ctp)`,
    with error `"failed to get ScmProvider and secret for repo %q: %w"`;
  - `gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, ObjectKey{ns, repoRefName})`,
    with error `"failed to create git auth provider for ScmProvider %q: %w"` (scmProvider.GetName());
  - `utils.GetGitRepositoryFromObjectKey`, with error `"failed to get GitRepository: %w"`;
  - `git.NewEnvironmentOperations(gitRepo, provider, ctp.Namespace+"/"+ctp.Name)`;
  - `CloneRepo`, with error `"failed to clone repo %q: %w"`;
  - `SnapshotRemoteRefs(ctx, proposedBranch, activeBranch)`. On failure, log only;
  - `FetchNotes`, with error `"failed to fetch git notes: %w"`.
- **B7** Next:
  1. `handlePRFinalizerRemoval` (B30), with error `"failed to handle PR finalizer removal: %w"`;
  2. deep-copy `ctp.Status` as `prev`;
  3. `calculateStatus` (B10), with error `"failed to calculate ChangeTransferPolicy status: %w"`;
  4. `emitPromotionLifecycleEvents(&ctp, &prev)` (B20).
- **B8** Then, in order:
  1. `deleteSupersededRestoreActiveCommits` (B50), with error `"failed to delete superseded RestoreActiveCommits: %w"`;
  2. adopt the restore tip (B51), with error `"failed to adopt restore tip as RestoreActiveCommit: %w"`;
  3. `evaluateRevertGate` (B47), with error `"failed to evaluate revert gate: %w"`;
  4. the ours-merge (B55), with error `"failed to git merge for conflict resolution: %w"`. If it merged,
     return `RequeueAfter: 100ms` at once. The PR is not touched in that pass, so it never carries a
     stale `mergeSha`.
- **B9** Then:
  1. `createOrUpdatePullRequest` (B33), with error `"failed to set promotion state: %w"`;
  2. if it returned a PR, call
     `utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, pr)`;
  3. `mergePullRequests` (B53), with error `"failed to merge pull requests: %w"`, and the same inheritance
     for a returned PR;
  4. return `RequeueAfter = settings.GetRequeueDuration[ChangeTransferPolicyConfiguration]`, with error
     `"failed to get global promotion configuration: %w"`.

  As a result, a PR whose Ready condition is False makes the CTP Ready False. Once the PR recovers and
  the PR update reaches the CTP (B60), the CTP becomes Ready again.

### Status computation

- **B10** `calculateStatus` MUST:
  - get the proposed tip with `GetBranchSha(ctx, proposedBranch, status.proposed.hydrated.sha)`. If the
    error text contains `couldn't find remote ref`, the error is
    `"failed to get SHAs for proposed branch %q: %w (this branch may not exist yet - check if your hydrator is running and has processed this branch)"`.
    Otherwise it is `"failed to get SHAs for proposed branch %q: %w"`;
  - get the active tip with `GetBranchSha(ctx, activeBranch, status.active.hydrated.sha)`, with error
    `"failed to get SHAs for active branch %q: %w"`;
  - call `LoadCommitAndMetadataBlobs(ctx, activePath, activeSha, proposedSha)`, with error
    `"failed to prefetch commit metadata objects: %w"`.

  A missing proposed branch therefore fails before any metadata validation and emits no
  MissingProposedHydratorMetadata event.
- **B11** Commit metadata (error `"failed to set commit metadata: %w"` around any failure):
  - `status.active.dry = GetShaMetadataFromFile(activeSha, activePath)`. The dry references come from
    [[internal.git]], which already clears a reference's `commit.sha` / `commit.repoURL` when it would
    fail the CommitMetadata CRD validation and keeps the reference (e.g. `commit.subject`), so the status
    apply succeeds; this unit copies the metadata as returned and does not filter references itself;
  - `status.proposed.dry = GetShaMetadataFromFile(proposedSha, activePath)`;
  - `status.active.hydrated = GetShaMetadataFromGit(activeSha)`, with
    `Body = removeKnownTrailers(Body)`;
  - `status.proposed.hydrated = GetShaMetadataFromGit(proposedSha)`, with the body unchanged;
  - `note := FindMatchingHydratorNote(proposedSha, status.proposed.dry.sha, git.MaxHydratorNoteFirstParentWalk)`.
    When a note is found, `status.proposed.note = &HydratorMetadata{DrySha: note.DrySha}`. Otherwise it
    MUST be set to `nil`. A nil note is the cleared state: setting an empty struct would make SSA fail
    with a null-validation error. Because of the first-parent walk, the note's dry SHA is still found
    after an ours-merge commit sits on top of the hydrated commit.
- **B12** Proposed dry validation:
  - It is skipped when `status.proposed.dry.sha != ""` or when proposed hydrated SHA == active hydrated
    SHA.
  - Otherwise the error message is
    `proposed branch "<proposedBranch>" has hydrated commit <proposedHydratedSha> but no dry SHA from "<metadataPath>" on that commit`.
  - When `spec.activePath` is set, append `; ensure the hydrator writes hydrator.metadata under activePath "<activePath>"`.
  - When `status.proposed.note.drySha` is non-empty, append ` (git note reports dry SHA <sha>, confirming hydration ran)`.
  - `metadataPath` is `hydrator.metadata` when `activePath` is empty, else `path.Join(activePath, "hydrator.metadata")`.
  - On failure, emit Warning `constants.MissingProposedHydratorMetadataReason`, action
    `EvaluatingPromotion`, with `constants.MissingProposedHydratorMetadataMessage` and args
    (proposedBranch, proposedHydratedSha, metadataPath). Return the error without wrapping. The Ready
    message is then `Reconciliation failed: failed to calculate ChangeTransferPolicy status: proposed branch ...`.
- **B13** Commit statuses: first for `status.active` with `spec.activeCommitStatuses`, then for
  `status.proposed` with `spec.proposedCommitStatuses`. For each selector, in spec order:
  - This is `setCommitStatusState(ctx, branchState, selectors)`. It uses only `r.List` (tests build the
    reconciler with just a fake `Client` that has the `.spec.sha` index, and no Recorder).
  - List `CommitStatus` across all namespaces (no namespace option) with label
    `promoterv1alpha1.CommitStatusLabel = key` (the key verbatim, NOT passed through `KubeSafeLabel`:
    the CRD restricts keys to valid label values and gate controllers stamp the raw key) and field selector
    `.spec.sha = <that branch's hydrated sha>`. The `.spec.sha` field index on `CommitStatus` is
    registered by the PromotionStrategy controller's `SetupWithManager`
    ([[internal.controller--promotionstrategy#B13]]), not by this unit or the CommitStatus controller;
    this unit only uses it.
  - With exactly one match, use `{Key, Phase: cs.Spec.Phase, Url: cs.Spec.Url, Description: cs.Spec.Description}`,
    where an empty spec phase becomes `pending`. The phase is read from **spec**, not status.
  - With more than one match, use `{Key, Phase: "pending"}` and remember
    `NewTooManyMatchingShaError(key, items)`.
  - With no match, use `{Key, Phase: "pending", Description: "Waiting for status to be reported"}`.
  - Keys are matched exactly: `soak.time`, `my_check` and `a--b` each find the CommitStatus labelled
    with that same value, and keys that differ only in punctuation (`my_check`, `my.check`, `my-check`)
    never read each other's CommitStatus (the unmatched ones report `pending`).
  - The branch's `CommitStatuses` slice is replaced with exactly these entries. It is non-nil and empty
    when there are no selectors.
  - If a TooManyMatchingShaError was remembered, return it after the replacement. The caller emits
    Warning `constants.TooManyMatchingShaReason`, action `EvaluatingPromotion`, with message
    `constants.TooManyMatchingShaActiveMessage` / `TooManyMatchingShaProposedMessage`, and wraps the error
    as `"failed to set active commit status state: %w"` / `"failed to set proposed commit status state: %w"`.
  - Any other List error is wrapped as `"failed to list CommitStatuses for key %q and SHA %q: %w"` and
    returned at once; the branch's `CommitStatuses` slice is then left as it was (not replaced, not
    truncated), and the caller returns the error without the TooManyMatchingSha event.
- **B14** Finally call `setPullRequestState` (B15), with error `"failed to set pull request status state: %w"`.
- **B15** `setPullRequestState`:
  - List the CTP's PRs.
  - 0 PRs: leave `status.pullRequest` unchanged.
  - More than 1: return `tooManyPRsError`.
  - If the single PR has `status.id == ""` and `status.state == ""` (a successor PR the PullRequest
    controller has not reconciled yet), set `status.pullRequest = nil`. Never set an all-empty struct,
    for the same SSA null reason as B11.
  - Otherwise allocate `status.pullRequest` if it is nil and copy `ID`, `State`, `PRCreationTime`, `Url`
    and `MergedTargetSha` from the PR status. No other field is touched (`PRMergeTime` and any field
    already in `status.pullRequest` keep their values; there is no `externallyMergedOrClosed` field to
    copy). List error → `"failed to list PullRequests for ChangeTransferPolicy %q status update: %w"`.
  - If that PR has a deletion timestamp, still carries the CTP finalizer on PR, **and**
    `pullRequestStatusIsFinalized(pr)` is true (its deletion outcome is recorded: closed, unknown, empty
    ID, or merged with a non-empty mergedTargetSha), call `r.enqueueFunc(ns, name)` when it is non-nil.
    This makes the CTP reconcile again after the status is persisted, so B30 can release the
    finalizer. While the outcome is not recorded (merged without mergedTargetSha, `merged-or-closed`,
    `open`), do NOT enqueue: B30 would only keep the finalizer, and the PullRequest controller's status
    update that records the outcome wakes the CTP through B61. The status copy above happens in every
    case.

### Events on transitions

- **B20** `emitPromotionLifecycleEvents(ctp, prev)` works on `cur = ctp.Status` and records events
  through `r.Recorder` on the CTP. It does not use the client.
  - Define `pendingX = X.proposed.dry.sha != "" && X.proposed.dry.sha != X.active.dry.sha` (for X = cur
    and X = prev), and `newAttempt = pendingNow && (!pendingBefore || prev.proposed.dry.sha != cur.proposed.dry.sha)`.
  - On newAttempt, emit Normal `PromotionStartedReason`, action `Promoting`, with
    `PromotionStartedMessage` (cur proposed dry, activeBranch, cur active dry).
  - If pendingNow, then for each cur proposed status whose phase is not `success` and that either has
    newAttempt set or a phase different from the same key in prev: emit `PromotionBlockedReason`, action
    `Promoting`, with `PromotionBlockedMessage` (proposed dry, activeBranch, key, phase). The type is
    Warning when the phase is `failure`, otherwise Normal.
  - If prev and cur active dry are both non-empty and differ, emit Normal `PromotionCompletedReason`,
    action `Promoting`, with `PromotionCompletedMessage` (activeBranch, cur active dry, prev active dry).
  - Unchanged state emits nothing.

### PullRequest finalizer release and promotion history note

- **B30** `handlePRFinalizerRemoval`:
  - List the CTP's PRs, with error `"failed to list PullRequests for finalizer check: %w"`. With 0 PRs
    return nil; with more than 1 return `tooManyPRsError`.
  - Get the live PR by key, with error `"failed to get PullRequest for finalizer removal: %w"`.
  - Return nil unless the PR is being deleted **and** has the CTP finalizer on PR.
  - Call `ensurePromotionHistoryNote` (B31). On error, emit Warning `PromotionHistoryNoteFailedReason`,
    action `WritingPromotionHistoryNote`, with `PromotionHistoryNoteFailedMessage` (prName, err), and
    return `"failed to write promotion history note for PullRequest %q: %w"`.
  - Then release the finalizer only when all of these hold:
    - `ctp.Status.PullRequest != nil`;
    - its ID, State and MergedTargetSha all equal the live PR's status;
    - `pullRequestStatusIsFinalized(livePR)` is true. This is defined in pullrequest_controller.go: true
      when the ID is empty, or the state is closed or unknown, or the state is merged with a non-empty
      mergedTargetSha.
  - Release means: apply `pullRequestApplyOwnedByChangeTransferPolicy(livePR, nil, false)`, which has no
    finalizer, so SSA drops the CTP finalizer on PR. The error is
    `"failed to remove CTP finalizer from PullRequest: %w"`.
  - The PR deletion itself waits for this release. While it has not happened, the PR keeps the finalizer.
- **B31** `ensurePromotionHistoryNote(livePR)`:
  - Only acts when `livePR.Status.State == merged` and `MergedTargetSha != ""`. This lets the note be
    written as soon as the PR reports the merge, even before the CTP status caught up. In that case the
    finalizer is still held.
  - If `GetHistoryNote(mergedTargetSha)` already returns entries, return nil. Do not push a new note and
    do not enqueue a CTPH reconcile. The error is
    `"failed to check for an existing history note on merge commit %q: %w"`.
  - Otherwise call `GetBranchSha(ctx, activeBranch, status.active.hydrated.sha)` so the merge commit is
    in the clone. The error is `"failed to fetch active branch %q before writing promotion history note: %w"`.
  - Then call `writePromotionHistoryNote`. On success, call
    `r.EnqueueCTPH(ctp.Namespace, GetChangeTransferPolicyHistoryName(ctp.Name))` when EnqueueCTPH is
    non-nil.
- **B32** `writePromotionHistoryNote(ctx, ctp, gitOps, livePR)`:
  - Return nil when the state is closed, unknown or any other non-merged state.
  - Parse the trailers with `git.ParseTrailersFromMessage(ctx, livePR.Spec.Commit.Message)`. The error
    is `"failed to parse trailers from PullRequest commit message: %w"`. Return nil when there are no
    trailers or when `MergedTargetSha` is empty.
  - If `TrailerPullRequestMergeTime` is absent, set it to the merge commit's
    `GetShaMetadataFromGit(...).CommitTime.Format(time.RFC3339)` (no `.UTC()` conversion: the
    time's own location is kept). The error is
    `"failed to get commit time for merge commit %q: %w"`.
  - Reconcile with the merge commit. Read the dry SHA with
    `GetShaMetadataFromFile(mergedTargetSha, activePath)`:
    - A `*git.MalformedHydratorMetadataError` is logged and treated as "" (keep the snapshot).
    - Other errors are `"failed to read dry sha from merge commit %q: %w"`.
  - If the merged dry SHA is non-empty and differs from the `TrailerShaDryProposed` value:
    - emit Warning `PromotionHistoryNoteMergeCommitSnapshotMismatchReason`, action
      `WritingPromotionHistoryNote`, with
      `PromotionHistoryNoteMergeCommitSnapshotMismatchMessage` (prName, snapshotDry, mergedDry);
    - set `TrailerShaDryProposed` to the merged dry SHA;
    - set `TrailerShaHydratedProposed` to the merge commit's second parent (`GetCommitParents`), when it
      has at least 2 parents. On a read error, keep the snapshot;
    - set `TrailerMergeCommitSnapshotMismatch` to `"true"`.
  - Write the note with `SetHistoryNote(mergedTargetSha, trailers)`. The error is
    `"failed to set history note on merge commit %q: %w"`.
  - A merge whose message lost its trailers (for example an SCM squash with a custom message) still
    gets a note, because the trailers come from the PR spec and not from the merge commit.

### Pull request creation / update

- **B33** `createOrUpdatePullRequest(ctx, ctp, gitOps, gate)`:
  1. If `status.proposed.dry.sha == status.active.dry.sha`, call `enqueuePullRequestsForCTP`. When
     `EnqueuePR` is non-nil and `status.pullRequest` has a non-empty ID and state `open`, it lists the
     CTP's PRs and calls `EnqueuePR(ns, name)` for each one not being deleted. This lets an externally
     merged PR be noticed and deleted quickly. List errors are only logged. Then return `nil, nil`.
  2. If `skipPullRequestAfterRevert` (B48) returns true, return `nil, nil`. Its error is returned as is.
  3. Get the GitRepository named by `spec.repositoryReference`, with error `"failed to get GitRepository %q: %w"`.
     Compute `prName = r.pullRequestName(ctx, ctp, gitRepo)` (B63); its error is returned unwrapped.
  4. Find the PromotionStrategy. It is the owner reference with Kind `PromotionStrategy` and
     `Controller=true`; Get it, with error `"failed to get PromotionStrategy %q in namespace %q: %w"`,
     wrapped as `"failed to get PromotionStrategy for template: %w"`. With no such owner it is nil.
     Get the template with `SettingsMgr.GetPullRequestControllersTemplate(ctx)`, with error
     `"failed to get pull request template from settings: %w"`. Render title, description and commit
     message (B57) with data `{"ChangeTransferPolicy": ctp, "PromotionStrategy": ps}`; the
     `PromotionStrategy` key is always present, holding a nil `*PromotionStrategy` when there is no
     owner (templates see it as false). The rendered commit message has trailing `"\n"` trimmed.
  5. Get the existing PR `ns/prName`. A non-NotFound error is `"failed to get existing PullRequest: %w"`.
     If it exists and its status state is `merged`, `closed` or `mergedOrClosed`, or it has a deletion
     timestamp, return the existing PR at once. Do not apply anything and do not use `r.Recorder`;
     tests call this path with a nil Recorder. Its spec (mergeSha, commit message) MUST stay exactly as
     it was, because the note in B32 depends on it.
  6. Commit message:
     - New PR: the rendered message.
     - Existing PR: `assembleCommitMessageWithTrailers(rendered, t)` with these trailers:
       - `TrailerPullRequestID` = existing `status.id` (written even when empty; every trailer below
         is set unconditionally, so empty values render as `<key>: ` lines);
       - `TrailerPullRequestSourceBranch` = proposedBranch;
       - `TrailerPullRequestTargetBranch` = activeBranch;
       - `TrailerPullRequestCreationTime` = existing `status.prCreationTime` (RFC3339);
       - `TrailerPullRequestUrl` = existing `status.url`;
       - for each active, then proposed, commit status: `<prefix><key>-phase` = phase,
         `<prefix><key>-url` = url, and when the description is non-empty
         `<prefix><key>-description` = `encodeTrailerDescription(description)`. The prefix is
         `TrailerCommitStatusActivePrefix` or `TrailerCommitStatusProposedPrefix`;
       - `TrailerShaHydratedActive`, `TrailerShaHydratedProposed`, `TrailerShaDryActive` and
         `TrailerShaDryProposed` from status.
  7. `spec.state` is the existing PR's `spec.state`, or `open` for a new PR.
  8. Labels (B34).
  9. Build the desired PR:
     - metadata labels = `utils.StampInstanceIDLabel` of the PR labels of a CTP;
     - one owner reference to the CTP (`promoter.argoproj.io/v1alpha1`, Kind `ChangeTransferPolicy`,
       name, UID, `Controller=true`, `BlockOwnerDeletion=true`);
     - spec: `repositoryReference.name`, `title`, `targetBranch=activeBranch`,
       `sourceBranch=proposedBranch`, `description`, `commit.message`,
       `mergeSha=status.proposed.hydrated.sha`, `state`.

     Apply `pullRequestApplyOwnedByChangeTransferPolicy(draft, nil, true)`, with error
     `"failed to apply PullRequest %q: %w"`.
  10. Only for a new PR, emit Normal `PullRequestCreatedReason`, action `CreatingPullRequest`, with
      `PullRequestCreatedMessage` (prName). Return the applied PR.
- **B34** Labels:
  - When `spec.pullRequest.labels.expression` is non-empty, the desired labels are
    `r.labelEvaluator.Evaluate(expression, prlabels.ExpressionContext{Status: ctp.Status, Spec: ctp.Spec, PromotionStrategy: ps})`.
    Evaluate runs after B11–B15, so it sees the current commit-status phases.
  - An evaluator error is wrapped as `"failed to evaluate pull request labels expression: %w"`, then by
    the caller as `"failed to evaluate pull request labels: %w"`. No PR is created or updated in that
    reconcile. For example, the Ready message then contains `failed to evaluate pull request labels`
    plus `failed to compile expression`, `failed to evaluate expression`, or
    `expression returned invalid label names` and `must not be empty`, all from [[internal.labels]].
  - With labels managed, `spec.labels` = the desired labels (an empty result clears the labels).
  - Without an expression, an existing PR keeps its current `spec.labels`, so labels added by hand
    survive. A new PR has no labels.
- **B35** `assembleCommitMessageWithTrailers(base, t)`:
  - Return `base` unchanged when `t` is empty.
  - An empty `base` becomes `` "Promote to " + "`" + target + "`" `` (the words `Promote to`, a space, then the
    target branch wrapped in backticks; e.g. target `environment/dev` gives the subject
    `` Promote to `environment/dev` ``) when `target = t[TrailerPullRequestTargetBranch]` is non-empty, else
    `Promote`.
  - Return `base + "\n\n" + t.String()`. The trailers are then the final paragraph, which
    `git.ParseTrailersFromMessage` can parse.
- **B36** `encodeTrailerDescription(s)` returns `json.Marshal(s)` as a string, for example `"a\nb"` with
  quotes and escapes. The error is `"encode commit status description: %w"`. It round-trips with
  `decodeTrailerDescription` ([[internal.controller--changetransferpolicyhistory]]).
- **B37** `removeKnownTrailers(input)` splits on `"\n"` and drops every line that starts with any of the
  constants listed below. It joins the remaining lines with `"\n"` and `strings.TrimSpace`s the result.
  The constants:
  - `TrailerPullRequestID`, `TrailerPullRequestSourceBranch`, `TrailerPullRequestTargetBranch`;
  - `TrailerPullRequestCreationTime`, `TrailerPullRequestMergeTime`, `TrailerPullRequestUrl`;
  - `TrailerCommitStatusActivePrefix`, `TrailerCommitStatusProposedPrefix`;
  - `TrailerShaHydratedActive`, `TrailerShaHydratedProposed`, `TrailerShaDryActive`, `TrailerShaDryProposed`;
  - `TrailerMergeCommitSnapshotMismatch`, `TrailerRestoredFrom`, `TrailerRestoreUnblockedAt`.
- **B38** `getFirstTrailerValue(m, key)` returns `m[key][0]`, or `""` when the key is missing or its
  list is empty.
- **B39** `tooManyPRsError(list)` returns `found more than one open PullRequest: <names joined ", ">`.
  When there are more than 3 PRs, only the first 3 names are listed, followed by ` and <n-3> more`.
- **B40** `pullRequestApplyOwnedByChangeTransferPolicy(pr, override, includeFinalizer)` builds a
  PullRequest apply configuration:
  - name and namespace of `pr`;
  - metadata labels = `pr.Labels`;
  - every owner reference of `pr`, with Controller and BlockOwnerDeletion dereferenced (nil → false);
  - the finalizer list is exactly [CTP finalizer on PR] when `includeFinalizer` is true, otherwise the
    field is omitted;
  - spec: `repositoryReference.name`, `title`, `targetBranch`, `sourceBranch`, `mergeSha`, and `state`
    (the override when non-nil); `description` only when non-empty; `commit.message` only when
    non-empty; `labels` = `pr.Spec.Labels` when non-empty; when the slice is non-nil but empty the
    original assigns `[]string{}` to the apply configuration's `Labels`, but that field is tagged
    `json:"labels,omitempty"`, so it serializes exactly like nil (field omitted). Nil and empty are
    therefore indistinguishable on the wire.

### History object and CTP deletion

- **B42** Upsert history: apply a `ChangeTransferPolicyHistory` with:
  - the history name in `ctp.Namespace`;
  - labels = a copy of `ctp.Labels`, plus `ChangeTransferPolicyLabel = KubeSafeLabel(ctp.Name)`, then
    `utils.StampInstanceIDLabel`;
  - a controller owner reference to the CTP with `BlockOwnerDeletion=true`;
  - spec `repositoryReference.name`, `activeBranch`, and `activePath` only when non-empty.

  The error is `"failed to apply ChangeTransferPolicyHistory %q: %w"`. Because the CTP owns it, the
  history object is garbage-collected with the CTP. This is what happens when an environment is removed
  from the PromotionStrategy.
- **B44** `handleFinalizer(ctx, ctp)` uses the CTP cleanup finalizer:
  - Not deleting: if adding the finalizer changes the CTP, call `r.Update` once, with error
    `"failed to add finalizer: %w"`. Return `false, nil`.
  - Deleting without the finalizer: return `true, nil`.
  - Deleting with the finalizer, cleanup first:
    - delete the history object (NotFound is ignored; other errors are
      `"failed to delete ChangeTransferPolicyHistory %q: %w"`);
    - list the CTP's PRs; for each live PR that still exists and carries the CTP finalizer on PR, apply
      `pullRequestApplyOwnedByChangeTransferPolicy(livePR, nil, false)`.
  - Any cleanup error is returned as `false` with
    `"failed to clean up PullRequest finalizers for deleted ChangeTransferPolicy: %w"`.
  - Then remove the finalizer and call `r.Update`, with error `"failed to remove finalizer: %w"`.
    Return `true` (also together with that error when the Update fails).

### Restore gate (RestoreActiveCommit)

- **B46** `changeTransferPolicyNameForRevert(rc)` returns
  `utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)`, or
  `""` if either value is empty. The RestoreActiveCommits of a policy are the ones listed in
  `ctp.Namespace` (filtered in memory, not by label) whose mapped name equals `ctp.Name` and that are not
  being deleted. The list error is `"failed to list RestoreActiveCommits for ChangeTransferPolicy %q: %w"`.
- **B47** `evaluateRevertGate`:
  - If any RestoreActiveCommit of the policy has `status.restoredFrom != spec.sha`, return
    `revertGate{pendingRevert: rc.Name}` without any git call. The test passes a nil-backed or empty
    EnvironmentOperations here.
  - Otherwise call `LoadHistoryNotes(ctx, activeHydratedSha)`, with error
    `"failed to prefetch history note for active tip %q: %w"`, then
    `state := RestoreBlockState(ctx, activeHydratedSha, activePath)`, with error
    `"failed to read restore gate for active tip %q: %w"`, and return `{isRestoreTip: state.IsRestore,
    unblocked: state.Unblocked, blockedDrySha: state.BlockedDrySha}`.
  - [[internal.git]] decides restore and unblock from the active tip's promotion-history note, or from
    the commit trailers when there is no note. It does not use the status body.
- **B48** `skipPullRequestAfterRevert`:
  - Return true when `gate.pendingRevert != ""`.
  - Return true when `isRestoreTip && !unblocked && blockedDrySha != "" && blockedDrySha == status.proposed.dry.sha`.
  - Return false when it is not a restore tip.
  - Otherwise return `CommitIsAncestor(proposedHydrated, activeHydrated)`, so the PR is skipped when
    proposed is already contained in active. The error is
    `"failed to check whether proposed commit is contained in active branch %q: %w"`.
  - An already-open PR for a later proposed dry SHA is not closed by this check.
- **B49** `restoreActiveCommitSuperseded(activeSha, tip, isAncestor)` returns false when either SHA is
  empty or they are equal. Otherwise it returns `isAncestor`. `commitNotInClone(err)` is true when err
  is non-nil and its text contains `Not a valid object name`, `Not a valid commit name` or `not our ref`.
- **B50** `deleteSupersededRestoreActiveCommits`:
  - Do nothing when the active tip is empty.
  - For each RestoreActiveCommit of the policy with a non-empty `status.activeSha`, call
    `CommitIsAncestor(activeSha, tip)`.
  - If `commitNotInClone(err)`, keep the object.
  - Any other error is `"failed to check whether RestoreActiveCommit %q restore %q is behind active tip %q: %w"`.
  - If the restore is superseded (B49), emit Normal `RestoreSupersededReason`, action `Deleting`, with
    `RestoreSupersededMessage` (name, activeSha, tip), and Delete it. NotFound is ignored; other errors
    are `"failed to delete superseded RestoreActiveCommit %q: %w"`.
- **B51** Adopt a git-written restore:
  - Do nothing if the tip is empty or the policy already has a RestoreActiveCommit.
  - Otherwise call LoadHistoryNotes and RestoreBlockState on the tip (same errors as B47).
  - When `IsRestore && !Unblocked && RestoredFrom != ""`, look up the PromotionStrategy owner exactly as
    in B33 step 4 (`getPromotionStrategy`): any Get error, NotFound included, is returned as is with that
    helper's `"failed to get PromotionStrategy %q in namespace %q: %w"` (Reconcile then adds
    `failed to adopt restore tip as RestoreActiveCommit: `); no controller owner reference → do nothing. When the PS
    was found, Create
    a RestoreActiveCommit with:
    - name `utils.KubeSafeUniqueName(ctp.Name + "-restore-" + restoredFrom)` in `ctp.Namespace`;
    - labels PS (ps.Name), CTP and Environment (KubeSafeLabel, instance-ID stamped);
    - spec `{promotionStrategyRef.name: ps.Name, branch: activeBranch, sha: restoredFrom}`.
  - AlreadyExists counts as success. Other errors are
    `"failed to create RestoreActiveCommit %q for restore tip %q: %w"`.
  - After creating it, emit Normal `RestoreAdoptedReason`, action `Adopting`, with `RestoreAdoptedMessage`
    (name, restoredFrom, tip).

### Auto-merge

- **B53** `mergePullRequests(ctx, ctp, gate)` returns `nil, nil` when any of these hold:
  - any `status.proposed.commitStatuses` phase is not `success`;
  - `*spec.autoMerge` is false;
  - `gate.pendingRevert != ""`;
  - `gate.isRestoreTip && !gate.unblocked`, so a restore blocks auto-merge until unblocked.

  Otherwise it lists the CTP's PRs (namespace and the three labels). The error is
  `"failed to list PullRequests for ChangeTransferPolicy %s and Environment %s: %w"`.
  - More than 1 PR returns `tooManyPRsError`; any count other than 1 returns `nil, nil`.
  - If `status.state != open` or `spec.state != open`, return the PR with no error.
  - If `pr.Spec.MergeSha != ctp.Status.Proposed.Hydrated.Sha`, return the PR with no error and do NOT
    apply `merged` (log only, no event). The checks passed for the current proposed commit, but this PR
    still names another one, e.g. B33 returned early because the proposed and active dry SHAs match
    after the DRY branch was rewound to the live version, or the cached copy predates the B33 refresh.
    Marking it merged would ask the SCM for a merge it refuses, and `spec.state` would stay merged when
    a later dry commit refreshes mergeSha, merging that commit without its own checks. This check runs
    before the empty-ID check.
  - If `status.id == ""`, return the PR and an error. When its Ready condition is False the error is
    `"cannot merge PullRequest without an ID: PullRequest not ready: <reason>: <message>"`, otherwise
    `"cannot merge PullRequest %q without an ID"`.
  - Otherwise apply `pullRequestApplyOwnedByChangeTransferPolicy(pr, &merged, true)`, with error
    `"failed to apply PR %q state to merged: %w"`. Emit Normal `PullRequestMergedReason`, action
    `MergingPullRequest`, with `PullRequestMergedMessage` (name), and return the PR.
  - The PR re-applied here is the one returned by the List, i.e. the informer-cache copy, with its
    labels, owner references, title, description, commit message and mergeSha. The signature MUST stay
    `mergePullRequests(ctx, ctp, gate)`. See Notes about cache staleness.
  - `*spec.autoMerge` is dereferenced without a nil check (the CRD defaults it to `true`).
  - The PullRequest controller then merges on the SCM and deletes the PR. B15 and B30 then carry the
    merged state into `status.pullRequest`.
- **B55** Ours-merge for conflicts:
  - Do nothing when proposed hydrated equals active hydrated and is non-empty.
  - Otherwise call `HasConflict(proposedBranch, activeBranch)`, with error
    `"failed to check for conflicts between branches %q and %q: %w"`.
  - On a conflict, call `MergeWithOursStrategyForPath(proposed, active, activePath)` when activePath is
    set, else `MergeWithOursStrategy(proposed, active)`. The error is
    `"failed to merge branches %q and %q with 'ours' strategy: %w"`.
  - Emit Normal `ResolvedConflictReason`, action `ResolvingConflict`, with `ResolvedConflictMessage`
    (proposed, active), and return true.
  - Unrelated or orphaned histories are handled by [[internal.git]] in the same way, so promotion still
    happens.

### Templates

- **B57** `TemplatePullRequest(prt, data)` renders `prt.Title` and then `prt.Description` with
  `utils.RenderStringTemplate` (Sprig functions such as `trunc` are available). The errors are
  `"failed to render pull request title template: %w"` and
  `"failed to render pull request description template: %w"`. `TemplateCommitMessage` returns `""`
  when `prt.CommitMessage` is empty, otherwise the rendered text. Its error is
  `"failed to render pull request commit message template: %w"`. A missing `PromotionStrategy` key in
  `data` makes `{{ if .PromotionStrategy }}` false.

### Watches

- **B60** `SetupWithManager(ctx, mgr)`:
  - Register field indexes on ChangeTransferPolicy: `ctpProposedHydratedShaIndex`
    (`.status.proposed.hydrated.sha`) and `ctpActiveHydratedShaIndex` (`.status.active.hydrated.sha`),
    each returning the single SHA (also `""`). The error is `"failed to set field index for <field>: %w"`
    with the literal field string. B64 and the webhook server ([[internal.webhookreceiver]]) use them.
  - Read the rate limiter and the max concurrent reconciles with
    `settings.GetRateLimiterDirect[ChangeTransferPolicyConfiguration, ctrl.Request]` and
    `GetMaxConcurrentReconcilesDirect`. The errors are `"failed to get ChangeTransferPolicy rate limiter: %w"`
    and `"failed to get ChangeTransferPolicy max concurrent reconciles: %w"`.
  - Create a `chan event.GenericEvent` with buffer 1024. `r.enqueueFunc(ns, name)` sends a GenericEvent
    for a bare CTP object with that key. When the buffer is full it logs and then blocks.
  - The controller:
    - `For(ChangeTransferPolicy)` with `changeTransferPolicyPredicate()` =
      `predicate.Or(GenerationChangedPredicate, AnnotationChangedPredicate)` (webhooks wake a CTP by
      bumping an annotation);
    - `Watches(CommitStatus, enqueueChangeTransferPoliciesForCommitStatus(mgr.GetClient()))` with
      `commitStatusPhaseChangedPredicate()` (B62, B64). CommitStatuses are not owned by CTPs; they are
      matched by SHA. Waking on the CommitStatus **spec** (which B13 reads), not on its SCM publish,
      means a gate's result reaches the CTP even while the SCM is slow or unavailable: with no manual
      enqueue and no SCM publish, a CommitStatus on the active hydrated SHA moving pending → success →
      failure is reflected in `status.active.commitStatuses` well before the periodic requeue. No other
      controller needs to bump an annotation on the CTP for CommitStatus changes;
    - `Owns(PullRequest)` with `pullRequestUpdateEnqueuesChangeTransferPolicyPredicate()`;
    - `Owns(ChangeTransferPolicyHistory)` on Delete only, so a deleted history object is recreated
      at once;
    - `Watches(RestoreActiveCommit)` mapped by B46 to `{rc.Namespace, ctpName}` (nothing when the name is
      empty). It fires on Create and Delete, and on Update when `status.restoredFrom` or
      `status.blockedDrySha` changed;
    - `WatchesRawSource(source.Channel(ch, &handler.EnqueueRequestForObject{}))`;
    - options `MaxConcurrentReconciles` and `RateLimiter`.
  - The `Complete` error is `"failed to create controller: %w"`.
- **B61** `pullRequestUpdateEnqueuesChangeTransferPolicyPredicate()` is a `predicate.Funcs`:
  - Create and Delete return true. Generic is left at its default.
  - Update returns false when either object is not a `*PullRequest`. Otherwise it returns true when:
    - the generation differs;
    - presence of the CTP finalizer on PR differs (changes to other finalizers are ignored);
    - `status.state` differs;
    - `status.mergedTargetSha` differs (SCMs that do not return the merge commit SHA from a merge, e.g.
      Gitea/Forgejo, leave it empty when the PR is marked merged; the PullRequest controller reads it
      back after the delete, with `status.state` unchanged, and that is what makes the deletion outcome
      final for B15/B30);
    - `status.id` went from `""` to non-empty;
    - the Ready condition's status differs, counting a missing condition as `""` (`readyConditionStatus`);
    - the Ready condition caught up: `!readyConditionCurrent(old) && readyConditionCurrent(new)`, where
      `readyConditionCurrent(pr)` is true when pr has a Ready condition whose `observedGeneration ==
      pr.Generation`. (A CTP reconcile between a PR spec patch and the PR controller's next reconcile
      inherits a "not up to date" Ready; the catch-up usually leaves the status unchanged.)
  - Otherwise Update returns false. That includes url-only changes, creation-time churn, changes to the
    Ready reason, message or lastTransitionTime only, Ready observedGeneration changes while the
    condition is still behind (or was already current), `status.observedGeneration`, and `status.id`
    changes after it was set. This prevents a CTP to PR feedback loop.
- **B62** `commitStatusPhaseChangedPredicate()` is a `predicate.Funcs`:
  - Create: true, except `false` when `e.IsInInitialList` (every CTP is reconciled at start through its
    own informer and reads current CommitStatus state).
  - Update: false when either object is not a `*CommitStatus`. Otherwise true when any of:
    - `(old.spec.phase == success) != (new.spec.phase == success)` (crossing the success boundary:
      pending↔success, failure↔success, success→failure; pending↔failure is NOT passed);
    - `spec.sha` differs;
    - the `promoterv1alpha1.CommitStatusLabel` label value differs.

    Description-only, URL-only and status-only updates return false.
  - Delete: true. Generic: false.
  - Dropped updates (pending↔failure, description/URL edits) leave the copies in CTP status behind
    until the next reconcile; that is accepted.
- **B63** `pullRequestName(ctx, ctp, gitRepo)` returns the PullRequest object name for the CTP:
  - `name = utils.PullRequestName(gitRepo, proposedBranch, activeBranch)` (error
    `"failed to get PullRequest name: %w"`) and `legacyName = utils.LegacyPullRequestName(gitRepo,
    proposedBranch, activeBranch)` (error `"failed to get legacy PullRequest name: %w"`), both from
    [[internal.utils]] (an unsupported GitRepository type is their `unsupported git repository type`
    error).
  - If `r.legacyPullRequestNameOnly != nil && r.legacyPullRequestNameOnly(ctp)`: return `legacyName`
    (no lookups).
  - If `legacyName == name`: return `name`.
  - Get `ctp.Namespace/name`: found → return `name`; a non-NotFound error →
    `"failed to get PullRequest %q: %w"` (name).
  - Get `ctp.Namespace/legacyName`: NotFound → return `name`; other error →
    `"failed to get PullRequest %q: %w"` (legacyName).
  - If that legacy-named PR is not controlled by `ctp` (`metav1.IsControlledBy`; legacy names could
    collide between policies) → return `name`; otherwise return `legacyName`.

  So an open promotion keeps its legacy-named PullRequest until it is gone (otherwise the PullRequest
  controller would adopt the same SCM pull request into a second object and B15/B30/B53 would hit
  `tooManyPRsError`), and a PR under the new name always wins.
- **B64** `enqueueChangeTransferPoliciesForCommitStatus(c)` returns `handler.Funcs` whose Create and
  Delete enqueue `changeTransferPoliciesForShas(ctx, c, cs.Spec.Sha)` and whose Update enqueues
  `changeTransferPoliciesForShas(ctx, c, old.Spec.Sha, new.Spec.Sha)` (policies on the previous SHA
  are woken too: for them the status disappeared, which reads as pending). Non-CommitStatus objects
  are skipped. Each key is added as a `reconcile.Request`.
  `changeTransferPoliciesForShas(ctx, c, shas...)`:
  - skips `""` SHAs entirely (the indexes file every CTP without a recorded SHA under `""`);
  - for each SHA, lists ChangeTransferPolicies across all namespaces with
    `client.MatchingFields{ctpActiveHydratedShaIndex: sha}` and then `ctpProposedHydratedShaIndex`
    (`client.UnsafeDisableDeepCopy` allowed); a List error is logged and that lookup skipped;
  - returns each matching `types.NamespacedName` once (deduplicated), in first-seen order; with no
    match it returns an empty (non-nil or nil) slice.


## Errors

- **E1** All error strings are as in the Behavior rules. Every reconcile error becomes the Ready
  message through B1 and is retried with the controller's rate limiter.
- **E2** `(*TooManyMatchingShaError).Error()` returns
  `there are too many matching SHAs for the '<key>' commit status: ` followed by `ns/name` entries
  joined with `, `. After 2 entries it appends `, and <remaining> more...`, where remaining = total - 2.

## Literals

- **L1** Event actions: `EvaluatingPromotion`, `Promoting`, `CreatingPullRequest`, `MergingPullRequest`,
  `ResolvingConflict`, `WritingPromotionHistoryNote`, `Deleting`, `Adopting`. The reasons and message
  formats are the `constants.*Reason` and `constants.*Message` values named in the rules
  ([[internal.types.constants]]).
- **L2** Description of a missing commit status: `Waiting for status to be reported`.
- **L3** Requeue after an ours-merge: 100ms. The enqueue channel buffer is 1024.

## State and Concurrency

- **S1** `enqueueFunc` is set once in SetupWithManager. It may block when 1024 events are queued.
- **S2** Each CTP uses its own git clone identity (`ns/name`), so it is safe to run concurrently with the
  history controller's clone of the same repository.
- **S3** The PR and CTPH enqueue funcs are optional. Every call site MUST nil-check them, and the same
  holds for `enqueueFunc`.

## Side Effects

- **X1** Git: clone, fetch, notes fetch and push (`SetHistoryNote`), and ours-merge pushes to the
  proposed branch.
- **X2** Kubernetes: SSA of PullRequest and ChangeTransferPolicyHistory; Update of the CTP (finalizer);
  Create and Delete of RestoreActiveCommit; Delete of ChangeTransferPolicyHistory; events.

## Examples

- **EX1** Proposed dry `abc1234…` and active dry `def…`, no gates, autoMerge true, fake GitRepository
  `owner/repo`. The result is PullRequest
  `utils.PullRequestName(gitRepo, "environment/dev-next", "environment/dev")` (B63)
  with the PR labels of a CTP, `spec.mergeSha` = the proposed hydrated tip, and `spec.state` open, then
  merged. After the SCM merge, the PR is deleted. CTP `status.pullRequest.state` becomes `merged`, a
  note on the merge commit holds `Pull-request-id`, the hydrated-proposed SHA and the merge
  time, and `ChangeTransferPolicyHistory.status.history[0]` describes it.
- **EX2** A PR closed without merging gets no note, but its finalizer is still released once the CTP
  status shows `closed`.
- **EX3** `assembleCommitMessageWithTrailers("", trailers{TrailerPullRequestID:"7"})` returns
  `"Promote\n\nPull-request-id: 7\n"` (`TrailerPullRequestID` is `Pull-request-id`).

## Freedom

- Log messages, the internal helper names not listed in the API, and how the list helpers are
  structured are all free.
- Whether `enqueuePullRequestsForCTP` logs or ignores List errors is free.

## Notes

- The shipped default PR template (title ``Promote <short dry> to `<branch>` ``, and a description
  with optional sections) comes from the ControllerConfiguration that tests load. It is not part of
  this unit.
- Original behaviour: `mergePullRequests` (B53) re-applies the PR object from the cached List. When the
  informer cache has not yet seen the B33 apply made earlier in the same reconcile, that apply sends
  the older spec (commit message/trailers, mergeSha) back with ForceOwnership; when that stale copy's
  mergeSha is not the current proposed hydrated SHA, B53 now declines to merge it in that reconcile.
  Tests do not observe the stale re-apply. A rewrite MAY prefer the object returned by B33 when its name matches, as long as the
  `mergePullRequests(ctx, ctp, gate)` signature is unchanged (e.g. by keeping the applied PR in a
  local and checking it inside Reconcile before the call).
- Original behaviour: `r.Recorder` is used without a nil check. Tests construct the reconciler with
  a nil Recorder only for B33's early-return path (step 5), which emits nothing. A nil-safe wrapper is
  allowed.
- Held-out test helpers used by other units' tests. They are defined in
  `internal/controller/changetransferpolicy_controller_test.go` (held out with this unit) and called
  by `suite_test.go` and the tests of the ArgoCD, DependentsSuccessful, Git, Timed and WebRequest
  commit-status, PullRequest, PromotionStrategy and RestoreActiveCommit units. A rewriter of this unit
  who wants to compile or vet the package before verification must provide stand-ins with exactly
  these signatures (imports: `v1 "k8s.io/api/core/v1"`, gomega dot-import):
  ```go
  // Asserts found is true via g (no-op when the suite runs with faults injected: faultsInjected).
  func expectEventEmitted(g Gomega, found bool)
  // Reports whether eventList has an event with InvolvedObject.Name == involvedName and Reason == reason.
  func hasEventWithReason(eventList v1.EventList, involvedName, reason string) bool
  // Same, and the event message contains messageSubstring ("" matches any message).
  func hasEventWithReasonAndMessage(eventList v1.EventList, involvedName, reason, messageSubstring string) bool
  // Builds (does not create) a GitRepository, Secret, ScmProvider, CommitStatus and CTP all named
  // <name>-<random> in namespace (repo seeded on the test SCM server). Returns the generated name first.
  func changeTransferPolicyResources(ctx context.Context, name, namespace string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.CommitStatus, *promoterv1alpha1.ChangeTransferPolicy)
  // Best-effort: deletes every RestoreActiveCommit in namespace whose changeTransferPolicyNameForRevert == ctpName.
  func deleteRestoreActiveCommitsForPolicy(ctx context.Context, ctpName, namespace string)
  // Fetches git.PromoterHistoryNotesRef into the clone at gitPath and returns the JSON note on sha.
  func fetchPromotionHistoryNote(ctx context.Context, gitPath, sha string) (map[string][]string, error)

  const healthCheckCSKey = "health-check" // also used by promotionstrategy_controller_test.go
  ```
- `legacyPullRequestNameOnly` is a test hook: `suite_test.go` builds the suite's reconciler with
  `legacyPullRequestNameOnly: func(ctp) bool { _, ok := legacyPullRequestNamePolicies.Load(ctp.UID); return ok }`,
  and the rollback-recovery spec stores a policy UID there to make it name its PullRequest the pre-0.52
  way. Observed with the fake SCM: the policy then creates a legacy-named second PullRequest that
  adopts the same SCM pull request, and Ready becomes False with `found more than one open PullRequest`
  (B39). After the SCM pull request is closed both PRs are deleted and held only by the CTP finalizer on
  PR. Clearing the finalizers of the new-name PR lets the CTP release the legacy one (B30) and open a
  fresh legacy-named PR for a new SCM pull request (Ready True); clearing the legacy one instead leaves
  the policy stuck (it opens a new legacy-named PR while the other is still deleting). These follow from
  B15, B30, B33 and B63; there is no special recovery code. See `docs/upgrading.md` (0.52, "Rolling back").
- Accepted risk of B64: a CTP records a new hydrated SHA only when the reconcile that discovers it ends,
  so a CommitStatus change for that SHA made during that reconcile maps to no policy, and the policy
  keeps the phase it read until its next reconcile (at most one requeue interval).
- The CTPH unit tests in `changetransferpolicy_controller_test.go` call `buildHistoryEntry`,
  `calculateHistory`, `decodeTrailerDescription`, `getCommitStatusKeysFromTrailers` and
  `populate*CommitStatuses`. Those functions are specified in
  [[internal.controller--changetransferpolicyhistory]].
