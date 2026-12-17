---
specmd: 1
id: internal.controller--pullrequest
title: PullRequest controller (sync a PullRequest resource with the SCM)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/pullrequest_controller.go
generated: []
tests:
  - internal/controller/pullrequest_controller_test.go
  - internal/controller/pullrequest_controller_constraints_test.go
  - internal/controller/pullrequest_labels_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.scms.fake
  - internal.scms.github
  - internal.scms.gitlab
  - internal.scms.gitea
  - internal.scms.forgejo
  - internal.scms.bitbucket_cloud
  - internal.scms.bitbucket_datacenter
  - internal.scms.azuredevops
  - internal.git
  - internal.labels
  - internal.settings
  - internal.utils
  - internal.types.constants
  - internal.controller--core
---

## Purpose

A `PullRequest` resource is the promoter's handle on one pull request in an SCM. It is normally
created, updated (title, description, labels, mergeSha, commit message) and asked to merge or close by
the ChangeTransferPolicy controller ([[internal.controller--changetransferpolicy]]). This controller
makes the SCM match the resource: it opens the PR, pushes title/description and label changes, merges
it when `spec.state` is `merged`, detects external merges/closes, and — via a finalizer — makes sure
every deletion closes the SCM PR or records its final outcome (`status.state`, `status.mergedTargetSha`)
before the object goes away. It also exposes an enqueue function so other controllers can wake it
without modifying the object.

## Concepts

- **Terminating**: `metadata.deletionTimestamp` is set.
- **Terminal**: `spec.state == closed`, or `status.state` ∈ {`merged`, `closed`, `merged-or-closed`}.
  (`unknown` is NOT terminal; `merged` is terminal with or without `mergedTargetSha`.)
- **Finalized** (only meaningful when Terminating): `status.id == ""`, or `status.state` ∈ {`closed`,
  `unknown`}, or (`status.state == merged` and `status.mergedTargetSha != ""`). `merged-or-closed`,
  `open` and merged-without-sha are not finalized. `pullRequestStatusIsFinalized` looks only at
  `status` and does NOT check the deletion timestamp; callers combine it with Terminating.
- **Released**: Terminating and the promoter finalizer `promoterv1alpha1.PullRequestFinalizer`
  (`pullrequest.promoter.argoproj.io/finalizer`) is absent.
- **SCM-synced digest**: hex-encoded SHA-256 of `spec.title + "\x00" + spec.description`; stored in
  `status.scmSyncedSpecDigest` only after a successful SCM Create or Update. "Title/description
  synced" means the stored digest is non-empty and equals the digest of the current spec.
- **Lanes**: Terminating lane may call SCM `Get` then `Close`. Non-terminating lane may call
  `FindOpen` then one of `Create`, `Update`, `Merge` (plus label add/remove and `GetUrl`).
- PullRequest states (`promoterv1alpha1.PullRequestState`): `open`, `closed`, `merged`,
  `merged-or-closed`, `unknown`.

## API

