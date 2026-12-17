---
specmd: 1
id: internal.controller--changetransferpolicyhistory
title: ChangeTransferPolicyHistory controller (promotion history rebuilt from git notes and trailers)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/changetransferpolicyhistory_controller.go
generated: []
tests:
  - internal/controller/changetransferpolicyhistory_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.git
  - internal.gitauth
  - internal.settings
  - internal.utils
  - internal.types.constants
  - internal.controller--core
  - internal.controller--changetransferpolicy
---

## Purpose

A `ChangeTransferPolicyHistory` (CTPH) is created by the ChangeTransferPolicy controller, one per
CTP, through Server-Side Apply ([[internal.controller--changetransferpolicy]], rule B42). The CTP owns
it, and it is named `utils.GetChangeTransferPolicyHistoryName(ctp.Name)`. Its spec holds
`repositoryReference`, `activeBranch` and `activePath`. This controller rebuilds `status.history`, the
newest-first list of recent promotions of the active branch, from git alone:

- the first-parent rev-list of the clone's remote-tracking ref of `<activeBranch>` (`refs/remotes/origin/<activeBranch>`);
- for each commit, the promotion-history git note (`git.PromoterHistoryNotesRef`, a JSON map of
  trailer key to values), or the commit message trailers when there is no note.

Because every entry comes from git, history survives the CTP's own object being recreated.

## Concepts

- **trailers**: `map[string][]string` (key → values), from `GetHistoryNote(sha)` or `GetTrailers(sha)`
  ([[internal.git]]).
- **history trailers of a sha**: the note's trailers when the note has at least one entry. Otherwise the
  commit message trailers. A note read error is only logged and falls back to the message.
- **active snapshot**: the trailers of a later commit whose `TrailerShaHydratedActive` value names an
  earlier commit X. Its `TrailerCommitStatusActivePrefix…` entries record the active commit statuses
  that were observed on X while X was active.
- **status key extraction**: for trailer keys that start with a prefix, the commit status key is the
  remainder minus its last `-`-separated segment. For example `<activePrefix>argocd-health-phase`
  gives `argocd-health`.

## API

```go
package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// CTPHEnqueueFunc enqueues a ChangeTransferPolicyHistory reconcile without modifying the object.
type CTPHEnqueueFunc func(namespace, name string)

type ChangeTransferPolicyHistoryReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	enqueueFunc CTPHEnqueueFunc // set by SetupWithManager
}

func (r *ChangeTransferPolicyHistoryReconciler) GetEnqueueFunc() CTPHEnqueueFunc
func (r *ChangeTransferPolicyHistoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)
func (r *ChangeTransferPolicyHistoryReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

func (r *ChangeTransferPolicyHistoryReconciler) mapRestoreActiveCommitToChangeTransferPolicyHistories(ctx context.Context, obj client.Object) []reconcile.Request

func restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate() predicate.Funcs
func ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate() predicate.Funcs
func shouldSkipHistoryRecalculation(history []promoterv1alpha1.History, activeSha string) bool

func calculateHistory(ctx context.Context, activeBranch, activePath string, gitOperations *git.EnvironmentOperations) ([]promoterv1alpha1.History, error)
func buildHistoryEntry(ctx context.Context, sha, activePath string, activeSnapshot map[string][]string, gitOperations *git.EnvironmentOperations) (promoterv1alpha1.History, error)

func decodeTrailerDescription(ctx context.Context, encoded string) string
func getCommitStatusKeysFromTrailers(ctx context.Context, trailers map[string][]string) (activeKeys []string, proposedKeys []string)
func populateProposedCommitStatuses(ctx context.Context, h *promoterv1alpha1.History, activeTrailers map[string][]string)
func populateActiveCommitStatuses(ctx context.Context, h *promoterv1alpha1.History, sha string, activeSnapshot map[string][]string)
```

RBAC markers (verbatim):

```
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
```

## Behavior

### Reconcile

- **B1** Defer `utils.HandleReconciliationResult(ctx, start, &ctph, r.Client, r.Recorder,
  constants.ChangeTransferPolicyHistoryControllerFieldOwner, &result, &err, &previousReady)`. It is the
  only way status is written.
- **B2** Get the CTPH. On NotFound, return `{}`, nil. Any other error is
  `"failed to get ChangeTransferPolicyHistory: %w"`.
- **B3** Set `previousReady = utils.RemoveReadyCondition(&ctph)`, then call
  `ensureControllerInstanceIDStable` ([[internal.controller--core]]) and return its error unchanged.
