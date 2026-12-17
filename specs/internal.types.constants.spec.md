---
specmd: 1
id: internal.types.constants
title: Shared constants (SSA field owners, Kubernetes event reasons/messages, git trailers, commit refs)
package: github.com/argoproj-labs/gitops-promoter/internal/types/constants
dir: internal/types/constants
implements:
  - internal/types/constants/commitref.go
  - internal/types/constants/configurations.go
  - internal/types/constants/events.go
  - internal/types/constants/trailers.go
generated: []
tests: []
depends_on: []
---

## Purpose

A dependency-free package of constants shared by the controllers, the SCM providers, the webhook
receiver and the tests: Server-Side Apply field-owner names, Kubernetes Event reasons and message
format strings, git commit/note trailer keys, and the `active`/`proposed` commit-ref values.
Every value is externally visible (in managed fields, Events, git history or CRD fields) and is
therefore normative.

## API

All values below are normative and MUST be reproduced exactly (including `%s`/`%q`/`%v` verbs and
their order, which callers fill positionally). Untyped constants (no explicit type) except where a
type is shown.

```go
package constants

import "time"

// ---- commitref.go ----
// Commit-ref values used by GitCommitStatus.Spec.Target and WebRequestCommitStatus.Spec.ReportOn
// to indicate which commit (active/deployed vs proposed) to validate or report on.
const (
	// CommitRefActive is the value for "active" (currently deployed) commit.
	CommitRefActive = "active"
	// CommitRefProposed is the value for "proposed" (to be promoted) commit.
	CommitRefProposed = "proposed"
)

// ---- configurations.go ----
const (
	// EventuallyTimeout is the default timeout for eventually assertions in tests.
	EventuallyTimeout = 90 * time.Second
	// WebhookReceiverPort is the port on which the webhook receiver listens for incoming HTTP requests.
	WebhookReceiverPort = 3333
	// KubeconfigSecretNamespace is the namespace where the kubeconfig secret is stored.
	KubeconfigSecretNamespace = "default"
	// KubeconfigSecretLabel is the label used to identify the kubeconfig secret.
	KubeconfigSecretLabel = "sigs.k8s.io/multicluster-runtime-kubeconfig"
	// KubeconfigSecretKey is the key in the kubeconfig secret that contains the kubeconfig data.
	KubeconfigSecretKey = "kubeconfig"

	// Field owners for Server-Side Apply operations performed by each controller.
	PromotionStrategyControllerFieldOwner                = "promoter.argoproj.io/promotionstrategy-controller"
	ChangeTransferPolicyHistoryControllerFieldOwner      = "promoter.argoproj.io/changetransferpolicyhistory-controller"
	ChangeTransferPolicyControllerFieldOwner             = "promoter.argoproj.io/changetransferpolicy-controller"
	ArgoCDCommitStatusControllerFieldOwner               = "promoter.argoproj.io/argocdcommitstatus-controller"
	TimedCommitStatusControllerFieldOwner                = "promoter.argoproj.io/timedcommitstatus-controller"
	WebRequestCommitStatusControllerFieldOwner           = "promoter.argoproj.io/webrequestcommitstatus-controller"
	DependentsSuccessfulCommitStatusControllerFieldOwner = "promoter.argoproj.io/dependentssuccessfulcommitstatus-controller"
	ScmProviderControllerFieldOwner                      = "promoter.argoproj.io/scmprovider-controller"
	ClusterScmProviderControllerFieldOwner               = "promoter.argoproj.io/clusterscmprovider-controller"
	GitRepositoryControllerFieldOwner                    = "promoter.argoproj.io/gitrepository-controller"
	PullRequestControllerFieldOwner                      = "promoter.argoproj.io/pullrequest-controller"
	RestoreActiveCommitControllerFieldOwner              = "promoter.argoproj.io/restoreactivecommit-controller"
	GitCommitStatusControllerFieldOwner                  = "promoter.argoproj.io/gitcommitstatus-controller"
	ScheduledCommitStatusControllerFieldOwner            = "promoter.argoproj.io/scheduledcommitstatus-controller"
	CommitStatusControllerFieldOwner                     = "promoter.argoproj.io/commitstatus-controller"
	ControllerConfigurationControllerFieldOwner          = "promoter.argoproj.io/controllerconfiguration-controller"
)

// ---- events.go ----
// Kubernetes Event reasons and message format strings (see docs/monitoring/events.md).
const (
	ResolvedConflictReason  = "ResolvedConflict"
	ResolvedConflictMessage = "Merged %s into %s with 'ours' strategy to resolve conflicts"

	TooManyMatchingShaReason          = "TooManyMatchingSha"
	TooManyMatchingShaActiveMessage   = "There are too many matching SHAs for the active commit status"
	TooManyMatchingShaProposedMessage = "There are too many matching SHAs for the proposed commit status"

	// Proposed branch has hydration output but no dry SHA could be read from hydrator.metadata at activePath.
	MissingProposedHydratorMetadataReason  = "MissingProposedHydratorMetadata"
	MissingProposedHydratorMetadataMessage = "Proposed branch %q has hydrated commit %s but no dry SHA from %q"

	PullRequestCreatedReason  = "PullRequestCreated"
	PullRequestCreatedMessage = "Pull Request %s created"

	PullRequestMergedReason  = "PullRequestMerged"
	PullRequestMergedMessage = "Pull Request %s merged"

	PullRequestUpdatedReason = "PullRequestUpdated"

	PromotionHistoryNoteFailedReason  = "PromotionHistoryNoteFailed"
	PromotionHistoryNoteFailedMessage = "Failed to write promotion history note for Pull Request %s: %v"

	// The promotion-history note snapshot disagreed with hydrator metadata on the SCM-reported merge commit.
	PromotionHistoryNoteMergeCommitSnapshotMismatchReason  = "PromotionHistoryNoteMergeCommitSnapshotMismatch"
	PromotionHistoryNoteMergeCommitSnapshotMismatchMessage = "Promotion history merge commit snapshot mismatch for Pull Request %s: recorded dry SHA %q but merge commit carries %q; using the merge commit as the source of truth"

	PullRequestClosedReason  = "PullRequestClosed"
	PullRequestClosedMessage = "Pull Request %s closed"

	PullRequestExternallyMergedOrClosedReason  = "PullRequestExternallyMergedOrClosed"
	PullRequestExternallyMergedOrClosedMessage = "Pull Request %s (provider ID %s) was merged or closed directly on the SCM"

	PullRequestCreateFailedReason  = "PullRequestCreateFailed"
	PullRequestCreateFailedMessage = "Failed to create pull request %s on SCM: %v"

	PullRequestMergeFailedReason  = "PullRequestMergeFailed"
	PullRequestMergeFailedMessage = "Failed to merge pull request %s on SCM: %v"

	CommitStatusSetReason = "CommitStatusSet"

	OrphanedChangeTransferPolicyDeletedReason  = "OrphanedChangeTransferPolicyDeleted"
	OrphanedChangeTransferPolicyDeletedMessage = "Deleted orphaned ChangeTransferPolicy %s"

	OrphanedCommitStatusDeletedReason  = "OrphanedCommitStatusDeleted"
	OrphanedCommitStatusDeletedMessage = "Deleted orphaned CommitStatus %s"

	PromotionStartedReason  = "PromotionStarted"
	PromotionStartedMessage = "Promotion of dry sha %s to environment branch %s started (current active dry sha %s)"

	PromotionBlockedReason  = "PromotionBlocked"
	PromotionBlockedMessage = "Promotion of dry sha %s to environment branch %s is blocked: commit status %q is %s"

	PromotionCompletedReason  = "PromotionCompleted"
	PromotionCompletedMessage = "Environment branch %s promoted to dry sha %s (previously %s)"

	// Args: RestoreActiveCommit name, its status.activeSha, the active tip.
	RestoreSupersededReason  = "RestoreSuperseded"
	RestoreSupersededMessage = "Deleted RestoreActiveCommit %s; its restore %s is behind active tip %s"

	// Args: RestoreActiveCommit name, the active tip.
	RestoreAlreadyReleasedReason  = "RestoreAlreadyReleased"
	RestoreAlreadyReleasedMessage = "Deleted RestoreActiveCommit %s; active tip %s already carries Promoter-restore-unblocked-at"

	// Args: RestoreActiveCommit name, the Promoter-restored-from SHA, the active tip.
	RestoreAdoptedReason  = "RestoreAdopted"
	RestoreAdoptedMessage = "Created RestoreActiveCommit %s for restore of %s at tip %s"

	// Phase computed by a commit status gate (Timed/Git/WebRequest/ArgoCD CommitStatus) changed for an environment.
	CommitStatusPhaseChangedReason  = "CommitStatusPhaseChanged"
	CommitStatusPhaseChangedMessage = "Commit status %q for environment branch %s changed from %s to %s"
	// Used in CommitStatusPhaseChanged messages when the gate had no previously recorded phase.
	CommitStatusNoPreviousPhase = "<none>"

	WebRequestFailedReason  = "WebRequestFailed"
	WebRequestFailedMessage = "HTTP request for commit status %q failed: %v"
)

// ---- trailers.go ----
// Git trailer keys written to commit messages and promotion-history notes. Keep sorted alphabetically.
const (
	TrailerCommitStatusActivePrefix   = "Commit-status-active-"
	TrailerCommitStatusProposedPrefix = "Commit-status-proposed-"
	// Marks a promotion-history note whose snapshot trailers disagreed with hydrator metadata on the
	// SCM-reported merge commit; proposed dry/hydrated SHAs are corrected from the merge commit.
	TrailerMergeCommitSnapshotMismatch = "Promoter-merge-commit-snapshot-mismatch"
	TrailerPullRequestCreationTime     = "Pull-request-creation-time"
	TrailerPullRequestMergeTime        = "Pull-request-merge-time"
	TrailerPullRequestID               = "Pull-request-id"
	TrailerPullRequestSourceBranch     = "Pull-request-source-branch"
	TrailerPullRequestTargetBranch     = "Pull-request-target-branch"
	TrailerPullRequestUrl              = "Pull-request-url"
	// Marks a promotion-history note written by a manual restore; value is the hydrated SHA restored to.
	TrailerRestoredFrom = "Promoter-restored-from"
	// Marks a restore commit whose RestoreActiveCommit has spec.blockEnvironment=false; value is an
	// RFC 3339 timestamp. Written only to the promotion-history note.
	TrailerRestoreUnblockedAt  = "Promoter-restore-unblocked-at"
	TrailerShaDryActive        = "Sha-dry-active"
	TrailerShaDryProposed      = "Sha-dry-proposed"
	TrailerShaHydratedActive   = "Sha-hydrated-active"
	TrailerShaHydratedProposed = "Sha-hydrated-proposed"
)
```

## Behavior

- **B1** Every identifier in the API section MUST exist with exactly the shown value. All are
  untyped constants, so they can be used as `string`, `int` or `time.Duration` (`EventuallyTimeout`
  is `90 * time.Second`) without conversion.
- **B2** Message constants are `fmt` format strings; the number, order and kind of verbs (`%s`, `%q`,
  `%v`) MUST be exactly as shown because callers pass arguments positionally and tests compare
  formatted event messages.
- **B3** `CommitRefActive`/`CommitRefProposed` MUST equal the CRD enum values `active`/`proposed`
  accepted by `GitCommitStatus.spec.target` and `WebRequestCommitStatus.spec.reportOn` ([[api.v1alpha1]]).
- **B4** The trailer constants are git trailer keys (`Key: value` lines). The two
  `TrailerCommitStatus*Prefix` values are prefixes to which a commit status key is appended
  (e.g. `Commit-status-active-` + `timer`).
- **B5** The package MUST NOT import any other package of this module (it is imported by almost
  every package, including [[api.v1alpha1]] consumers and tests).

## Freedom

- File split and comment wording; grouping of constants into `const` blocks.

## Notes

- `docs/monitoring/events.md` documents the event reasons; new reasons should be added there too.