```go
package controller

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// PREnqueueFunc enqueues a PullRequest reconcile request without modifying the object.
// The ChangeTransferPolicy controller receives it as its EnqueuePR field.
type PREnqueueFunc func(namespace, name string)

// PullRequestReconciler reconciles a PullRequest object.
// Constructed by cmd/ and suite_test.go with exactly these exported fields.
type PullRequestReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	enqueueFunc PREnqueueFunc // set by SetupWithManager (B30)
}

// GetEnqueueFunc returns the enqueue function created by SetupWithManager (nil before it ran).
func (r *PullRequestReconciler) GetEnqueueFunc() PREnqueueFunc

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch;delete;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch

// Reconcile syncs PullRequest state with SCM state (B1–B26).
func (r *PullRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller and creates the enqueue function (B29–B30).
func (r *PullRequestReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// releaseFinalizer removes PullRequestFinalizer with one Update (no-op when absent).
// MUST exist with this name and MUST NOT assign any pr.Status field (B33).
func (r *PullRequestReconciler) releaseFinalizer(ctx context.Context, pr *promoterv1alpha1.PullRequest) error

// Pure helpers used directly by the tests:

// pullRequestIsTerminating reports whether the deletion timestamp is set.
func pullRequestIsTerminating(pr *promoterv1alpha1.PullRequest) bool
// pullRequestStatusIsTerminal implements "Terminal" (Concepts).
func pullRequestStatusIsTerminal(pr *promoterv1alpha1.PullRequest) bool
// pullRequestStatusIsFinalized implements "Finalized" (Concepts).
func pullRequestStatusIsFinalized(pr *promoterv1alpha1.PullRequest) bool
// pullRequestImmediatelySyncedSpecDigest returns the SCM-synced digest of pr.Spec (Concepts).
func pullRequestImmediatelySyncedSpecDigest(pr *promoterv1alpha1.PullRequest) string
// pullRequestSCMRelevantSpecSynced: status digest non-empty and equal to the current spec digest.
func pullRequestSCMRelevantSpecSynced(pr *promoterv1alpha1.PullRequest) bool
// shouldSkipSCMSync implements B12.
func shouldSkipSCMSync(pr *promoterv1alpha1.PullRequest) bool
// pullRequestStatusTransitionPredicate implements B29(c).
func pullRequestStatusTransitionPredicate() predicate.Predicate
// pullRequestDeletionFinalizerLengthChangedPredicate implements B29(b).
func pullRequestDeletionFinalizerLengthChangedPredicate() predicate.Predicate
// pullRequestWasHealthy: previousReady == nil || previousReady.Status == True (gates failure events).
func pullRequestWasHealthy(previousReady *metav1.Condition) bool
// pullRequestDeletionBlockedByMissingDependency builds the E3 error.
func pullRequestDeletionBlockedByMissingDependency(err error) error

// getPullRequestProvider builds the SCM provider for pr (B27).
func (r *PullRequestReconciler) getPullRequestProvider(ctx context.Context, pr promoterv1alpha1.PullRequest) (scms.PullRequestProvider, error)

// trailers is a set of git commit trailers (key -> value). Used by the ChangeTransferPolicy
// controller and its tests (assembleCommitMessageWithTrailers).
type trailers map[string]string

// String renders one "<key>: <value>\n" line per entry, keys sorted ascending (byte order).
// An empty map renders "".
func (t trailers) String() string
```

## Behavior

### Reconcile skeleton

- **B1** Status pattern: capture start time; `defer utils.HandleReconciliationResult(ctx, startTime,
  &pr, r.Client, r.Recorder, constants.PullRequestControllerFieldOwner, &result, &err,
  &previousReady)` ([[internal.utils]]). Reconcile never writes status itself; it only edits
  `pr.Status` in memory. On a nil error the handler sets Ready=True (`ReconciliationSuccess`,
  observedGeneration = generation); on error Ready=False, reason `ReconciliationError`, message
  `Reconciliation failed: <err>`. Errors MUST NOT be wrapped redundantly: a merge failure yields
  exactly one `failed to merge pull request: ` prefix before the provider's error.
- **B2** Get the PullRequest; NotFound → `ctrl.Result{}`, nil. Other errors → `failed to get
  PullRequest: %w`.
- **B3** `previousReady = utils.RemoveReadyCondition(&pr)`; then `ensureControllerInstanceIDStable(ctx,
  r.SettingsMgr)` (error returned).

### Terminating lane (deletionTimestamp set)