- **B4** Get `requeue = settings.GetRequeueDuration[ChangeTransferPolicyHistoryConfiguration]`, with
  error `"failed to get global promotion configuration: %w"`. Then resolve git exactly as the CTP
  controller does:
  - `GetScmProviderAndSecretFromRepositoryReference`, with error
    `"failed to get ScmProvider and secret for repo %q: %w"`;
  - `gitauth.CreateGitOperationsProvider`, with error
    `"failed to create git auth provider for ScmProvider %q: %w"`;
  - `GetGitRepositoryFromObjectKey`, with error `"failed to get GitRepository: %w"`;
  - `git.NewEnvironmentOperations(gitRepo, provider, ctph.Namespace+"/"+ctph.Name)`. This is a separate
    clone identity from the CTP's;
  - `CloneRepo`, with error `"failed to clone repo %q: %w"`;
  - `SnapshotRemoteRefs(ctx, activeBranch)`. On failure, log only.
- **B5** Set `lastSeen = status.history[0].active.hydrated.sha` when history exists, else `""`. Call
  `activeSha := GetBranchSha(ctx, activeBranch, lastSeen)`, with error
  `"failed to get SHA for active branch %q: %w"`.
- **B6** If `shouldSkipHistoryRecalculation(status.history, activeSha)` is true:
  - call `PromotionHistoryNotesMatchSnapshot(ctx)`, with error
    `"failed to compare promotion-history notes ref: %w"`;
  - if it returns true, return `RequeueAfter: requeue` and keep the history unchanged;
  - otherwise fall through and rebuild.
- **B7** Set `status.history = calculateHistory(ctx, activeBranch, activePath, gitOps)`, with error
  `"failed to calculate history for active branch %q: %w"`, and return `RequeueAfter: requeue`.
- **B8** `shouldSkipHistoryRecalculation(history, activeSha)` is true only when all of these hold:
  - `activeSha != ""`;
  - `len(history) > 0`;
  - `history[0].PullRequest != nil` with a non-empty `ID`;
  - `history[0].PullRequest.MergedTargetSha == activeSha`;
  - `history[0].Active.Hydrated.Sha == activeSha`.

### History computation

- **B10** `calculateHistory`:
  1. `FetchNotes`, with error `"failed to fetch git notes: %w"`.
  2. `shas := GetRevListFirstParent(ctx, git.TrackingRef(activeBranch), promoterv1alpha1.MaxPromotionHistory)`,
     newest first (`git.TrackingRef` gives the full name `refs/remotes/origin/<activeBranch>`, so a tag
     named `origin/<activeBranch>` cannot shadow the branch; [[internal.git]]), with error `"failed to get rev-list commit history for active branch %q: %w"`.
  3. Prefetch:
     - `LoadCommitAndMetadataBlobs(ctx, activePath, shas...)`, with error
       `"failed to prefetch history commit objects: %w"`;
     - `LoadHistoryNotes(ctx, shas...)`, with error `"failed to prefetch history notes: %w"`;
     - the commits named by each sha's `GetTrailers` value of `TrailerShaHydratedProposed` (errors
       skipped), with `LoadCommits` when there are any, with error
       `"failed to prefetch proposed history commit objects: %w"`. This prefetch deliberately reads
       the **commit-message** trailers (`gitOps.GetTrailers`), not the promotion-history note that
       B11 reads; keep it that way (a note-derived list could name commits `LoadCommits` cannot fetch,
       turning a warm-up into a reconcile error). Missing prefetches only cost on-demand reads later.
  4. Build the snapshot index. Walk `shas` newest first and take the history trailers of each sha
     (failures are skipped). Skip any whose `TrailerRestoredFrom` is non-empty, because a restore note
     is a copied snapshot. Skip any whose `TrailerShaHydratedActive` is empty. Otherwise store the
     trailers under that named sha, unless the sha already has an entry: the **newest** snapshot wins.
  5. For each sha in order, `buildHistoryEntry(ctx, sha, activePath, index[sha], gitOps)`. An entry error
     is logged and that sha is skipped. The returned slice is non-nil and keeps rev-list order.
