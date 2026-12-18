# Porting notes: ChangeTransferPolicy, CTP labels, ChangeTransferPolicyHistory, RestoreActiveCommit

## changetransferpolicy_controller_test.go

### Deleted specs
- `ChangeTransferPolicy Controller > When reconciling a resource > When handling PR lifecycle and finalizers > recovering from a rollback that left two PullRequests tracking one SCM pull request` (both Entries: "recovers when the PullRequest under the new name is cleared", "stays stuck when the legacy-named PullRequest is cleared") — relies on the in-process hook `legacyPullRequestNamePolicies` and unexported `ctpPullRequestListOptions`; fake-scm-only. Not covered.
- `TemplatePullRequest > *` (4 Its: description with only CTP / with CTP and PromotionStrategy / full shipped default template / omits optional sections) — unit tests of the controller's template function. Partly covered: PR title from the shipped template is checked exactly in `When no commit status checks are configured > should successfully reconcile the resource - with a pending commit and no commit status checks` and `When active branch has unknown dry sha > should successfully reconcile the resource`. Description rendering not covered.
- `TemplateCommitMessage > *` (4 Its) — unit tests of the controller's template function. Not covered.
- `assembleCommitMessageWithTrailers > *` (5 Its) — unit tests of unexported function. Partly covered by `When writing promotion history notes at PR finalization > writes a history note on a controller-initiated merge…` (trailers parsed from the merge commit).
- `pullRequestUpdateEnqueuesChangeTransferPolicyPredicate > *` (15 Its) — predicate unit tests. Partly covered by `When an open PullRequest's Ready condition changes > becomes Ready again as soon as its PullRequest recovers` and (fake-scm-only) `When an open PR is in steady state > should not enter a CTP→PR SCM feedback loop…`.
- `commitStatusPhaseChangedPredicate > *` (2 Its + 10 Entries) — predicate unit tests. Partly covered by `When reading commit status phase > sees CommitStatus phase changes in both directions without an SCM publish`.
- `changeTransferPoliciesForShas > *` (3 Its) — unit tests of unexported index lookup. Indirectly covered by every spec whose CommitStatus change reaches a CTP.
- `setCommitStatusState > *` (3 Its) — reconciler method unit tests (key/label punctuation matching). Not covered.
- `ChangeTransferPolicy pullRequestName > *` (4 Its) — reconciler method `pullRequestName` (legacy naming). Not covered.
- `tooManyPRsError > *` (2 Its) — unit tests of unexported error type (message format). Not covered.
- `emitPromotionLifecycleEvents > When comparing the previous and current status > emits events only on transitions` (9 Entries) — reconciler method with a fake recorder. Partly covered by `When emitting promotion lifecycle events > emits PromotionStarted, PromotionBlocked, and PromotionCompleted across the promotion flow`.
- `buildHistoryEntry trailer sources > *` (9 Its) — unit tests of unexported function. Partly covered by the history-note specs and `ChangeTransferPolicyHistory Controller` specs.
- `writePromotionHistoryNote merge commit snapshot mismatch > *` (2 Its) — reconciler method on a local bare repo. Not covered (mergeCommitSnapshotMismatch).
- `handlePRFinalizerRemoval early promotion history note > *` (4 Its) — reconciler method with fake client. Partly covered by `When writing promotion history notes at PR finalization > *`.
- `createOrUpdatePullRequest with a merged or terminating PullRequest > *` (3 Its) — reconciler method with fake client. Not covered.
- `commit status description trailers > *` (4 Its) — unit tests of encode/decode/populate helpers. Not covered.
- `restoreActiveCommitSuperseded > decides whether a recorded restore is behind the active tip` (5 Entries) — unit test. Covered by `When no commit status checks are configured > deletes a RestoreActiveCommit whose restore is behind a newer restore`.
- `commitNotInClone > matches only a commit git could not resolve` (5 Entries) — unit test of unexported error classifier. Not covered.
- `skipPullRequestAfterRevert > *` (12 Its) — reconciler method unit tests. Partly covered by `When no commit status checks are configured > does not open a pull request for the dry SHA that was blocked`, `adopts a restore written via git…`, `blocks promotion from a restore written and unblocked only via git…`, `keeps an open pull request for a later proposed dry SHA when active is restored`, and the RestoreActiveCommit specs.
- `setPullRequestState with a not-yet-reconciled successor PR > clears the last-known PullRequest status…` — reconciler method with fake client. Not covered.
- `setPullRequestState with a terminating PullRequest > enqueues the ChangeTransferPolicy only once…` (6 Entries) — reconciler method/enqueue hook. Partly covered by `When handling PR lifecycle and finalizers > *`.
- Helper type `localGitProvider` deleted (only used by deleted unit tests).