- **B4** Released (promoter finalizer absent) → return `ctrl.Result{}`, nil. No SCM calls at all,
  however many reconciles arrive (another controller's finalizer may keep the object around).
- **B5** Finalized → `releaseFinalizer` (single `r.Update`; the `failed to remove finalizer: %w` wrap
  is added inside `releaseFinalizer` and Reconcile returns that error unchanged),
  then call `utils.RemoveReadyCondition(&pr)` again (the Update response may have restored a stale
  persisted Ready condition), return `ctrl.Result{}` and the release error. No SCM call.
- **B6** Otherwise build the provider (B27) and call `provider.Get(ctx, pr)` (error →
  `failed to get pull request: %w`). Then, persisting only `pr.Status` via the deferred handler and
  returning `ctrl.Result{}` (no RequeueAfter — the Finalized-transition predicate requeues):
  1. `!details.Found` → `status.state = unknown`, nil.
  2. SCM `closed`: if `status.state == merged` → error `pull request %q was merged, but the SCM
     reports it closed` (status.id); else `status.state = closed`, nil.
  3. SCM `open`: if `status.state == merged` → error `pull request %q was merged, but the SCM still
     reports it open, waiting for the SCM to complete the merge` (async merge, e.g. Azure DevOps;
     the PR MUST NOT be closed — standard error backoff retries Get until it reports merged); else if
     `status.state == merged-or-closed` (FindOpen missed a PR that Get finds open: one of the two SCM
     reads is wrong, and closing it would let the owner open a replacement that FindOpen misses the
     same way, a create/close loop) → error `pull request %q is open on the SCM, but the open pull
     request lookup did not find it; refusing to close it, since that would start a create/close loop.
     This is a bug in the SCM provider or the promoter: please report it. To clear it, close the pull
     request on the SCM` (status.id; the text is one line with single spaces), the PR MUST NOT be
     closed and the finalizer stays (Ready=False, `ReconciliationError`; standard error backoff
     retries); else call `provider.Close(ctx, pr)` (error → `failed to close pull request: %w`), set
     `status.state = closed`, emit `Normal` event reason `constants.PullRequestClosedReason`, action
     `ClosingPullRequest`, message `fmt.Sprintf(constants.PullRequestClosedMessage, pr.Name)`; nil.
  4. SCM `merged`: `status.state = merged`, `status.mergedTargetSha = details.MergedTargetSHA`; if
     that is empty → error `merged pull request %q missing mergedTargetSha after Get`; else nil.
  5. Any other state → error `terminating Get returned unexpected pull request state %q for id %q`.
  The closed/merged/unknown status is therefore persisted while the promoter finalizer is still held;
  the finalizer is released by the **next** reconcile (B5). Tests watch for the intermediate state
  `status.state=closed` with the finalizer present.

### Non-terminating lane

- **B7** Ensure the finalizer: if absent, add it with a single `r.Update` (error `failed to add
  finalizer: %w`, wrapped inside the helper and returned unchanged by Reconcile; no Get-retry loop).
  Then, on success, call `utils.RemoveReadyCondition(&pr)` again **unconditionally** (also when the
  finalizer was already present and no Update happened), discarding its return value so the original
  `previousReady` is kept.
- **B8** Terminal → `r.Delete(ctx, &pr)` (NotFound ignored; other errors `failed to delete
  PullRequest: %w`), return `ctrl.Result{}`, nil. No SCM call. Deletion then enters the
  terminating lane, which resolves the final SCM outcome. In particular `spec.state=closed` is never
  closed on the SCM from this lane; the close happens in B6.3.
- **B9** Work-avoidance: if `shouldSkipSCMSync(&pr)` (B12) → return the periodic requeue result (B26)
  with no SCM call at all (not even FindOpen or GetUrl). Status is still persisted (Ready=True,
  observedGeneration = new generation).
- **B10** Build the provider (B27) and call `provider.FindOpen(ctx, pr)` (error `failed to check for
  open PR: %w`).
- **B11** FindOpen not found:
  - `status.id == ""` → **create**: `provider.Create(ctx, spec.title, spec.sourceBranch,
    spec.targetBranch, spec.description, pr)`. On error: if `pullRequestWasHealthy(previousReady)`
    emit `Warning` event reason `constants.PullRequestCreateFailedReason`, action
    `CreatingPullRequest`, message `fmt.Sprintf(constants.PullRequestCreateFailedMessage, pr.Name,
    err)`; return error `failed to create pull request: <provider error>`. On success set
    `status.state = open`, `status.prCreationTime = now`, `status.id = <id>`, `status.url =
    provider.GetUrl(...)` (error `failed to get pull request URL: %w`), `status.scmSyncedSpecDigest =
    digest(spec)`; return the periodic requeue result.
  - `status.id != ""` → emit `Warning` event reason
    `constants.PullRequestExternallyMergedOrClosedReason`, action `SyncingPullRequestState`, message
    `fmt.Sprintf(constants.PullRequestExternallyMergedOrClosedMessage, pr.Name, status.id)`; set
    `status.state = merged-or-closed` (Terminal → B8 next → terminating lane `Get` recovers merged +
    sha, closed, or unknown; if `Get` finds it open, B6.3 reports an error and never closes it);
    return the periodic requeue result. The open lane never calls Get.
- **B13** FindOpen found: set `status.id = result.ID`, `status.state = open`, `status.prCreationTime =
  result.CreationTime`; if `result.LabelsReported` set `status.appliedLabels =
  labels.ObservedManaged(spec.labels, status.appliedLabels, result.SCMLabels)` ([[internal.labels]]);
  set `status.url = provider.GetUrl(ctx, pr)` (error `failed to get pull request URL: %w`).
- **B14** If `spec.state == merged` → **merge**:
  1. `spec.commit.message = git.AddTrailerToCommitMessage(ctx, spec.commit.message,
     constants.TrailerPullRequestMergeTime, now.Format(time.RFC3339))` (in memory only; error
     `failed to add trailer to commit message: %w`).
  2. `result, err := provider.Merge(ctx, pr)`. On error: if `pullRequestWasHealthy(previousReady)`
     emit `Warning` event reason `constants.PullRequestMergeFailedReason`, action
     `MergingPullRequest`, message `fmt.Sprintf(constants.PullRequestMergeFailedMessage, pr.Name,
     err)`; return `failed to merge pull request: <provider error>` (one prefix only).
  3. On success `status.state = merged`, `status.mergedTargetSha = result.CommitSHA`, assigned
     unconditionally (may be empty for async providers; then the terminating Get recovers it). The
     CEL rule `mergedTargetSha is immutable once set` is not at risk: a PR whose status is already
     merged is Terminal and never reaches B14. Likewise B6.4 assigns `details.MergedTargetSHA`
     unconditionally (only reached when status is not yet Finalized, i.e. no sha stored). Return the periodic requeue result.
     The merged status is persisted while the object still exists; deletion happens on the next
     reconcile (B8), triggered by the Terminal-transition predicate.
- **B15** Else, if title/description is not synced (`!pullRequestSCMRelevantSpecSynced`) → **update**:
  `provider.Update(ctx, spec.title, spec.description, pr)` (error `failed to update pull request:
  %w`); on success `status.scmSyncedSpecDigest = digest(spec)` and emit `Normal` event reason
  `constants.PullRequestUpdatedReason`, action `UpdatingPullRequest`, message
  `fmt.Sprintf("Pull Request %s updated", pr.Name)` (a literal format string; there is no message
  constant). Out-of-band title edits on the SCM are not detected (the digest tracks what was pushed).
  A PR that is open with an unchanged spec therefore receives zero Update calls on periodic requeues.
- **B16** Then, if `!labels.SetsEqual(spec.labels, status.appliedLabels)` → **labels**: `toAdd,
  toRemove := labels.Diff(spec.labels, status.appliedLabels)`; call `provider.RemoveLabels(ctx, pr,
  toRemove)` if non-empty (error `failed to remove pull request labels: %w`), then
  `provider.AddLabels(ctx, pr, toAdd)` if non-empty (error `failed to add pull request labels: %w`);
  then `status.appliedLabels = clone(spec.labels)`. Only labels in the managed set are ever removed;
  third-party SCM labels are never touched, and when the SCM already matches no label call is made.
  Labels removed externally on the SCM are re-added on the next non-skipped reconcile (B13 shrinks
  applied to what the SCM reports).
- **B17** Return the periodic requeue result (B26).

### Work avoidance

- **B12** `shouldSkipSCMSync(pr)` is true only when ALL hold: `spec.state == open`; `status.id != ""`;
  `pr.Generation > status.observedGeneration` (a spec change since the last persisted status);
  title/description synced; `labels.SetsEqual(spec.labels, status.appliedLabels)`. Hence changing only
  `spec.commit.message` or `spec.mergeSha` on an open PR causes no SCM call; changing title,
  description, labels, or `spec.state` to merged does. (Trade-off: an external close is not noticed on
  such reconciles.)

### Requeue and predicates

- **B26** Periodic requeue result: `ctrl.Result{RequeueAfter:
  settings.GetRequeueDuration[promoterv1alpha1.PullRequestConfiguration](ctx, r.SettingsMgr)}`
  (error `failed to get pull request requeue duration: %w`). Returned by every successful
  non-terminating path except B8. Reconcile MUST NOT use tiny `RequeueAfter` values (no expression
  mentioning `Microsecond`) to chain steps; chaining relies on the predicates below.
- **B29** `SetupWithManager`: read rate limiter and max concurrent reconciles with
  `settings.GetRateLimiterDirect[PullRequestConfiguration, ctrl.Request]` and
  `settings.GetMaxConcurrentReconcilesDirect[PullRequestConfiguration]` (errors wrapped), then
  `For(&PullRequest{})` with `predicate.Or` of:
  (a) `predicate.GenerationChangedPredicate{}`;
  (b) `pullRequestDeletionFinalizerLengthChangedPredicate()`: Update events where the **new** object is
      Terminating and `len(old.finalizers) != len(new.finalizers)` (non-terminating finalizer changes
      and terminating updates with an unchanged count → false); uses only `client.Object` getters, no
      type assertion;
  (c) `pullRequestStatusTransitionPredicate()`: Update events (both objects must be `*PullRequest`,
      else false) that are true when not-Terminating → Terminating, or not-Terminal → Terminal, or
      (new is Terminating and not-Finalized → Finalized); otherwise false.
  Both (b) and (c) are `predicate.Funcs{UpdateFunc: ...}` with no other func set, so their Create,
  Delete and Generic events return `true` (the `predicate.Funcs` default).
  Plus `WatchesRawSource(source.Channel(ch, &handler.EnqueueRequestForObject{}))` for the enqueue
  channel, and `controller.Options{MaxConcurrentReconciles, RateLimiter}`.
- **B30** The enqueue function (created in SetupWithManager, buffered channel of 1024
  `event.GenericEvent`): builds a `PullRequest` with only namespace/name set and sends it; if the
  channel is full it logs and blocks until space is available.

### Provider selection

- **B27** `getPullRequestProvider`: resolve with
  `utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr,
  pr.Spec.RepositoryReference, &pr)`. On error: if pr is Terminating and the error is NotFound →
  return `pullRequestDeletionBlockedByMissingDependency(err)` (E3); else `failed to get PullRequest
  provider: %w` (so a missing secret surfaces as a Ready message containing `secret from ScmProvider
  not found`, text produced by [[internal.utils]]). Then choose by which ScmProvider spec field is
  set, in this order: `GitHub` → `github.NewGithubPullRequestProvider(ctx, r.Client, scmProvider,
  *secret, gitRepository.Spec.GitHub.Owner)`; `GitLab` → `gitlab.NewGitlabPullRequestProvider(r.Client,
  *secret, spec.GitLab.Domain)`; `BitbucketCloud` → `bitbucket_cloud.NewBitbucketCloudPullRequestProvider(
  r.Client, *secret, spec.BitbucketCloud.Domain)`; `BitbucketDataCenter` →
  `bitbucket_datacenter.NewBitbucketDataCenterPullRequestProvider(r.Client, scmProvider, *secret)`;
  `Forgejo` → `forgejo.NewForgejoPullRequestProvider(r.Client, *secret, spec.Forgejo.Domain)`; `Gitea`
  → `gitea.NewGiteaPullRequestProvider(r.Client, *secret, spec.Gitea.Domain)`; `AzureDevOps` →
  `azuredevops.NewAzdoPullRequestProvider(r.Client, r.SettingsMgr, *secret, scmProvider,
  spec.AzureDevOps.Organization)`; `Fake` → `fake.NewFakePullRequestProvider(r.Client)`; none →
  `unsupported SCM provider: <name>` where `<name>` is `scmProvider.GetName()` (the resolved
  ScmProvider/ClusterScmProvider object's name). Factory errors are returned unwrapped.

### Structural constraints (checked by parsing `pullrequest_controller.go`)

- **B31** In the set of functions reachable from `Reconcile` by following calls of the form
  `r.<method>(...)` (methods with receiver variable `r`), each of the expressions
  `provider.FindOpen`, `provider.Get`, `provider.Merge`, `provider.Create`, `provider.Update`,
  `provider.Close` MUST appear exactly once. The local variable/parameter holding the SCM provider
  MUST be named `provider`, and SCM calls MUST live in `Reconcile` or in `r.`-methods (calls inside
  free functions are not followed and would count as zero). `GetUrl`, `AddLabels`, `RemoveLabels` are
  not constrained.
- **B32** `Reconcile` must not contain a `RequeueAfter` whose value mentions `Microsecond`.
- **B33** A top-level function/method named `releaseFinalizer` MUST exist, and no assignment inside it
  may target `pr.Status.<field>`.
- **B34** Reconcile itself makes at most one explicit PullRequest write per reconcile (finalizer add
  Update, Delete, or finalizer release Update), and it MUST NOT write status directly. Not counted: the
  deferred status apply of B1, which [[internal.utils]] `HandleReconciliationResult` performs on every
  reconcile whose Get succeeded — including after B5's finalizer release and B8's Delete (the object is
  then terminating or already gone; a NotFound from that apply is ignored by the handler), and after
  B7's finalizer add.

## Errors

- **E1** Wrapping prefixes listed in B2–B16 and B26–B27 are normative where tests check them:
  `failed to merge pull request` (exactly once), `cannot close its SCM pull request` (E3).
- **E2** Errors returned straight from provider calls inside create/update/merge/close helpers are not
  wrapped again by the helper (the single wrap happens at the Reconcile call site:
  `failed to create pull request: %w`, `failed to merge pull request: %w`,
  `failed to update pull request: %w`, `failed to close pull request: %w`). Errors the helpers produce
  themselves are wrapped by the helper and then again at the call site, e.g.
  `failed to create pull request: failed to get pull request URL: <err>` and
  `failed to merge pull request: failed to add trailer to commit message: <err>`. The label errors of
  B16 are returned by Reconcile without a further wrap.
- **E3** `pullRequestDeletionBlockedByMissingDependency(err)`: if `err` is a
  `*k8serrors.StatusError` whose `Status().Details` is non-nil with non-empty `Kind` and `Name`, return
  `this PullRequest cannot close its SCM pull request because <typeRef> "<name>" is missing - either
  restore that resource or remove the <PullRequestFinalizer> finalizer from this PullRequest and
  manually close the SCM pull request if it is not already closed`, where `<typeRef>` is
  `<group>/<kind>` (or `<kind>` when group is empty) taken verbatim from `Status().Details`, and
  `"<name>"` is `%q` of `Details.Name`. For NotFound errors from the API server `Details.Kind` is the
  plural resource name, so the text reads e.g. `promoter.argoproj.io/gitrepositories "repo" is missing`
  (secrets: `secrets "name"`). The error is found with `errors.As` (wrapped errors are unwrapped).
  Otherwise return `this PullRequest cannot close its SCM pull request because a required dependency
  was not found - either restore the missing resource or remove the <PullRequestFinalizer> finalizer
  from this PullRequest and manually close the SCM pull request if it is not already closed`. The
  finalizer is kept, so deletion stays blocked.

## Literals

| Thing | Value |
|---|---|
| Finalizer | `promoterv1alpha1.PullRequestFinalizer` = `pullrequest.promoter.argoproj.io/finalizer` |
| Field owner | `constants.PullRequestControllerFieldOwner` |
| Merge trailer | `constants.TrailerPullRequestMergeTime`, value RFC3339 |
| Events (reason / action) | `PullRequestClosed` / `ClosingPullRequest`; `PullRequestUpdated` / `UpdatingPullRequest`; `PullRequestCreateFailed` / `CreatingPullRequest` (Warning); `PullRequestMergeFailed` / `MergingPullRequest` (Warning); `PullRequestExternallyMergedOrClosed` / `SyncingPullRequestState` (Warning) |
| Enqueue channel buffer | 1024 |

## State and Concurrency

- **S1** The only in-process state is the enqueue channel. All decisions derive from the object and
  one SCM read per reconcile. Constraint: at most one SCM read and one SCM write call class per
  reconcile (label add/remove excepted).

## Side Effects

- **X1** SCM: FindOpen, Get, Create, Update, Merge, Close, GetUrl, AddLabels, RemoveLabels on the
  provider from B27.
- **X2** Kubernetes: finalizer add/remove (Update), Delete of the PullRequest, status SSA by the
  deferred handler, Events above (plus Ready-transition events from the handler).

## Examples

- **EX1** Happy path: create → (finalizer added; FindOpen miss; Create) status open+id+url+digest →
  ... `spec.state=merged` → (FindOpen hit; Merge) status merged (+sha) persisted → Terminal predicate
  → Delete → terminating: Finalized (sha present) → release → gone.
- **EX2** Async merge: status merged without sha → Delete → Terminating Get reports open → error, PR
  kept open on SCM → later Get reports merged with sha → status merged+sha → release.
- **EX3** External merge then delete before observed: terminating Get reports merged + sha → status
  merged/sha persisted while finalizer held → next reconcile releases.
- **EX4** PR vanished from SCM (FindOpen miss, id set) → event + merged-or-closed → Delete →
  terminating Get not found → unknown (Finalized) → release.
- **EX5** `spec.state=closed` while open → Terminal → Delete → Get open → Close + status closed +
  PullRequestClosed event → release.
- **EX6** `trailers{"b":"2","a":"1"}.String()` → `"a: 1\nb: 2\n"`; `trailers{}.String()` → `""`.
- **EX7** FindOpen misses a PR that is still open on the SCM (id set) → merged-or-closed → Delete →
  terminating Get reports open → B6.3 error, no Close; the SCM PR stays open, the PullRequest stays
  Terminating with the finalizer and Ready=False (`ReconciliationError`) until someone closes the PR
  on the SCM (then Get reports closed → status closed → release). The same holds when
  `status.state=merged-or-closed` is written directly while the SCM PR is open.

## Freedom

- Helper names other than those in API; log text and verbosity.
- How the provider switch is written, provided the order in B27 holds.
- Digest function internals beyond Concepts (tests only compare the function to itself, but other
  readers may rely on SHA-256 hex of `title\x00description`).

## Notes

- CRD CEL rules exercised by the tests (`Cannot transition to 'closed' or 'merged' state when status.id
  is empty`, `mergedTargetSha is immutable once set`, `spec is immutable` once status is terminal or
  once our finalizer is released, `status.state is immutable` for finalized outcomes) are defined in
  [[api.v1alpha1]]. Some of those tests run against `k8sClientDev`, a controller-free envtest.
- The fake provider ([[internal.scms.fake]]) counts FindOpen/Update/label calls per PR UID; tests
  assert those counts, which is why B9, B15 and B16 must avoid redundant calls.
- Held-out test helpers used by other units' tests. They are defined in
  `internal/controller/pullrequest_controller_test.go` and called by
  `changetransferpolicy_controller_test.go`, `gitrepository_controller_test.go` and
  `scmprovider_controller_test.go`; a rewriter of this unit who wants to compile or vet the package
  before verification must provide stand-ins with exactly these signatures (imports:
  `v1 "k8s.io/api/core/v1"`, `"k8s.io/apimachinery/pkg/types"`, `"time"`):
  ```go
  // Builds (does not create) a Secret, ScmProvider, GitRepository and open PullRequest, all named
  // <name>-<random> in namespace "default"; seeds the repo on the test SCM server and pushes an empty
  // commit to the development-next branch. Returns the generated name first.
  func pullRequestResources(ctx context.Context, name string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.PullRequest)
  // Eventually: Get key into pr and merge-patch spec.labels with an extra "trigger-reconcile" label
  // (skipped when expectedUID is given and the live UID differs).
  func triggerPRReconcile(ctx context.Context, key types.NamespacedName, pr *promoterv1alpha1.PullRequest, expectedUID ...types.UID)
  // Sets the ControllerConfiguration's pullRequest.workQueue.requeueDuration to d and restores it
  // in DeferCleanup.
  func setPullRequestRequeueDuration(ctx context.Context, d time.Duration)
  // Adds a test-only finalizer so the PR outlives the promoter's finalizer release; the returned func
  // (also registered with DeferCleanup) removes it.
  func retainPullRequest(ctx context.Context, key types.NamespacedName) (release func())
  ```
  `watchPullRequestStatus`, `expectReleasedAsMerged`, `pushEmptyCommit`, `getGitBranchSHA`,
  `releasePullRequestFinalizerOnCleanup` and `expectPullRequestHeldWithReconciliationError` are used
  only by this unit's own tests. `triggerPRReconcile` is also called by
  `changetransferpolicy_controller_test.go` (rollback-recovery spec, with no `expectedUID`).
- Archived repositories: the GitHub provider's `Get` reports an open pull request in an archived
  repository as `closed` ([[internal.scms.github]]), so the terminating lane records `status.state =
  closed` and releases the finalizer without calling Close (which GitHub refuses there). This
  controller has no archived-repository logic of its own.
