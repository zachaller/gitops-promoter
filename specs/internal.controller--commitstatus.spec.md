---
specmd: 1
id: internal.controller--commitstatus
title: CommitStatus controller (publishes commit statuses to the SCM)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/commitstatus_controller.go
generated: []
tests:
  - internal/controller/commitstatus_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.scms.github
  - internal.scms.gitlab
  - internal.scms.bitbucket_cloud
  - internal.scms.bitbucket_datacenter
  - internal.scms.forgejo
  - internal.scms.gitea
  - internal.scms.azuredevops
  - internal.scms.fake
  - internal.utils
  - internal.settings
  - internal.types.constants
  - internal.controller--core
  - internal.controller--changetransferpolicy
---

## Purpose

A `CommitStatus` is the promoter's record of one named check (`spec.name`) on one commit (`spec.sha`) of a
GitRepository. Users and the gate controllers (Timed/Git/WebRequest/ArgoCD/Scheduled/DependentsSuccessful
CommitStatus) write the **spec**; this controller mirrors it into **status** and, when `spec.publishTo`
contains `scm`, posts it to the SCM provider of the referenced GitRepository. It does not wake
ChangeTransferPolicies itself: those watch CommitStatus spec changes directly
([[internal.controller--changetransferpolicy]]). A CommitStatus whose current generation was already published
successfully is not re-sent to the SCM (B10), so controller restarts do not repeat SCM writes. Most of the unit's held-out test file exercises CRD validation ([[api.v1alpha1]]), which this
unit does not implement; the reconciler-observable assertion is EX1.

## Concepts

- **publishes to SCM**: `promoterv1alpha1.PublishesToSCM(cs.Spec.PublishTo)` — true iff `publishTo` is non-nil
  and contains `scm`. The CRD defaults an omitted `publishTo` to `[scm]`; an explicit `[]` means "Kubernetes only".
- **commit status provider**: an `scms.CommitStatusProvider` (`Set(ctx, *CommitStatus) (*CommitStatus, error)`)
  built from the GitRepository's ScmProvider/ClusterScmProvider. Providers set `cs.Status.Phase`, `cs.Status.Sha`
  and, where applicable, `cs.Status.Id` **in place** on the object passed in.

## API

```go
package controller

// CommitStatusReconciler reconciles a CommitStatus object.
// Fields are set by cmd/main.go, suite_test.go and test_manager_test.go.
type CommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses/status,verbs=get;update;patch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch

// Reconcile implements reconcile.Reconciler (B1–B8).
func (r *CommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B9).
func (r *CommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// commitStatusAlreadyPublished reports whether the last successful reconcile already published exactly the
// current spec (B10). Called directly by the unit's tests.
func commitStatusAlreadyPublished(cs *promoterv1alpha1.CommitStatus) bool
```

## Behavior

- **B1** At the start of `Reconcile`, defer
  `utils.HandleReconciliationResult(ctx, startTime, &cs, r.Client, r.Recorder, constants.CommitStatusControllerFieldOwner, &result, &err, &previousReady)`.
  This server-side-applies the CommitStatus **status** (sha, phase, id, conditions, observedGeneration) at the
  end of every reconcile and sets `Ready` (True on success; False/`ReconciliationError` on error). The reconciler
  only mutates `cs.Status` in memory.
- **B2** Get the CommitStatus; not found → `(ctrl.Result{}, nil)`; other error →
  `failed to get CommitStatus %q: %w` (req.Name).
  Then compute `alreadyPublished := commitStatusAlreadyPublished(&cs)` (B10) **before** removing the Ready
  condition (the check reads it), then `previousReady = utils.RemoveReadyCondition(&cs)` and
  `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)` (error returned as is).
- **B3** If `spec.sha` or `spec.phase` is empty → return `(ctrl.Result{}, nil)` without touching the SCM
  (normally impossible because of CRD validation).
- **B4** WHEN `alreadyPublished` is true THEN the reconcile MUST NOT build a provider, call the SCM, or change
  `status.sha`/`status.phase`/`status.id`, and MUST NOT emit the `CommitStatusSet` event; it returns
  `(ctrl.Result{}, nil)` (B1 still re-applies status with a fresh Ready=True). B5/B6 apply only when it is false.
- **B5** If the CommitStatus does **not** publish to SCM (B-concept): set `status.sha = spec.sha`,
  `status.phase = spec.phase`, `status.id = ""`. No GitRepository, ScmProvider or Secret is read, so this works
  even when the referenced GitRepository does not exist.
- **B6** Otherwise build the provider (B7) and call `provider.Set(ctx, &cs)`, ignoring the returned object; the
  provider has already updated `cs.Status` in place. Provider construction error, a nil provider (unsupported
  provider type), or `Set` error → return a wrapped error (`failed to get CommitStatus provider: %w` /
  `failed to set CommitStatus state for %q: %w` with req.Name). For a nil provider with a nil error the
  original still formats `failed to get CommitStatus provider: %w` with a nil cause (text ends in
  `%!w(<nil>)`).
