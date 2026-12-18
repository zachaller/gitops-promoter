# Porting notes: WebRequestCommitStatus and PullRequest specs

## webrequestcommitstatus_controller_test.go

Deleted specs:
- `WebRequestCommitStatus namespace metadata > reads the Namespace when namespace metadata is enabled`: unit test of unexported `getNamespaceMetadata` on a hand-built `WebRequestCommitStatusReconciler` with a fake client. Not covered by any black-box spec.
- `WebRequestCommitStatus namespace metadata > returns empty metadata without reading the Namespace when namespace metadata is disabled`: same reason. Not covered.
- `webRequestCommitStatusPromotionStrategyPredicate > *` (9 Its: creates/deletes/generic, no-op update, spec change, environment added, active hydrated, proposed hydrated, active dry, pull request, conditions): unit tests of an unexported watch predicate. Partly covered: the black-box specs that wait for WRCS to react to PromotionStrategy hydrated-SHA changes (`Dry SHA Guard` specs, `Trigger Mode - SHA Change Detection`). The "drops" cases (no-op update, conditions-only change) are not covered.

Replaced white-box steps: none.

Relaxed assertions:
- `Polling Mode - Success Response > should report success status...`: Event message substring `"to success"` -> `"success"` (the phase). Reason `CommitStatusPhaseChanged` kept exact.
- `Polling Mode - Unreachable URL > should emit a WebRequestFailed event...`: Ready message `ContainSubstring("failed to make HTTP request")` -> `NotTo(BeEmpty())`. Ready=False and Event reason `WebRequestFailed` kept.
- `Trigger mode — when.variables > should set Ready=False when when.variables expression does not return a map`: Ready message `Or(ContainSubstring("when.variables expression must return"), ContainSubstring("failed to evaluate trigger.when.variables"))` -> `NotTo(BeEmpty())`. Ready=False kept.
- `SCM Host Validation > when the URL host does not match... > should set Ready=False...` (fake-scm-only): Ready message `ContainSubstring("SCM host validation failed")` -> `NotTo(BeEmpty())`. Ready=False kept.
- Kept: `Secret opt-in` check that the Ready message contains the opt-in label key (identifying value).

## webrequestcommitstatus_scm_redirect_test.go

Deleted specs:
- `clientWithSCMRedirectPolicy > follows a redirect on the allowed host and refuses one to another host`: unit test of unexported `clientWithSCMRedirectPolicy`. Covered black-box by `WebRequestCommitStatus Controller - SCM redirect policy > *` (fake-scm-only, so skipped in scmserver mode).
- `clientWithSCMRedirectPolicy > refuses a redirect from https to http on the allowed host`: same reason. Not covered.
- `clientWithSCMRedirectPolicy > leaves the base client untouched`: same reason. Not covered (pure internal property).

Replaced white-box steps: none.

Relaxed assertions:
- `SCM redirect policy > refuses a redirect to another host and never contacts it` (fake-scm-only): Ready message `ContainSubstring("refusing to follow redirect")` -> `NotTo(BeEmpty())`. Ready=False and "other host never hit" kept.

## pullrequest_controller_test.go

Deleted specs:
- `pullRequestDeletionFinalizerLengthChangedPredicate > *` (3 Its): unit tests of an unexported predicate. Indirectly covered by `When deleting a PullRequest that already has an SCM PR but is blocked by another finalizer` (fake-scm-only) and the deletion specs.
- `pullRequestStatusIsFinalized > finalized deletion outcomes` (7 Entries): unit test of unexported function. Behaviour partly covered by deletion/merge specs (`When merge persists status before deletion`, `When a PullRequest is externally merged or closed`).
- `pullRequestStatusIsTerminal > terminal live outcomes` (7 Entries): unit test of unexported function. Partly covered by the same specs.
- `pullRequestStatusTransitionPredicate > enqueues on transition to terminal status without generation bump`: unit test of unexported predicate. Covered by `When a PullRequest is externally merged or closed > should report an error instead of closing the PR when status is merged-or-closed but the PR is still open` (status-only write must be reacted to).
- `shouldSkipSCMSync > *` (5 Its): unit tests of unexported function. Behaviour covered only by fake-scm-only specs (`When SCM-irrelevant spec changes occur on an open PR`), which are skipped in scmserver mode.

Replaced white-box steps:
- `When deleting a PullRequest after GitRepository is removed > should keep the finalizer and report which dependency is missing`: `Eventually(managerClient.Get(GitRepository) is NotFound)` (wait for the manager's informer cache) -> same Eventually with `k8sClient`. The implementation's cache lag can no longer be observed.

Relaxed assertions:
- `When ScmProvider has missing secret > should successfully reconcile ... with the error`: condition message `ContainSubstring("secret from ScmProvider not found")` -> `NotTo(BeEmpty())`. Type/Status/Reason and condition count kept.
- `When merge SHA is invalid > should report merge error without redundant wrapping`: message `ContainSubstring("Reconciliation failed")` and `ContainSubstring("failed to merge pull request")` -> `NotTo(BeEmpty())`. Kept the negative check (no `"failed to merge pull request: failed to merge pull request"`), Reason, and Event reason.
- `When deleting a PullRequest after GitRepository is removed > should keep the finalizer...`: Ready message `ContainSubstring` of `"Reconciliation failed"`, `"cannot close its SCM pull request"`, `"promoter.argoproj.io/GitRepository"`, name, and the PullRequest finalizer name -> `ContainSubstring("GitRepository")` and `ContainSubstring(name)` (names the missing dependency). Status/Reason/finalizer-held checks kept.
- Kept exact: API-server NotFound text, CRD CEL validation messages (`Cannot transition to 'closed' or 'merged' state...`, `mergedTargetSha is immutable once set`, `spec is immutable`, `status.state is immutable`); these come from the shipped CRDs, not the implementation.

## pullrequest_controller_constraints_test.go

Deleted specs (whole file content; only the package clause and a comment remain):
- `PullRequest controller structural constraints > calls each SCM provider method from exactly one path in Reconcile`: parses `pullrequest_controller.go` source; tests code construction. Not applicable black-box; not covered.
- `PullRequest controller structural constraints > forbids micro RequeueAfter in Reconcile`: same. Not covered.
- `PullRequest controller structural constraints > does not assign pr.Status in finalizer release helpers`: same. Not covered.
- Removed helpers (used only in this file): `pullRequestControllerFile`, `pullRequestSCMMethods`, `parsePullRequestControllerAST`, `findFuncDecl`, `countProviderMethodCallsInSubtree`, `funcBodyAssignsPullRequestStatus`, `exprReferencesMicrosecond`, `reconcileContainsMicroRequeue`, `collectReconcileSCMCallGraph`, `countProviderMethodCallsInFuncs`.

## pullrequest_labels_test.go

No changes. The four `PullRequest SCM labels` specs are fake-scm-only (they read in-process fake SCM state/call counts) and still compile; `PromotionStrategy pullRequest propagation > copies spec.pullRequest to each ChangeTransferPolicy` is black-box.
