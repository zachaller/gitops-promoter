# Porting notes: PromotionStrategy, gate fieldindex/enqueue, test manager, instance ID, Argo CD cache

## promotionstrategy_controller_test.go

### Deleted specs
- `PromotionStrategy Bug Tests > upstreamsPending (linear regression guard) > *` (23 specs: `single preceding environment - truth table coverage` 4 Entries, `blocks when no-op env has unhealthy active commit statuses`, `blocks when merged but commit statuses not passing`, `legacy hydrator (no git notes) > should work correctly without git notes` 3 Entries, `recursive lookback through no-ops > *` 9 Its, `immediate predecessor with real changes > *` 3 Its, `allows when previous env merged newer commit with matching Note.DrySha`, `blocks when previous env merged newer commit but is unhealthy`) — unit tests of unexported buildDAG / upstreamsPending / buildUpstreamSnapshots / getEffectiveHydratedDrySha. Partly covered by `PromotionStrategy Bug Tests > Out-of-order hydration protection > *` (block staging until dev hydrated; unblock on git note only; production may promote older commit when staging moved ahead; block production when staging is no-op but dev not finished) and `re-hydration without a new dry SHA > *`. Recursive no-op lookback and "unhealthy no-op env" truth-table rows are not covered.
- `PromotionStrategy Bug Tests > Enqueue decisions and rate limiting for enqueueOutOfSyncCTPs > *` (14 Its) — reconciler method `enqueueOutOfSyncCTPs` with an in-process EnqueueCTP hook and reconciler field `enqueueThreshold`. Partly covered by `PromotionStrategy Controller > When hydrator notes land without a webhook > should enqueue a noteless sibling CTP after another environment records the note`. Rate limiting / retry chaining / per-PS UID memory not covered.
- `Child creation instance-id label propagation > controller files call StampInstanceIDLabel` (2 Entries) — static AST inspection of the controller's source files. Behaviour (CTPs inherit the PS instance-id label) covered by `Instance ID migration > DefaultToMultiInstall_whenRunbookFollowed`.
- Helper `linearUpstreamsPending` deleted (only used by the deleted unit tests).

### Kept as-is (note)
- `PromotionStrategy Bug Tests > DependentsSuccessfulCommitStatusKey > should remain a stable public API value` — checks an api/v1alpha1 constant, does not touch the implementation; kept.

### Replaced white-box steps
- `When reconciling a resource with active commit status using ArgoCDCommitStatus > ... should successfully reconcile the resource` and `When apps are deployed across multiple clusters > should successfully reconcile the resource across clusters`: unexported controller const `lastTransitionTimeThreshold` -> local test const `argoCDHealthyLastTransitionThreshold = 5 * time.Second` (same value).

### Relaxed assertions
- `When reconciling a resource with only the ordering gate configured > When git repo is not initialized > should fail if we don't set up the git repo`: Ready `Message` ContainSubstring("failed to get SHAs") -> NotTo(BeEmpty()) (Status=False and Reason=ChangeTransferPolicyNotReady kept exact).
- `PromotionStrategy orderCommitStatusRef resolution > hard-fails ... missing DependentsSuccessfulCommitStatus`: Message ContainSubstring("orderCommitStatusRef") + ContainSubstring("was not found") -> ContainSubstring(<orderCommitStatusRef.name>) (Reason=ReconciliationError kept).
- `PromotionStrategy orderCommitStatusRef resolution > hard-fails ... mismatched promotionStrategyRef`: Message ContainSubstring("promotionStrategyRef.name") -> ContainSubstring("other-ps") (the mismatched ref; Reason kept).
- `When reconciling a resource with only the ordering gate configured > When git repo is initialized > should successfully reconcile the resource` (3 places), `> When using ClusterScmProvider > should successfully reconcile the resource using a ClusterScmProvider` (3), `> When git conflict occurs > should successfully reconcile the resource with a git conflict` (3) [Description "Waiting for status to be reported"], `> When active branch has no hydrator metadata > should successfully reconcile the resource with no active dry sha` (3) [Description "<branch> - all dependent environments promoted and successful"]: `Proposed.CommitStatuses` Equal([{Key, Phase, Description}]) -> new helper `psExpectSingleCommitStatusPhase`: exactly one entry, Key and Phase exact, Description non-empty and (for the success records) ContainSubstring(<branch>).
- `Out-of-order hydration protection > should block staging promotion when dev hasn't been hydrated for the same dry commit` and `> should unblock staging when dev receives only a git note (no new commit)`: ordering-gate CommitStatus `Spec.Description` Equal(`Waiting for hydrator on "<dev>" to process dry <sha2[:7]> (currently <sha1[:7]>)`) -> ContainSubstring(testBranchDevelopment) + ContainSubstring(secondDrySha[:7]) (Phase=pending kept).

