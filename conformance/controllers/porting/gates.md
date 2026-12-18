# Porting notes: gate CommitStatus controllers, CommitStatus, ControllerConfiguration, GitRepository, (Cluster)ScmProvider, finalizer helpers

General: the "should unmarshal the X resource" testdata specs are kept unchanged in every file (they check the
testdata against the API types and do not involve the implementation). CRD/CEL validation messages
(`commitstatus_`, `controllerconfiguration_`, `clusterscmprovider_`, `scmprovider_`) are kept exact: they
come from the CRDs the harness installs from config/crd/bases, not from the implementation.

## gitcommitstatus_controller_test.go

### Deleted specs
- `GitCommitStatus Controller > Basic Expression Evaluation > requeues after the configured requeue duration` — constructed `GitCommitStatusReconciler` over `managerClient` and asserted `Reconcile`'s `RequeueAfter`. Black-box equivalent would need to wait out the shipped 5m requeue. Not covered.
- `gitCommitStatusPromotionStrategyPredicate > *` (9 Its) — predicate unit tests. Partly covered by `Active vs Proposed SHA Validation`, `Revert Detection Flow` and `Promotion Gating via GitCommitStatus` (they need the controller to react to hydrated SHA changes).

### Relaxed assertions
- `Basic Expression Evaluation > should evaluate the active commit and report success`: CommitStatusPhaseChanged event message `"to success"` -> contains `"success"` (the phase).
- `Invalid Expression > should report failure with compilation error message`: Ready message contains `"failed to evaluate expression"` -> non-empty (Ready=False still asserted).

## argocdcommitstatus_controller_test.go

No deleted specs, no white-box steps.

### Relaxed assertions
- `When reconciling a resource > should fail if the application's SyncSource.TargetBranch is empty`: Ready message contains `"spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision"` -> contains the Application name `"test-app"`.
- `should work with applications that use spec.source instead of spec.sourceHydrator`: CommitStatusPhaseChanged event message `"to success"` -> contains `"success"`.
- `should reconcile successfully after PromotionStrategy is created following an initial missing-reference failure`: Ready message contains `"failed to get PromotionStrategy object"` -> contains the PromotionStrategy name `psName` (Ready=False still asserted).

### Kept as-is (flag)
- `When multiple applications provide nondeterministic branch ordering > should produce a deterministic, sorted branch list…`: keeps `MatchRegexp("env/argocd/east.*env/argocd/north.*env/argocd/west")` on the Ready message (ordering of branch names) and `Equal(firstErrorMessage)` (message stable across reconciles). Both compare the implementation's text to itself / to branch ordering, not to fixed wording.

## dependentssuccessfulcommitstatus_controller_test.go

### Deleted specs
- `DAG URL template helpers > buildDependsOnQuery > *` (3 Its) — unit tests of unexported function. Covered by `should render url.template onto per-environment CommitStatuses` (checks `?env=` query on staging).
- `resolveDependentEnvironments > *` (3 Its) — unit tests of unexported function. Partly covered by `should infer a linear dependency chain when spec.environments is empty` and the explicit-dependsOn specs.
- `DAG graph logic > buildDAG > *` (2 Its), `> validateDAG > *` (5 Its) — unit tests. Covered by `should set Ready=False when dependsOn references an unknown branch` and `should set Ready=False when the dependency graph contains a cycle`; duplicate-branch / diamond / self-cycle not covered.
- `DAG graph logic > checkCommitStatusesPassing > *` (4 Its) — unit tests of pending-reason wording. Not covered.
- `DAG graph logic > upstreamsPending > *` (21 Its) — unit tests of unexported function. Partly covered by the kept specs (root environment success, mirrored gate fields); detailed pending/ready decisions and reasons not covered here.
- `DAG graph logic > buildUpstreamSnapshots > *` (1 It) — unit test. Not covered.
- `dependentsSuccessfulCommitStatusPromotionStrategyPredicate > *` (9 Its) — predicate unit tests. Partly covered by `should cleanup orphaned CommitStatus resources when environments are removed` (reacts to spec change).
- Helpers `dagEnvs`, `dagEnvStatus`, `dagEnvStatusWithNote` deleted (only used by the deleted unit tests).

### Relaxed assertions
- `When reconciling against a PromotionStrategy > should infer a linear dependency chain when spec.environments is empty`: CommitStatusPhaseChanged event message `"to success"` -> contains `"success"`.
- `… > should set Ready=False when dependsOn references an unknown branch`: Ready message contains `depends on unknown branch "environment/ghost"` -> contains `"environment/ghost"`.

## scheduledcommitstatus_controller_test.go

### Deleted specs
- `mergeWindows > *` (11 Its) — unit tests of unexported `mergeWindows`/`evaluateWindows`. Partly covered by `Inside Allow Window`, `Exclusion-Only Mode`, `Exclusion Overrides Allow Window` (global/local merge not covered).
- `evaluateWindows > window evaluation logic` (8 Entries) and 7 Its (invalid cron, nextTransition, frequent crons, timezones) — unit tests. Partly covered by the same three specs; invalid cron / timezone / nextTransition not covered.
- `scheduledCommitStatusPromotionStrategyPredicate > *` (9 Its) — predicate unit tests. Not covered.

No relaxed assertions (Ready message in `Branch Mismatch` already only checks the branch name).

