# Spec sync with main (559b254 → e4bc2f3)

103 upstream commits were merged into this branch. Six agents updated the specs of every unit whose source or tests changed, reading the diff and commit messages; `go run ./hack/speccheck specs/*.spec.md` reports 0 problems afterwards. Per-area changelogs follow (commit hashes are upstream main).

## Spec sync changelog: api

## specs/api.v1alpha1.spec.md
- `CommitStatusSelector.Key` and `ChangeRequestPolicyCommitStatusPhase.Key` markers now carry the anchored, backtick-quoted pattern `^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$` (verbatim). Added B22 (key validation, accepted and rejected examples, key used unchanged as the commit-status label value). Driven by aa40a13 fix(api)!: match commit status keys exactly and require valid label values (#2551).
- WebRequestCommitStatus: replaced `LastRequestTime`/`LastResponseStatusCode` on `WebRequestCommitStatusEnvironmentStatus` and `WebRequestCommitStatusPromotionStrategyContextStatus` with `LastRequest WebRequestCommitStatusLastRequest`; added the new type `WebRequestCommitStatusLastRequest` (Method, URL, Time, ResponseStatusCode) verbatim; updated the delivery-semantics doc comment (`LastRequest.Time`). Added B23. Driven by de7bc8e feat(api)!: WebRequestCommitStatus add rendered httpRequest.urlTemplate to status (#2239).
- Checked mechanically: every `// file:` block now matches api/v1alpha1/*.go exactly, apart from function bodies, package/import lines and the copyright headers.

## specs/applyconfiguration.api.v1alpha1.spec.md
- Added the generated file `applyconfiguration/api/v1alpha1/webrequestcommitstatuslastrequest.go` (de7bc8e).

## specs/applyconfiguration.spec.md, specs/applyconfiguration.internal.spec.md, specs/api.view.v1alpha1.spec.md
- No change needed. utils.go, internal.go and zz_generated.openapi.go content changed (de7bc8e, aa40a13), but the file lists and the generator (controller-gen v0.23.0) are the same.

## specs/cmd.spec.md
- B17 reconciler table: `CommitStatusReconciler` and the Timed, Git, WebRequest and Scheduled gate reconcilers no longer get `EnqueueCTP`. Only PromotionStrategy and the webhook receiver get the CTP enqueue function. Driven by 77c7309 feat(ctp): watch CommitStatuses directly instead of waiting to be woken (#2454).

## specs/internal.cache.spec.md
- B10/B11: Argo CD Application ByObject entries (on the host when installed, and on provider clusters) now have `Transform: ctrlcache.TransformStripManagedFields()`. B11 now states the new test assertion. Added B16. Driven by e2c3c8b perf(cache): strip managedFields from Argo CD Application informers (#2351).

## specs/internal.settings.spec.md
- B1: cached reads use `client.UnsafeDisableDeepCopy`. B2: `GetInstanceID` returns a copied pointer (nil stays nil). B3: the WorkQueue is returned as a deep copy. Added S2, the read-only contract for the cache-shared object. Driven by 924dd69 perf(settings): read the ControllerConfiguration from the cache without a deep copy (#2350).

## libs: spec sync changelog (559b254..origin/main)

## specs/internal.utils.spec.md
- Added internal/utils/ownerindex.go (implements) and ownerindex_test.go (tests); API: ControllerOwnerUIDField const, ControllerOwnerUIDIndexValues, RegisterControllerOwnerUIDFieldIndex; new rules B58 (index values) and B59 (register once per (indexer, type), error wrapping); S1/X4 updated. -- 34596c3 perf: list orphaned CommitStatuses and CTPs by controller owner index
- B55 CleanupOrphanedCommitStatuses now lists with MatchingFields{ControllerOwnerUIDField: owner UID} plus the gate label; unlabeled children stay. -- 34596c3
- New B9 + API for PullRequestName / LegacyPullRequestName (SCM owner/repo order, hash over "<GitRepository name>:<proposed>:<active>", legacy = KubeSafeUniqueName(GetPullRequestName)), error `unsupported git repository type`; literals/E1. -- f690f4b fix(pullrequest): give each promotion its own PullRequest name
- B4 KubeSafeLabel trims trailing as well as leading '-' (examples). -- fa97f64 fix(utils): trim trailing hyphens in KubeSafeLabel
- B23/B27/B28.1: Ready lastTransitionTime preserved from *previousReady when Status unchanged; Ready replaced exactly (remove then set); event reads the computed copy. -- a405ace perf: preserve Ready lastTransitionTime when the status does not change
- Removed EnqueueChangeTransferPolicies (API + B14). -- 77c7309 feat(ctp): watch CommitStatuses directly instead of waiting to be woken
- GetEnvironmentByBranch now takes *PromotionStrategy (API + B10). -- 7f4f137 perf(argocdcommitstatus): stop serializing Application events behind gate status writes

## specs/internal.git.spec.md
- API: exported TrackingRef; Concepts: branches always read by full refs/remotes/origin/<b> (tag shadowing); B11 / B35 fetch with --no-tags; B12 rev-parse --verify refs/remotes/origin/<b>; B24/B26/B27/B45 use full tracking refs; tag-safety statements. -- 4917c2f fix(git): read branches by their remote-tracking ref, and fetch no tags
- B13 LsRemote: ls-remote of full refs/heads/<b> refs, exact-match filtering, missing-branch error from unmatched refs; removed "could not parse line" error. -- e521122 fix(git): match branches exactly in LsRemote
- API SanitizeReferences + new B59 (Sha / RepoURL validation rules); B20 GetShaMetadataFromFile sanitizes References; literals, S2. -- d664e4d fix(ctp): drop invalid ref fields

## specs/test.scmserver.spec.md
- GitHub forks: CreateRepoRequest.ForkOf, RepoInfo.ForkOf, fork validation errors (B10), B11a (branch copy, default branch, delete re-parents), repo JSON `fork`, new B-GH8 head-filter resolution over the fork network (bare head ignored); Concepts; quirks helper signatures in Notes. -- 201cdeb fix: stop the PR create/close loop on GitHub forks owned by the parent's owner
- Archiving: ArchiveRequest type, AdminClient.SetArchived, PUT /api/repos/{id}/archived route, RepoInfo.Archived, `archived` in GitHub/GitLab/Gitea/BBDC repo JSON, new B-ARCH1..7 (per-provider refusals, git receive-pack 403, BBDC open-PR rule, provider-observable results). -- e4bc2f3 fix(pullrequest): finish deletion when the repository is archived
- EX3 rewritten: raw PATCH completed stays active; Azure provider Merge now waits for completion / errors on async failure. -- 0214d7a fix(azuredevops): wait for a pull request to complete before reporting it merged
- Notes: contract scenario FindOpen beyond a page of newer PRs. -- d88a20a fix(scms): page through open pull requests in Gitea and Forgejo FindOpen
- (No spec change needed: 85bdf23 test-only Eventually on delivery log; 05e22eb Dockerfile alpine 3.25.)

## specs/test.e2e.spec.md
- B9: Azure required-status path explained (synchronous refusal; async-failure alternative now errors from Merge after waiting). -- 0214d7a

## scms spec sync (559b254..origin/main)

## specs/internal.scms.spec.md
- Copied the new `Get` doc comment on `PullRequestProvider` verbatim. B3.3 now says that an open PR the SCM can neither merge nor close (archived repo/project: GitHub, GitLab) MUST be reported as Closed, and that Gitea/Forgejo report it as Open. (e4bc2f3 fix(pullrequest): finish deletion when the repository is archived)
- B3.4 now says Azure DevOps returns the merge SHA after waiting. The stale `MergeResult` doc comment is kept verbatim and the rule says so. (0214d7a fix(azuredevops): wait for a pull request to complete before reporting it merged)

## specs/internal.scms.azuredevops.spec.md
- Added `pullrequest_merge_test.go` to tests.
- API: `completionTimeout`/`completionPollInterval` consts, the `azdoPullRequestGetter` interface and `waitForCompletion`.
- B20: Merge now waits for completion (30s timeout, 1s poll), returns its error unchanged and returns `MergeResult{CommitSHA}`. New B27 gives the full poll algorithm and exact error strings. New EX4 table matches the test cases. (0214d7a)

## specs/internal.scms.bitbucket_cloud.spec.md
- Added `utils_test.go` to tests. B5: `parseErrorStatusCode` returns `UnexpectedResponseStatusError.StatusCode` (unwrapping with errors.As). It returns 500 for a StatusCode of 0 or for errors of other types, and does not parse the message. Purpose text updated. (04c1a58 fix(bitbucket-cloud): report the real HTTP status code of failed API calls)

## specs/internal.scms.gitea.spec.md
- Added `commit_status_test.go` and `gitea_suite_test.go` to tests, plus test_cmd. Purpose no longer says "no unit tests". CommitStatus field names are marked normative.
- B6: the status ID is now decimal. New EX3. (3d19ef3 fix(scms): record Gitea and Forgejo commit status IDs in decimal)
- B12: FindOpen pages through the list (limit=50, at most 200 pages, new error strings). New B19 `hasNextPullRequestPage`. New consts in the API. (d88a20a fix(scms): page through open pull requests in Gitea and Forgejo FindOpen)
- B13: a note that a PR in an archived repo stays Open. (e4bc2f3)

## specs/internal.scms.forgejo.spec.md
- Added `commit_status_test.go` and `forgejo_suite_test.go` to tests, plus test_cmd. Purpose updated. CommitStatus `foregejoClient` field marked normative.
- B1 now refers to gitea B1–B19. B2 lists the new paging errors. B5: decimal ID. New EX1. API gets the paging consts and helper. (3d19ef3, d88a20a)

## specs/internal.scms.github.spec.md
- Added `pullrequest_findopen_test.go` to tests.
- API: `pullRequestStateOpen`, `listOpenMatching`, `isSameRepositoryHead`, `toFindOpenResult`.
- B19 rewritten: a narrow head-filtered walk (per_page=100, paged), then a full scan of the base branch only when nothing verifies, with no fallback to Get. New B36 covers head-repository verification (by ID, else by case-insensitive full name; a deleted fork never matches). New EX6. Freedom notes the pagination limitation. (201cdeb fix: stop the PR create/close loop on GitHub forks owned by the parent's owner)
- B20: an open PR with `base.repo.archived` is reported as Closed. New EX7. (e4bc2f3)
- Notes: signatures of the helpers `newLabelListPullRequest` and `labelListGitRepo`, which the new test uses.

## specs/internal.scms.gitlab.spec.md
- B18: an open MR triggers a project read, and an archived project gives Closed. New B24 `projectArchived` (GET /projects/{id}, metrics api Provider op get, `failed to get project: %w`). API lists `projectArchived`. (e4bc2f3)

## ctrl spec sync (559b254..origin/main)

## internal.controller--commitstatus
- Removed `EnqueueCTP` field and the CTP list/enqueue step (old B8 lists, L4 field indexes); B8 now says the reconciler MUST NOT wake CTPs (CTPs watch CommitStatus spec changes). — 77c7309 feat(ctp): watch CommitStatuses directly instead of waiting to be woken; f9e4cc2 perf(commitstatus): don't wake every unstarted ChangeTransferPolicy on a first reconcile
- Added `commitStatusAlreadyPublished` to API (used by tests), new B10 (exact condition), B4 rewritten (skip SCM Set and CommitStatusSet event when already published; computed before RemoveReadyCondition), EX4 truth table, X1/X2 updated. — 6454077 perf(commitstatus): don't re-publish a CommitStatus the SCM already has
- Purpose updated accordingly.

## internal.controller--promotionstrategy
- B13: new step 3 registering `utils.RegisterControllerOwnerUIDFieldIndex` on CTPs (error `PromotionStrategy controller: %w`); later steps renumbered within B13.
- B19: orphan list now uses `MatchingFields{utils.ControllerOwnerUIDField: ps.UID}` plus the label. — 34596c3 perf: list orphaned CommitStatuses and CTPs by controller owner index
- Notes: key-validation table is CRD validation (aa40a13 fix(api)!: match commit status keys exactly and require valid label values); re-hydration e2e specs and helpers (2dc5a8a, 334c13c); prName lookups (f690f4b).

## internal.controller--argocdcommitstatus
- B16: registers controller-owner index on CommitStatuses (34596c3).
- B18: watch handler lists ACS with UnsafeDisableDeepCopy + DisableReadYourWritesConsistency and enqueues EVERY matching ACS (was first only); new EX9. — 7f4f137 perf(argocdcommitstatus): stop serializing Application events behind gate status writes

## internal.controller--dependentssuccessfulcommitstatus
- RBAC marker on commitstatuses updated verbatim (`get;list;watch;patch;create;delete`, no update). — 7e17f8d fix(rbac): drop the unused update verb on commitstatuses
- B3: now calls `ensureControllerInstanceIDStable` after RemoveReadyCondition, before PS Get. — 0e53c42 fix: check instance ID stability in DependentsSuccessfulCommitStatus
- B21: registers owner index first (34596c3); PS watch now has `builder.WithPredicates(dependentsSuccessfulCommitStatusPromotionStrategyPredicate())`.
- New API func + B23 (predicate semantics) + EX4 (test truth table). — d6abad2 perf(gates): filter PromotionStrategy watch events to what each gate reads

## internal.controller--controllerconfiguration
- Notes: new test context drives utils.HandleReconciliationResult by hand (Ready lastTransitionTime/resourceVersion preserved); relies only on B7 namespace predicate. — a405ace perf: preserve Ready lastTransitionTime when the status does not change

## internal.controller--restoreactivecommit
- Notes: `scmTarget.prName` now returns the final PullRequest name. — f690f4b fix(pullrequest): give each promotion its own PullRequest name

## internal.controller--core
- Notes: EnqueueCTP only on PromotionStrategyReconciler (gate + CommitStatus reconcilers lost it; 77c7309); CTP reconciler's unexported `legacyPullRequestNameOnly` + test var `legacyPullRequestNamePolicies` (f690f4b); test var `managerClient` (c472b3c fix(gitcommitstatus): honor the configured requeue duration).
- Notes: signatures of new shared helpers: startTestEnv (de9db74), makeChangeAndHydrateRepoWithReferences / WithBadHydratorReferences / defaultHydratorReferences / badHydratorReferences (d664e4d), rehydrateEnvironmentWithoutDryChange (2dc5a8a), scmTarget.prName (f690f4b), scmTarget.newFork (201cdeb).
- Notes: instanceid_drift_test covers DSCS (0e53c42); cache_application_crd_test asserts Application Transform (e2c3c8b).

## gates spec sync (559b254..origin/main)

## internal.controller--gitcommitstatus
- Removed `EnqueueCTP` field, transition tracking (old B10 part), CTP enqueue (B13), L5, X3; `processEnvironments` now returns `([]*CommitStatus, error)`; dropped changetransferpolicy dependency — 77c7309 feat(ctp): watch CommitStatuses directly instead of waiting to be woken (#2454)
- B13: returns `RequeueAfter = settings.GetRequeueDuration[GitCommitStatusConfiguration]` (error `failed to get requeue duration for GitCommitStatus %q: %w`); EX8 for the direct-Reconcile test — c472b3c fix(gitcommitstatus): honor the configured requeue duration (#2455); bfa9850 test(gitcommitstatus): retry the direct Reconcile call when k8s faults are injected (#2491)
- B14/X4: `utils.RegisterControllerOwnerUIDFieldIndex` for CommitStatus first in SetupWithManager — 34596c3 perf: list orphaned CommitStatuses and CTPs by controller owner index (#2434)
- API `gitCommitStatusPromotionStrategyPredicate()`, B15 (generation / env count / branch set / Active.Hydrated / Proposed.Hydrated), EX7 — d6abad2 perf(gates): filter PromotionStrategy watch events (#2352)

## internal.controller--timedcommitstatus
- Removed `EnqueueCTP`, transition rule (B10 rewritten to define previous phase), CTP enqueue in B14, L5, X3, EX3 enqueue; `processEnvironments` signature — 77c7309
- B15/X4 owner-UID index registration — 34596c3
- API `timedCommitStatusPromotionStrategyPredicate()`, B16 (Active.Hydrated only), EX8 — d6abad2

## internal.controller--scheduledcommitstatus
- Removed `EnqueueCTP`, transition definition (B9), CTP enqueue (B10), L2, X1 enqueue; `processEnvironments` signature; added "used from other units" line — 77c7309
- B12/X2 owner-UID index registration — 34596c3
- API `scheduledCommitStatusPromotionStrategyPredicate()`, B20 (Proposed.Hydrated only), EX17 — d6abad2

## internal.controller--webrequestcommitstatus
- Removed `EnqueueCTP`, B10, CTP enqueue in Purpose/X2; engine returns `(commitStatuses, requeueAfter, err)` (B6) — 77c7309
- `Execute`/`makeHTTPRequest` take `webrequest.RenderedHTTPRequest`; B14 no longer renders (engine renders once); order in B17 updated; EX7 notes lastRequest.* status fields asserted by tests — de7bc8e feat(api)!: WebRequestCommitStatus add rendered httpRequest.urlTemplate to status (#2239)
- B12/X3 owner-UID index registration — 34596c3
- API `webRequestCommitStatusPromotionStrategyPredicate()`, B27 (generation or any status.environments change), EX6 — d6abad2

## internal.webrequest
- `HTTPEXecutor.Execute(ctx, wrcs, RenderedHTTPRequest)`; B27 renders once via BuildRenderedHTTPRequestFromTemplates (error `failed to render HTTP request: %w`), records rendered URL/method, wraps response-evaluation errors `failed to evaluate httpResponse for status: %w`; B26/B42/B46/B51/B56 use `LastRequest{Method, URL, Time, ResponseStatusCode}` and carry URL/method forward; EX4 (fixtures now need method/URL) — de7bc8e
- Reconcile methods no longer return transitioned branches (API, B45, B49, B50, B52, B55, B58) — 77c7309
- `compileCache.mu` is `sync.Mutex`; S1 requires exclusive lock for get and describes the concurrent -race test; removed the Notes quirk — ccc1d86 fix(webrequest): take an exclusive lock for compile cache reads (#2457)

## webrequestsimulator.internal.simulate
- mock `Execute` takes the pre-rendered request, no re-rendering, resolves by `rendered.Branch` (B5); B4 no longer mentions transitioned branches — de7bc8e, 77c7309

## webrequestsimulator
- EX1 adds LastRequest.ResponseStatusCode; new EX6 (lastRequest.url rendering incl. httpRequestVariables, randInt single-render, PS context) and EX7 (carry-forward when trigger does not fire) — de7bc8e

## webrequestsimulator.simulatortypes
- No change (source unchanged; speccheck clean).

Not applicable: aa40a13 (key matching in CTP/PS; gates already stamp the raw key) and a405ace (utils Ready lastTransitionTime) need no changes in these specs.

## ctp: spec sync 559b254..origin/main

## specs/internal.controller--changetransferpolicy.spec.md
- API: added struct field `legacyPullRequestNameOnly` (set by suite_test.go); consts `ctpProposedHydratedShaIndex`/`ctpActiveHydratedShaIndex`; `setCommitStatusState`, `pullRequestName`, `commitStatusPhaseChangedPredicate`, `changeTransferPoliciesForShas`, `ctpPullRequestListOptions` (test-referenced); helpers `changeTransferPolicyPredicate`, `enqueueChangeTransferPoliciesForCommitStatus`, `readyConditionStatus`, `readyConditionCurrent`; imports. (77c7309, f690f4b, aa40a13, 1235d4d)
- B13: commit-status key matched verbatim on the label (no KubeSafeLabel), exact-match examples, setCommitStatusState uses only r.List. (aa40a13 fix(api)!: match commit status keys exactly)
- B11: dry references with invalid sha/repoURL are cleared by internal.git, reference kept. (d664e4d fix(ctp): drop invalid ref fields)
- B15: enqueue on a terminating PR only once pullRequestStatusIsFinalized; status copied always. (f859b11 fix(ctp): stop re-enqueueing until a terminating PullRequest's outcome is recorded)
- B33 step 3 + new B63: PR name from `r.pullRequestName` (utils.PullRequestName, legacy-name fallback for a PR the CTP controls, test hook); provider switch removed; EX1 updated; Notes on rollback recovery. (f690f4b fix(pullrequest): give each promotion its own PullRequest name; 7dc66e1 test lookups by new name)
- B53: do not mark merged when PR spec.mergeSha != proposed hydrated SHA (before the empty-ID check). (e5127be fix(ctp): do not mark a pull request merged when its mergeSha is not the proposed commit)
- B60 + new B62/B64: CommitStatus watch with phase-boundary predicate and SHA->CTP mapping via the hydrated-SHA indexes; For predicate named; Purpose and Notes (accepted risk). (77c7309 feat(ctp): watch CommitStatuses directly)
- B61: PR predicate also fires on mergedTargetSha change (f859b11) and on Ready condition catching up to generation (1235d4d fix(ctp): re-reconcile when an owned PullRequest's Ready condition catches up).
- Notes: mergePullRequests stale-cache note updated for the mergeSha check (e5127be).
- No change needed for 201cdeb's GitHub fork CTP test (behaviour lives in the GitHub provider / PR controller).

## specs/internal.controller--changetransferpolicyhistory.spec.md
- Purpose + B10: rev-list reads `git.TrackingRef(activeBranch)` (`refs/remotes/origin/<branch>`) instead of `origin/<branch>`. (4917c2f fix(git): read branches by their remote-tracking ref, and fetch no tags)

## specs/internal.controller--pullrequest.spec.md
- B6.3: terminating lane, SCM open + status merged-or-closed -> verbatim error, no Close, finalizer kept; B11 cross-reference; new EX7. (201cdeb fix: stop the PR create/close loop on GitHub forks owned by the parent's owner)
- Notes: new own-test helpers (releasePullRequestFinalizerOnCleanup, expectPullRequestHeldWithReconciliationError; 201cdeb, 56caa04 test: wait for the manager cache), triggerPRReconcile also used by CTP tests (f690f4b); archived GitHub repos handled by the provider's Get reporting closed (e4bc2f3 fix(pullrequest): finish deletion when the repository is archived - no controller change).