- **B7** Provider selection: `scmProvider, secret := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, cs.Spec.RepositoryReference, &cs)`
  and `gitRepo := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, {cs.Namespace, cs.Spec.RepositoryReference.Name})`
  (errors wrapped `failed to get ScmProvider and secret for repo %q: %w` / `failed to get GitRepository for repo
  %q: %w`, repository reference name). Both lookups happen before the switch. Then, by which field of
  `scmProvider.GetSpec()` is non-nil, in this order:

  | ScmProvider spec field | constructor |
  |---|---|
  | `GitHub` | `github.NewGithubCommitStatusProvider(ctx, r.Client, scmProvider, *secret, gitRepo.Spec.GitHub.Owner)` |
  | `GitLab` | `gitlab.NewGitlabCommitStatusProvider(r.Client, *secret, spec.GitLab.Domain)` |
  | `BitbucketCloud` | `bitbucket_cloud.NewBitbucketCloudCommitStatusProvider(r.Client, *secret, spec.BitbucketCloud.Domain)` |
  | `BitbucketDataCenter` | `bitbucket_datacenter.NewBitbucketDataCenterCommitStatusProvider(r.Client, scmProvider, *secret)` |
  | `Forgejo` | `forgejo.NewForgejoCommitStatusProvider(r.Client, scmProvider, *secret)` |
  | `Gitea` | `gitea.NewGiteaCommitStatusProvider(r.Client, scmProvider, *secret)` |
  | `AzureDevOps` | `azuredevops.NewAzureDevopsCommitStatusProvider(ctx, r.Client, r.SettingsMgr, scmProvider, *secret, spec.AzureDevOps.Organization)` |
  | `Fake` | `fake.NewFakeCommitStatusProvider(*secret)` |
  | none | nil provider → error (B6) |

  Check each constructor's exact signature in its package; the table gives argument meaning and order.
  Constructor errors are wrapped as `failed to get <GitHub|GitLab|Forgejo|Gitea|Bitbucket DataCenter> provider for
  domain %q with secret %q: %w`, `failed to get Bitbucket Cloud provider with secret %q: %w`,
  `failed to get Azure DevOps provider for organization %q with secret %q: %w` (wording free; not tested); the Fake
  constructor's error is returned unwrapped. The GitHub row dereferences `gitRepo.Spec.GitHub` without a nil
  check: a GitHub ScmProvider with a GitRepository that lacks `spec.github` panics (recovered by B1's handler into
  `Reconciliation failed: panic in reconciliation: ...`). A rewrite MAY return an error instead; tests do not
  cover it.
- **B8** After B5/B6 (i.e. not already published), emit a `Normal` event on the CommitStatus with reason
  `constants.CommitStatusSetReason` (`CommitStatusSet`), action `SettingCommitStatus`, message
  `Commit status <cs.Name> set to <spec.phase> for hash <spec.sha>`; return `(ctrl.Result{}, nil)` (no periodic
  requeue). The reconciler MUST NOT list or enqueue ChangeTransferPolicies: CTPs watch CommitStatus spec changes
  themselves ([[internal.controller--changetransferpolicy]]), so they see a new phase without waiting for the SCM
  publish.
- **B9** `SetupWithManager`: rate limiter and max concurrency from
  `settings.GetRateLimiterDirect[promoterv1alpha1.CommitStatusConfiguration, ctrl.Request]` and
  `settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.CommitStatusConfiguration]` (errors wrapped);
  `For(&CommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))` — only spec changes
  trigger reconciles, never this controller's own status writes; `WithOptions(controller.Options{MaxConcurrentReconciles, RateLimiter})`.
  No other watches.
- **B10** `commitStatusAlreadyPublished(cs)` MUST return true iff all hold:
  `cs.Status.ObservedGeneration == cs.Generation`, `cs.Status.Sha == cs.Spec.Sha`,
  `cs.Status.Phase == cs.Spec.Phase`, and `cs.Status.Conditions` has a `Ready` condition
  (`promoterConditions.Ready`) whose status is `True`. A missing or non-True Ready condition, a generation bump
  (any spec edit, e.g. description or URL), or a SHA/phase mismatch → false. Consequence (intended): a status
  deleted on the SCM side, or a GitRepository repointed at another repository, is not republished on restart;
  only a spec edit republishes.

## Literals

| Id | Literal | Value |
|---|---|---|
| **L1** | field owner | `constants.CommitStatusControllerFieldOwner` |
| **L2** | event reason | `CommitStatusSet` (`constants.CommitStatusSetReason`) |
| **L3** | event message | `Commit status %s set to %s for hash %s` (name, spec.phase, spec.sha) |

## Side Effects

- **X1** One SCM API call (`Set`) per reconcile when publishing to SCM and not already published (B4, B10); none
  otherwise.
- **X2** Status SSA (via B1); `CommitStatusSet` event (B8, not when already published). No CTP enqueues.

## Examples

- **EX1** A CommitStatus with `publishTo: []`, phase `success`, sha `abcdef1234567890abcdef1234567890abcdef12` and a
  `repositoryReference` to a GitRepository that does not exist → eventually `status.sha` = spec sha,
  `status.phase` = `success`, `status.id` = `""`, `spec.publishTo` still an empty list.
- **EX2** Gate controllers that set `publishTo: []` on child CommitStatuses observe `status.phase == spec.phase`
  once this controller has reconciled (see [[internal.controller--timedcommitstatus]] EX6).
- **EX3** With the fake provider (`ScmProvider.spec.fake`), `Set` copies `spec.phase`/`spec.sha` into status.
- **EX4** `commitStatusAlreadyPublished` (normative): generation 3, observedGeneration 3, spec/status sha `abc`,
  spec/status phase `success`, Ready=True → true. Same with generation 4 → false. Spec sha `def` → false. Spec phase
  `pending` → false. Ready condition status False → false; no conditions → false.

## Freedom

- Log messages; helper names (`getCommitStatusProvider`) other than `commitStatusAlreadyPublished`.
- Exact wording of returned errors.

## Notes

- CRD validation assertions in the test file (sha length/pattern, `publishTo` enum, URL CEL rule, `publishTo`
  defaulting to `[scm]`) are enforced by the API server from [[api.v1alpha1]] markers, not by this controller.
- The test file also embeds `testdata/CommitStatus.yaml` and defines its own helper `commitStatusResources`.