- **B11** `buildHistoryEntry(ctx, sha, activePath, activeSnapshot, gitOps)`:
  - `t` = the history trailers of sha. If the fallback `GetTrailers` fails, return the error
    `"failed to get trailers for SHA %q: %w"`.
  - Start the entry with an empty Proposed, an empty Active, and `PullRequest: &PullRequestCommonStatus{}`.
  - Active metadata: `Active.Hydrated = GetShaMetadataFromGit(sha)` (errors logged, zero value kept),
    with `Body = removeKnownTrailers(Body)`, so hydrated bodies never show trailers.
    `Active.Dry = GetShaMetadataFromFile(sha, activePath)` (errors logged).
  - Proposed metadata: when `TrailerShaHydratedProposed` is non-empty,
    `Proposed.Hydrated = GetShaMetadataFromGit(that sha)` (errors logged). The body is not filtered.
  - Pull request:
    - `ID` = `TrailerPullRequestID`;
    - `Url` = `TrailerPullRequestUrl`, but only when it starts with `http://` or `https://`;
    - `PRCreationTime` from `TrailerPullRequestCreationTime`, parsed as RFC3339 (parse errors are
      ignored);
    - `PRMergeTime` from `TrailerPullRequestMergeTime`, parsed the same way.
  - `populateProposedCommitStatuses(ctx, &entry, t)` and
    `populateActiveCommitStatuses(ctx, &entry, sha, activeSnapshot)`.
  - `MergeCommitSnapshotMismatch` = (`TrailerMergeCommitSnapshotMismatch` == `"true"`).
  - `RestoredFrom` = `TrailerRestoredFrom`.
  - `RestoreUnblockedAt` = a pointer to the RFC3339-parsed `TrailerRestoreUnblockedAt`, or nil when it is
    absent or does not parse.
  - Finally `PullRequest.MergedTargetSha = sha`. The note lives on the merged target commit itself.
- **B12** `populateProposedCommitStatuses(ctx, h, t)` sets `h.Proposed.CommitStatuses` to a new
  non-nil slice, with one entry per proposed key from `getCommitStatusKeysFromTrailers(t)` (`Key` = that
  key, in the order the keys were returned):
  - `Phase` = `<proposedPrefix><key>-phase`;
  - `Url` = `<proposedPrefix><key>-url`, or `""` when it is non-empty but not http(s), which is logged
    as an error;
  - `Description` = `decodeTrailerDescription(<proposedPrefix><key>-description)`.
- **B13** `populateActiveCommitStatuses(ctx, h, sha, snapshot)` first sets `h.Active.CommitStatuses` to
  an empty non-nil slice.
  - If `getFirstTrailerValue(snapshot, TrailerShaHydratedActive) != sha`, it stops there. That covers a
    nil snapshot and a snapshot taken against another commit. The current active tip therefore has no
    active statuses.
  - Otherwise it adds one entry per active key, built from `<activePrefix><key>-phase`, `-url` and
    `-description` with the same URL and decoding rules as B12.
- **B14** `getCommitStatusKeysFromTrailers(ctx, t)` returns the active keys (`TrailerCommitStatusActivePrefix`)
  and the proposed keys (`TrailerCommitStatusProposedPrefix`), each extracted as in **status key
  extraction**:
  - a remainder that is empty or has no `-` is skipped; a remainder that starts with `-` (e.g. just
    `-phase`) is NOT skipped and yields the empty key `""` (original behaviour, see Notes);
  - the keys are de-duplicated;
  - the order is unspecified because it follows map iteration;
  - each result is non-nil, possibly empty.
- **B15** `decodeTrailerDescription(ctx, s)` returns `""` for an empty `s`. Otherwise it
  `json.Unmarshal`s `s` into a string. On failure it logs an error and returns `""`, so for example
  `not-json` gives `""`.

### Watches

- **B20** `SetupWithManager(ctx, mgr)`:
  - Read the rate limiter and max concurrent reconciles with the Direct getters for
    `ChangeTransferPolicyHistoryConfiguration`. The errors are
    `"failed to get ChangeTransferPolicyHistory rate limiter: %w"` and
    `"failed to get ChangeTransferPolicyHistory max concurrent reconciles: %w"`.
  - Create a GenericEvent channel with buffer 1024. `r.enqueueFunc(ns, name)` sends a bare CTPH with
    that key; when the buffer is full it logs and then blocks.
  - The controller:
    - `For(ChangeTransferPolicyHistory)` with `Or(GenerationChanged, AnnotationChanged)`;
    - `Watches(ChangeTransferPolicy)`, mapping a CTP to `{ns, GetChangeTransferPolicyHistoryName(ctp.Name)}`,
      with `ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate()`;
    - `Watches(RestoreActiveCommit)` with `mapRestoreActiveCommitToChangeTransferPolicyHistories` and
      `restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate()`;
    - `WatchesRawSource(source.Channel(ch, &handler.EnqueueRequestForObject{}))`;
    - options `MaxConcurrentReconciles` and `RateLimiter`.
  - The `Complete` error is `"failed to create controller: %w"`.