### Moved (not changed)
- `emitPromotionLifecycleEvents > ChangeTransferPolicy proposed dry metadata validation` (7 Its, Label e2e) was nested under the deleted unit-test Describe; it is now a top-level `Describe("ChangeTransferPolicy proposed dry metadata validation", Label("e2e"))` with identical setup/steps (the parent's BeforeEach only built a reconciler + fake recorder).

### Replaced white-box steps
- `liveRestoreActiveCommitsForPolicy`, `deleteRestoreActiveCommitsForPolicy`: unexported `changeTransferPolicyNameForRevert(rc)` -> new test helper `changeTransferPolicyNameForRestore(rc)` (same mapping via `utils.ChangeTransferPolicyNameForEnvironment(spec.promotionStrategyRef.name, spec.branch)`).

### Relaxed assertions
- `When using commit status checks > should successfully reconcile the resource`: `Active.CommitStatuses[0].Description == "Waiting for status to be reported"` -> `NotTo(BeEmpty())`.
- `When handling PR lifecycle and finalizers > should keep CTP finalizer on deleting PR while PullRequest reconcile is blocked`: dropped `ready.Message ContainSubstring("cannot close its SCM pull request")`; kept `ContainSubstring(missingGitRepositoryName)` and Status/Reason.
- `proposed dry metadata validation > with activePath > fails reconciliation when the hydrator writes metadata outside activePath`: Ready message exact `Equal(fmt.Sprintf("Reconciliation failed: …"))` -> ContainSubstring of proposed branch, proposed hydrated SHA, metadata path (`apps/app-one/hydrator.metadata`) and the dry SHA from the git note.
- `… > fails reconciliation when metadata is outside activePath and no git note exists`: Ready message exact -> ContainSubstring of proposed branch, proposed hydrated SHA, metadata path.
- `… > without activePath > fails reconciliation when metadata is not at the repository root`: Ready message exact -> ContainSubstring of proposed branch, proposed hydrated SHA, `hydrator.metadata`.
- Same three specs: Event check `Reason == MissingProposedHydratorMetadata && Message == fmt.Sprintf(constants.MissingProposedHydratorMetadataMessage, …)` -> Reason exact + message contains proposed branch, proposed hydrated SHA and metadata path.
- `… > before the hydrator creates the proposed branch > reports the missing proposed branch…`: `ready.Message ContainSubstring("branch may not exist yet")` -> `ContainSubstring(ctp.Spec.ProposedBranch)`; Status/Reason and the no-MissingProposedHydratorMetadata-event check kept.

## changetransferpolicy_labels_test.go

### Deleted specs
- None.

### Replaced white-box steps
- None.

### Relaxed assertions
- `reports Ready=False when the label expression fails to compile`: `Message ContainSubstring("failed to evaluate pull request labels")` + `("failed to compile expression")` -> `Message NotTo(BeEmpty())`; Status=False, Reason=ReconciliationError, no PullRequest kept.
- `reports Ready=False when the label expression fails at evaluation time`: `("failed to evaluate pull request labels")` + `("failed to evaluate expression")` -> `NotTo(BeEmpty())`.
- `reports Ready=False when the label expression returns invalid label names`: `("failed to evaluate pull request labels")` + `("expression returned invalid label names")` + `("must not be empty")` -> `NotTo(BeEmpty())`.

## changetransferpolicyhistory_controller_test.go

### Deleted specs
- `ChangeTransferPolicyHistory Controller > ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate` (7 Entries) — predicate unit test. Partly covered by `ChangeTransferPolicy Controller > When writing promotion history notes at PR finalization > writes a history note on a controller-initiated merge and builds history from it`.
- `ChangeTransferPolicyHistory Controller > restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate > *` (4 Its + 3 Entries) — predicate unit test. Not covered.
- `ChangeTransferPolicyHistory Controller > mapRestoreActiveCommitToChangeTransferPolicyHistories > *` (3 Its) — reconciler method unit test. Not covered.
- `ChangeTransferPolicyHistory Controller > shouldSkipHistoryRecalculation` (6 Entries) — unit test of unexported function. Not covered.

### Replaced white-box steps / Relaxed assertions
- None.

## restoreactivecommit_controller_test.go

### Deleted specs
- None.

### Replaced white-box steps
- `When restoring an active branch > deletes itself when the active tip already carries Promoter-restore-unblocked-at` ("Leaving no RestoreActiveCommit for the policy…" step): unexported `changeTransferPolicyNameForRevert` -> test helper `changeTransferPolicyNameForRestore` (defined in changetransferpolicy_controller_test.go).

### Relaxed assertions
- None. (The `"promotionStrategyRef, branch, and sha are immutable"` checks are kept: the text is the CRD's CEL validation message, enforced by the API server, not by the implementation.)
