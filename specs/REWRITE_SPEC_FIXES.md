# Spec fixes from spec-gaps.txt

All edits are under specs/. Rule IDs were not renumbered. New rules are sub-bullets or appended at the end of a section. speccheck result: 67 specs, 0 problems.

Priority key: P1 = confirmed error or contradiction. P2 = held-out test helper signatures. P3 = divergence or ambiguity raised by both rewrites. P4 = quick single-rewriter item.

## internal.controller--webrequestcommitstatus (webrequestcommitstatus_controller.go)
- B1 (P1): `defer utils.HandleReconciliationResult(...)` must be called directly. A closure disables recover(). Checked lines 87-89 and utils.go:425.
- Notes (P1): new "Original behaviour:" bullet: the original closure disables panic recovery.
- B13 (P4): MakingHTTPRequest is a literal; there is no constant.
- B17 (P3): pinned the order: render → SCM check → NewRequestWithContext → headers → auth (`failed to apply authentication: %w`) → redirect wrapper → timeout ctx → Do. OAuth2 runs under the reconcile ctx.
- B17.1 (P4): a nil httpClient has no fallback.
- B19 (P3): a nil secretRef is dereferenced; a rewrite MAY return an error instead. Checked getAuthSecret.
- B21 (P3): port detection uses `(&url.URL{Host: configured}).Port()`; pinned which value fills each %q. Checked checkHostAllowed and hostMatches.
- B22 (P3): pinned the check order, the previous hop (`via[len(via)-1]`), and Redacted() in %q.
- B24 (P4): a non-nil pointer to a nil publishTo is passed through.
- B26 (P4): use the promoterv1alpha1 access label constants.

## internal.controller--promotionstrategy (promotionstrategy_controller.go, CRD listType=map)
- B16 (P1): keys are not deduplicated; a duplicate key makes the apply fail with the B18 error.
- B25 (P1): rewritten. There is no special case for a single CTP; it enqueues only via the note-missing clause. This removes the contradiction with EX6.
- B19 (P3): no event on NotFound; added the List error text.
- B27 (P3, new): a never-enqueued state counts as not recent; retry ticks enqueue unconditionally; disagreements are compared by value.
- Notes (P2): signatures for promotionStrategyResource, declareDependentsSuccessfulGate and createDependentsSuccessfulCommitStatus.
- Notes (P1/P3): "Original behaviour:" bullets for the deferred closure (rewrite MAY add its own recover), the missing dedup, and the sweep timer that is never stopped.

## internal.controller--pullrequest (pullrequest_controller.go 234-845)
- B34 (P1): rewritten to agree with B5/B8. At most one explicit write; the deferred status apply is excluded and runs even after Delete or release.
- Concepts (P3): Finalized does not check the deletion timestamp.
- B5/B7 (P3): where the wrap is added; B7's second RemoveReadyCondition is unconditional.
- B6.4/B14.3 (P3): mergedTargetSha is assigned unconditionally, and why the CEL rule stays safe.
- B15 (P4): exact `Pull Request %s updated` literal.
- B27 (P4): `<name>` = scmProvider.GetName().
- B29 (P4): predicate.Funcs defaults apply; (b) has no type assertion.
- E2 (P3): call-site wraps and the double wraps (create/URL, merge/trailer); labels are not re-wrapped.
- E3 (P3): Details.Kind is the plural resource, found via errors.As.
- Notes (P2): signatures for pullRequestResources, triggerPRReconcile, setPullRequestRequeueDuration and retainPullRequest.

## internal.controller--changetransferpolicy (changetransferpolicy_controller.go)
- B13 (P1): the .spec.sha index is registered by the PromotionStrategy SetupWithManager; a List error leaves the slice unchanged.
- B15 (P3): only five fields are copied (no externallyMergedOrClosed); added the List error text.
- B32 (P4): no UTC conversion.
- B33 (P3): step 4 always has the PS key (nil pointer when absent); step 6 sets trailers even when empty.
- B40 (P4): an empty labels slice serializes like nil (applyconfig omitempty).
- B44 (P3): returns true together with the error when the removal Update fails.
- B51 (P3): the getPromotionStrategy wrap followed by Reconcile's prefix.
- B53 (P3): re-applies the cached List copy; signature pinned; autoMerge is dereferenced without a nil check.
- Notes (P1/P2): "Original behaviour:" bullets for cache staleness and the unguarded Recorder. Helper signatures: expectEventEmitted, hasEventWithReason, hasEventWithReasonAndMessage, changeTransferPolicyResources, deleteRestoreActiveCommitsForPolicy, fetchPromotionHistoryNote, healthCheckCSKey.

## internal.controller--restoreactivecommit (restoreactivecommit_controller.go 82-420, git.go:1917)
- B3.1/B3.4, B8, B9, B12.2, B14 (P3): error wraps, immediate return, RemoveClone deferred before CloneRepo, the sha is never empty.
- B12.4 (P3): the event is emitted whenever UnblockRestore returns true, including when the stamp already exists.
- B15 (P4): Funcs defaults. Literals (P4): only RestoreAlreadyReleased has constants.
- Notes (P2): signatures for clearRevertBlockEnvironment and promotionStrategyForRestore.