- **B21** `ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate()`:
  - Create, Delete and Generic return false.
  - Update returns false when either object is not a `*ChangeTransferPolicy`.
  - Update returns true when `status.active.hydrated.sha` differs.
  - Otherwise it returns true when the `status.pullRequest` values differ. Nil equals only nil; two
    non-nil values are equal when `ID`, `State` and `MergedTargetSha` are all equal.
  - Proposed-side changes, commit-status changes and other status churn return false.
- **B22** `restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate()`:
  - Create returns false, Delete returns true, and Generic returns false.
  - Update returns true only when both objects are `*RestoreActiveCommit` and `status.restoredFrom`
    differs. Any other type returns false.
- **B23** `mapRestoreActiveCommitToChangeTransferPolicyHistories(ctx, obj)`:
  - It returns nil for a non-`*RestoreActiveCommit`, and nil when
    `changeTransferPolicyNameForRevert(rc)` returns `""` (the PromotionStrategy ref or the branch is
    empty).
  - Otherwise it returns `[{Namespace: rc.Namespace, Name: GetChangeTransferPolicyHistoryName(ctpName)}]`.
  - It reads no fields of the reconciler, so a zero-value reconciler works.

## Literals

- **L1** The channel buffer is 1024. Valid URL prefixes are `http://` and `https://`. The trailer
  suffixes are `-phase`, `-url` and `-description`.

## State and Concurrency

- **S1** `enqueueFunc` exists only after SetupWithManager. The CTP controller receives it in its
  `EnqueueCTPH` field and calls it after writing a promotion-history note.
- **S2** The per-CTPH clone identity keeps git operations independent of the CTP controller's clone of
  the same repository.

## Side Effects

- **X1** Git: clone, fetch of the active branch and notes, and object prefetches. The controller never
  writes to git.
- **X2** Kubernetes: status SSA of the CTPH only, done by HandleReconciliationResult.

## Examples

- **EX1** Commit A (note `{Pull-request-id:[77], <proposedPrefix>gate-phase:[success]}`) is followed by
  commit B with this note:

  ```
  {Pull-request-id: [78],
   Sha-hydrated-active: [A],
   <activePrefix>flux-health-phase: [failure],
   <activePrefix>flux-health-description: ["\"Flux failed\""],
   <proposedPrefix>gate-phase: [success]}
  ```

  `calculateHistory` returns `[B, A]`:
  - B has no active statuses, because nothing has snapshotted B yet. Its proposed statuses are `[gate]`.
  - A has active statuses `[{flux-health, failure, "", "Flux failed"}]` and proposed statuses `[gate]`.
- **EX2** A restore commit R, whose note has `Promoter-restored-from` and copies a snapshot naming A,
  does not replace A's active statuses. R itself gets `RestoredFrom` set and empty active statuses.
- **EX3** A commit with no note but message trailers `Pull-request-id: 77` and
  `Pull-request-url: https://example.com/pr/77` gives an entry with ID `77` and that URL. When a note
  `{"Pull-request-id":["88"],...}` is added, the note wins.

## Freedom

- Log text, the names of the unlisted helpers (`historyTrailers`, `populateActiveMetadata`,
  `populateProposedMetadata`, `populatePullRequestMetadata`, `activeSnapshotsByHydratedSha`,
  `pullRequestCommonStatusesEqual`, `mapCTPToChangeTransferPolicyHistories`), and the order of keys
  within one commit's statuses are all free.

## Notes

- Most unit tests of these functions are in `changetransferpolicy_controller_test.go` (owned by
  [[internal.controller--changetransferpolicy]]). They call `buildHistoryEntry` with a nil snapshot or
  an explicit snapshot map, `calculateHistory(ctx, branch, "", gitOps)`, and the `populate*`, decode
  and key helpers directly.
- `getFirstTrailerValue`, `removeKnownTrailers`, `encodeTrailerDescription` and
  `changeTransferPolicyNameForRevert` are declared by the CTP unit.
- Original behaviour: B14 returns an empty key for a trailer whose remainder is `-<suffix>` (e.g.
  `<activePrefix>-phase`). The resulting history commit status has `Key: ""`, which the CRD's
  `MinLength=1` on the key would reject when the status is applied. The promoter never writes such a
  trailer itself, so this only matters for hand-written trailers.