## timedcommitstatus_controller_test.go

### Deleted specs
- `timedCommitStatusPromotionStrategyPredicate > *` (9 Its) — predicate unit tests. Partly covered by `Time Gate Transition with Open PR` and `Environment Cleanup`.

### Relaxed assertions
- `Time Requirement Not Met > should report pending status when time requirement is not met` and `Time-Based Gate Not Met (Long Duration) > should report pending status…`: CommitStatus description contains `"duration gate to complete on " + branch` -> contains the branch (the separate check for the duration string is kept).
- `Time-Based Gate Met > should report success status…`: CommitStatus description contains `"Time-based gate requirement met"` -> non-empty.
- `Time Gate Transition with Open PR > should trigger ChangeTransferPolicy reconciliation…`: CommitStatusPhaseChanged event message `"changed from pending to success"` -> contains `"success"`.

## commitstatus_controller_test.go

### Deleted specs
- `commitStatusAlreadyPublished > *` (4 Its) — unit tests of unexported function. Not covered.

## controllerconfiguration_controller_test.go

`loadShippedControllerConfigurationForTests` deleted (now in harness_test.go).

### Deleted specs
- `When reconciling a resource > should successfully reconcile the resource` — only called `ControllerConfigurationReconciler.Reconcile` for a non-shipped name (a no-op). Covered by `When spec.instanceID drifts from startup > no-ops when the shipped ControllerConfiguration does not exist`.
- `When spec.metrics.labels.gitRepository is set > applies the setting to recorded metrics` — called `metrics.RecordGitOperation` and read the in-process Prometheus registry. Not covered (no metrics endpoint in the process contract).
- `When HandleReconciliationResult repeats an unchanged reconcile > leaves resourceVersion alone…` — unit test of `utils.HandleReconciliationResult`. Not covered.

### Replaced white-box steps
- `When spec.instanceID drifts from startup > *` (6 Its): each spec constructed a `ControllerConfigurationReconciler` with `StartupInstanceID` and a counting `Shutdown` hook, patched the main `default/promoter-controller-configuration`, called `Reconcile`, and counted shutdowns. Now each spec creates the shipped ControllerConfiguration with the startup `spec.instanceID` in a spec-private namespace (`ccdrift-*`), starts a copy of the implementation there (new helper `startInstanceIDDriftImpl`: like `startExtraImpl` but returns the `*implProcess`, waits for the copy's webhook port), patches `spec.instanceID` as before, and asserts shutdown = the process exits (`Eventually(p.exited, EventuallyTimeout)`), no shutdown = `Consistently(not exited, 10s)`.
  - "same non-empty value": the CC is created with `wave-0` and patched to `wave-0` (no-op), as before.
  - "no-ops when the shipped ControllerConfiguration does not exist": instead of `Reconcile` requests for `default/other-config` and `other-namespace/<shipped name>`, the spec creates a CC named `other-config` in the copy's namespace and a CC with the shipped name in another namespace (`ccdrift-other-namespace`), both with `instanceID: wave-0`, and asserts the copy keeps running.

## gitrepository_controller_test.go

Unchanged (all specs black-box).

## scmprovider_controller_test.go

### Deleted specs
- `ScmProvider Controller > When the Secret finalizer update fails during ScmProvider deletion > keeps the ScmProvider around until the Secret finalizer removal actually succeeds` — called `ScmProviderReconciler.handleFinalizer` against a fake client with an injected Secret-patch failure. No black-box way to inject the failure. Not covered (happy path covered by `When secretRef is changed to a different Secret`).

## clusterscmprovider_controller_test.go

### Deleted specs
- `ClusterScmProvider azureDevOps.workloadIdentity validation > resolves workloadIdentity without a secret` — called `utils.GetScmProviderAndSecretFromRepositoryReference` in-process. Not covered.
- `ClusterScmProvider azureDevOps.workloadIdentity validation > reports a missing secretRef for providers that need a secret` — same internal function, asserted its error text. Not covered.

## finalizer_utils_test.go — file deleted
- `removeUnreferencedSecretFinalizers > keeps cleaning up the other Secrets when one update fails` — unit test of unexported function with a fake client. Not covered.

## finalizer_secret_cache_test.go — file deleted
- `Secret finalizer writes through the key-filtered cache > adds the finalizer without dropping non-promoter data keys` and `> removes the finalizer without dropping non-promoter data keys` — called unexported `ensureSecretFinalizerForProvider`/`removeSecretFinalizerForProvider` through an in-process cache built with `promotercache.OptionsForInstanceID`. Not covered (the `When secretRef is changed…` specs check the finalizer but not that unrelated Secret data keys survive).

## Lead follow-up after calibration run 1 (original binary: 260/261)

- argocdcommitstatus_controller_test.go, "When multiple applications provide nondeterministic branch ordering >
  should produce a deterministic, sorted branch list across multiple reconciliations": the original pointed a
  Fake GitRepository at the in-process git server (port 5001+N), where the repository existed without the
  environment branches, so ls-remote failed with "missing branches: [...]" listing them. Nothing listens on that
  port in the black-box suite, so the error never named the branches. The Secret, ScmProvider and GitRepository
  now come from scmTarget (an empty repository on the scmserver) and the Applications' repoURL is that
  repository's clone URL. Same logic and assertions; passes against the original.