## internal.controller--controllerconfiguration
- Notes (P2): signature for loadShippedControllerConfigurationForTests (controllerconfiguration_controller_test.go:400).

## internal.controller--argocdcommitstatus (argocdcommitstatus_controller.go 180-600, git.go:639)
- B2, B5, B7, B8, B9 (P3): the instance-ID error is unwrapped; %v selector; unknown environments sort first; exact ls-remote error chain; missing-key error; map iteration order is unspecified.
- B10 (P3): forces pending, including over failure.
- B18 (P4): a failed type assertion returns true; only the first matching ACS is enqueued.
- Notes (P2): `//go:embed testdata/ArgoCDCommitStatus.yaml var testArgoCDCommitStatusYAML string`.

## internal.controller--scheduledcommitstatus (scheduledcommitstatus_controller.go 65-520)
- B2/B3 (P3): exact error texts.
- B3a (new, P3): processEnvironments wraps and their inner texts.
- B15 (P4): two separate structs with equal content.
- B17 (P3): inactive allow starts are not candidates.
- B19 (new, P3): tz "" means UTC; validation order; Duration.String(); minute truncation; returned times use the window's location.
- EX11 (P4): filled in Active.Allow.

## internal.controller--dependentssuccessfulcommitstatus (controller 100-610)
- B2, B4, B6, B10, B11, B16, B17, B19 (P3): exact texts and wraps; status is reset only after validation; roots get a non-nil empty slice; self is excluded; no memoisation; do not use UpsertCommitStatus; nil publishTo; order of the render/parse/apply errors; cleanup wraps.

## internal.controller--changetransferpolicyhistory (calculateHistory 378-436, 639, 659)
- B10, B12, B14 (P3): the prefetch uses commit-message GetTrailers; Key = key; a `-phase` remainder gives an empty key.
- Notes: "Original behaviour:" bullet: an empty key is extracted even though the CRD sets Key MinLength=1.

## internal.controller--commitstatus (commitstatus_controller.go 85-290)
- B2, B6, B7, B8 (P3): wraps; a nil provider gives `%!w(<nil>)`; Fake is unwrapped; a nil GitHub is dereferenced (panic, recovered); an empty oldSha is used as is; list error texts.

## internal.controller--scmprovider, internal.controller--clusterscmprovider
- Concepts (P4): the kind is compared literally. B7/B8 (P3): the wrap prefixes are added in Reconcile.

## internal.controller--core (fieldindex.go, finalizer_utils.go, event_utils.go)
- B2, B4, B6, B13, B16 (P3/P4): skip items that are not client.Object; AddToScheme panics via Must; struct-only reads; no per-Secret wrap; sorting in place is equivalent to sorting a copy.
- L2 (P4): event types are the literals "Normal" and "Warning".

## internal.webrequest (state.go, environments.go, reconcile.go)
- B42.1 / B51.1 (P3, divergence): with no previous entry or context, the previous Phase is "" (not pending). Only a non-nil context with an empty PhasePerBranch gives aggregatePhase = pending.
- B21.1 (P3): check order and per-field error prefixes for the per-branch object; every error path returns pending and a nil map.
- B34 (P4): headers render in map order, so which failing header is reported is unspecified.
- B41 (P3): starts from a non-nil empty slice; repositoryRefName = ps.Spec.RepositoryReference.Name for every emit.
- B43 (P3): ReportOn is compared literally to "proposed"; "" never skips (the CRD default covers it).

## internal.scms.azuredevops (pullrequest.go, commit_status.go, SDK connection.go)
- PR preamble (P3, divergence): per-method step order (lookup/parse/NewClient; labels parse first). FindOpen and Create dereference a nil pullRequestId and panic; nothing is skipped. A rewrite MAY return an error but MUST NOT skip ahead.
- B11 (P3): id, state and context in the response are dereferenced without nil checks.
- B2 (P3): the SDK constructors lowercase BaseUrl and trim the trailing slash; use them.

## internal.apiserver (index.go:321)
- B25 (P3, divergence): the provider-kind match is literal; "" matches neither kind (unlike B18).

## internal.scms.gitea (commit_status.go, pullrequest.go)
- B6 (P3, divergence): GitRepository lookup comes before phase mapping; the phase error is unwrapped.
- B7 (P3, divergence): a nil PR with a nil error panics; a rewrite MAY return an error but must not treat it as success.

## internal.scms.gitlab (pullrequest.go)
- B12 (P3, divergence): a nil MR with a nil error panics; same MAY clause as gitea.
- B17 (P3): slices.Clone semantics (nil stays nil).
- B23 (P3): there is no NextPage==0 guard; a rewrite MAY add one.

## internal.scms.bitbucket_datacenter (pullrequest.go)
- PR preamble (P3, divergence): lookup → ID parse → HTTP. GetUrl does not parse; the label methods do no lookup.