## fieldindex_test.go — FILE DELETED
- `GateCommitStatusKinds > discovers PromotionStrategyRef gate types from the scheme` — unit test of controller-package function. Not covered.
- `PromotionStrategyRefName > returns the referenced PromotionStrategy name for a gate`, `> returns empty for non-gate types` — unit tests. Not covered.

## enqueue_test.go — FILE DELETED
- `EnqueueCommitStatusGatesForPromotionStrategy > returns reconcile requests for matching gates` (6 Entries) and 4 Its (`returns nil when no gates match…`, `scopes results to the PromotionStrategy namespace`, `returns reconcile requests for multiple matching gates`, `returns nil when listing gates fails`) — unit tests of a controller function over a fake client. Indirectly covered by the gate controller specs (gates re-evaluated when their PromotionStrategy changes).

## cache_application_crd_test.go — FILE DELETED
- `WithArgoCDApplicationIfInstalled > lists Application unfiltered when the CRD is installed on the host cluster`, `> omits Application and still builds a cache when the CRD is absent` — unit tests of the implementation's internal/cache options. Not covered (the harness always installs the Argo CD CRD; starting the implementation without it is not exercised).

## instanceid_gate_added_test.go — FILE DELETED
- `Gate commit-status managers stay in sync with instance-id partitioning > partitions every discovered gate kind`, `> derives a parent-gate CommitStatus label key for every discovered gate kind` — unit tests of internal/cache + controller GateCommitStatusKinds. Partly covered by `Instance ID migration > DefaultToMultiInstall_whenRunbookFollowed` (Timed/Git/WebRequest/Scheduled gates and their CommitStatuses carry the wave-0 label after migration; ArgoCDCommitStatus root labeled).

## test_manager_test.go — FILE DELETED
- No specs. Defined `startPartitionedManager` (in-process multicluster manager); its only user (instanceid_migration_test.go) now uses `startExtraImpl`.

## instanceid_drift_test.go

### Replaced white-box steps
- `patchControllerConfigurationInstanceID`: comment only — `waitForCachedControllerInstanceID` now waits on settingsMgr, which reads the API server directly (it no longer proves the implementation's cache has the new value).

### Relaxed assertions
- `expectReadyFalseOnInstanceIDDrift` (all 13 Entries of `When ControllerConfiguration.spec.instanceID drifts from bootstrap > sets Ready=False on reconciled resources`): Ready `Message` ContainSubstring("drifted since startup") -> ContainSubstring("wave-0") (the live instance ID). Status=False kept.

## instanceid_migration_test.go

### Replaced white-box steps (`Instance ID migration > DefaultToMultiInstall_whenRunbookFollowed`)
- Separate envtest (`createAndStartTestEnv` in BeforeAll, `migEnv.Stop()` in AfterAll) -> the main cluster; `migClient = k8sClient`; AfterAll removed.
- `migClient.Create(controllerConfigurationForTests())` + `startPartitionedManager(migCfg, "default", nil)` -> removed: the running main implementation (ControllerConfiguration in "default", instanceID unset) is the pre-migration install.
- `cancelDefault()` before relabeling -> removed: the main implementation keeps running; relabeled objects leave its (unlabeled) partition.
- Patch "default" ControllerConfiguration `spec.instanceID=wave-0` + `startPartitionedManager(migCfg, "default", &wave0)` -> `ensureNamespace("instance-id-migration-wave-0")`, create a ControllerConfiguration there (controllerConfigurationForTests with spec.instanceID=wave-0; deleted via DeferCleanup), `startExtraImpl(ctx, "instance-id-migration-wave-0")` (stopped via defer).
- All objects still created in "default"; all assertions unchanged.

## Lead follow-up: instanceid_drift_test.go deleted

The 13-entry table "When ControllerConfiguration.spec.instanceID drifts from bootstrap > sets Ready=False on
reconciled resources" patched the main implementation's ControllerConfiguration (`default`). In the original
binary a drifted instance ID makes the ControllerConfiguration controller shut the process down, so the main
implementation would exit and the Ready=False state is only observable in a race window before exit. The
in-process suite never saw this because its manager had no shutdown hook. The observable behaviour (the
process exits on drift, keeps running otherwise) is covered by the rewritten instanceID drift specs in
controllerconfiguration_controller_test.go, which run their own implementation copies.

## instanceid_migration_test.go — test race fixed (no assertion or logic change)
- `patchInstanceIDLabel` took its merge-patch base *before* re-reading the object, so the patch carried the fresh
  `resourceVersion` and failed with a 409 Conflict whenever the controller wrote the object between the helper's
  Get and Patch. The base is now taken after the Get, so the patch holds only the label. The original in-process
  test has the same latent race. Against the original binary the spec passed 6/6 before the fix. Against the
  Rust rewrite, which writes the gate object in that window more often, it failed 1 run in 3. Found in the
  Rust conformance run.