## internal.utils (utils.go 30-215, 425-580)
- B42 (P3): `<Kind>` is the client-filled GVK Kind; a rewrite MAY use ScmProviderRef.Kind (same result whenever TypeMeta is set).
- B28.1 (P3): the event condition (computed vs server-returned via slice aliasing) is equivalent in Status, Reason and Message.

## internal.utils.ordercommitstatusgate (resolve.go)
- E1 (P3): a fresh error with no %w; IsNotFound is false; the group/kind are as written.

## internal.scms.fake (pullrequest.go)
- B6 (P3): ls-remote runs with dir ""; errors are unwrapped; a temp-dir failure is an error, not a panic.
- B11 (P3): exact panic string.
- B12 (P3): stderr goes in via %s; start-failure wrap; stdout is returned untrimmed.
- B20 (P3): the key is computed before the lock; GitRepository wrap; slices.Clone.

## internal.webhookreceiver (server.go:172-345)
- B7 (P4): a nil enqueueCTP is skipped and still counts as found; the response is 204.

## cmd (cmd/main.go; controller-runtime config.go; pflag flag.go)
- B2 (P3): no Long/Run/SilenceUsage/SilenceErrors on root.
- B10 (P3): registration order; `(default [])` appears only for tls-curve-preferences (pflag zero-value rule).
- B14 (P3) + Notes "Original behaviour:": GetConfigOrDie ignores --kubeconfig and the overrides; only the namespace uses them.

## cmd.demo (demo.go, install.go:69, copy_app.go, promoter_crds.go)
- B50.1 (P3): GetContents error and response are discarded; any failure falls through to CreateFile.
- Notes (P3): "Original behaviour:" PrivateKey is never set in Replacements; PatchControllerConfiguration runs twice.

## hack.celcost (main.go walk, code)
- B4 (P3): a warning does not stop the recursion. B7 (P3): code("") is the empty string with no backticks.

## test.utils (test/utils/utils.go:52)
- B1 (P3): the command string includes Args[0]; string(output).

## test.scmserver.cmd (main.go:110-130)
- B2 (P3): Shutdown is deferred only after a successful Start, with WithoutCancel; exact log calls and attributes; the CA check is len(CAPEM())>0.

## api.v1alpha1
- Intro (P3): which files have the copyright header; not normative.
- Notes (P3): "Original behaviour:" the `object:root:false` typo, and DSCS omitzero on metadata/status. The init() form was already covered by B4.

## Skipped feedback (and why)
- Azure commit status context in test.scmserver; scmserver S4 locking; CTP B35 minimal subject: already fixed, per the task.
- Logging wording and log levels (fake B9/S1, cmd B11 log text, webhookreceiver B8 logger source): the specs leave these free.
- Harness and process notes (slot starvation, flock fd, make generate order, blindness notes, build collisions): not spec content.
- test.scmserver long-prose items (Reset ID counters, B-GT1 vs docs, B-RL2 header formats): long, and the task allows skipping them.
- view2ts items, simulator/simulatortypes items, bitbucket_cloud `<%T>` placeholders, azuredevops B12/B18-B20 metrics codes, gitea B11/B15/B17, apiserver B5/B7/B12/B22/B23/B24/B26/B34/B40/B51, utils B4/B14/B27.2/B73/B77, ocsg B3/B4: single-rewriter and lower value, or they would need long new prose; not checked for lack of time.
- forgejo B1 field-name typo: it exists only in the API block, which mirrors the code.
- DSCS/CTP B22 predicate difference: stylistic.

## Round 2 (main @ e4bc2f3): fixes applied after all round-2 rewrites passed

Every round-2 rewrite had already passed, so these edits are clarifications and corrections. No re-run was needed.
- internal.controller--webrequestcommitstatus B21 (P1): the spec said a bare IPv6 literal has no port, but
  `(&url.URL{Host: "::1"}).Port()` returns `"1"`. It now says only bracketed literals behave as described.
- internal.controller--gitcommitstatus EX8 (P1): the direct reconciler must use `managerClient`, as the test
  does. The plain `k8sClient` lacks the controller-owner-UID index that B11 lists by.
- internal.controller--gitcommitstatus Notes (P3): a test PromotionStrategy needs its DependentsSuccessful gate.
  The API field comments (pending phase, nil ExpressionResult) do not match the behaviour; follow the spec.
- internal.controller--timedcommitstatus B9 (P3): `CommitStatusKey()` is Deprecated in the API but still used,
  with `//nolint:staticcheck`. Literals table: the retired L5 is listed.
- internal.controller--promotionstrategy B5 (P3): a PS whose gate is missing recovers only through rate-limited
  retries or later PS/CTP events, because the controller does not watch the gate kind.
- webrequestsimulator.internal.simulate B3 and simulatortypes B2 (P1): the two A5r2 rewrites diverged here.
  The simulator copies `Body` unchanged; JSON-decoding string bodies is the real controller's behaviour, not
  the simulator's.
