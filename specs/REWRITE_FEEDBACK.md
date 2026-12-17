# Blind-rewrite feedback log

Raw feedback from every blind rewriter: each place a spec was ambiguous, incomplete, wrong or contradictory,
with the choice the rewriter made, plus verification failures and original-code findings. The batched spec
fixes that addressed this log are summarized in [REWRITE_SPEC_FIXES.md](REWRITE_SPEC_FIXES.md).

```text
== A4-2 (internal.utils, ordercommitstatusgate) reported ambiguities
- utils B42: Kind source (GetObjectKind may be empty on typed Get) -> fell back to SCMCallSCMProviderKind(); tests expect "secret from ScmProvider not found"
- utils B40: ScmProviderRef.Kind=="" behavior unspecified (CRD defaults ScmProvider)
- utils B23/B25: condition used for the event: computed vs server-returned
- utils B28/B54/B55: nil recorder unspecified
- utils B21: webrequestcommitstatus wraps deferred call in closure -> recover() nil (codebase gap)
- ocsg E1/B4: exact message vs wrapped cause
- ocsg B3: <gvk> formatting
- utils B77: warnings returned alongside error?
== A5-1/A5-2 (webrequest, simulator)
- webrequest B4/B5/B10 compile-error wrapping (both double-wrapped)
- webrequest B21 prefix for branch/phase errors; order of checks
- webrequest B43/B52 ReportOn=="" never skips (no CRD default applied)
- webrequest B41/B48 nil vs empty Environments; return on error
- webrequest B51/B53/B42 previous phase when no prior entry: "" vs aggregatePhase(nil)="pending" (A5-1 used pending for PS, A5-2 used "")
- webrequest repositoryRefName passed to EmitCommitStatus unspecified
- webrequest B34 header render order
- simulatortypes Response doc vs simulate B3 (JSON-decode string body?)
- simulate B6 omits PublishTo but must match controller
- simulator B1 SetControllerInstanceIDForTest global vs concurrency-safe
== A6-1/A6-2 (webhookreceiver)
- B7 ctpFound when enqueueCTP nil
- B12 Bitbucket DC ref.id vs quirks_test changes.0.refId
- B1 Shutdown with cancelled ctx (quirk; document)
- B8 logger via context
- API imports list incomplete
== A4-1 (confirms A4-2 on B42 kind source, B23/B25, ocsg E1 wrapping)
- utils B4 empty label result; B27.2 fallback Ready on obj vs copy; B73 <name> input vs canonical; B14 nil ps
- utils API: processTLSPolicy.empty() note contradicts API declaration
- ocsg B4 "no remembered error" unreachable
- harness: agent focused run starved 25 min behind ctrl-suite verifications -> split pools (verify 2, agents 1)
== A7-2 (apiserver)
- B15 gate kind without []T field; B25 vs B18 empty kind == ScmProvider mismatch; B34 %q field vs selector
- B18 empty scmProviderRef.name; B24 nil vs [] items; B51 WaitForCacheSync ctx; B22 goroutine leak; B12/B23 label map copy
== B1-1 (scms, scms.fake)
- fake B6 ls-remote cwd / error reporting; B5/B6 base/head = Create params; B12 stdout on success vs suite runGitCmd ""
- fake B11 panic message; B13 pusher type / request ctx; B9/S1 log level; B20 lock for SetScmLabels; B15 duplicate names
- API: v1alpha1.Fake has no Domain field though docs mention spec.fake.domain; scms package doc comment
== B2-1 (gitlab, gitea, forgejo)
- order: GitRepository lookup vs ID parse; nil Spec.GitLab/Gitea/Forgejo; gitlab B17 metrics op for FindOpen, %w nil; labels nil vs empty
- gitlab B23 NextPage==0 stop rule; logGitLabRateLimitsIfAvailable scmProvider param meaning
- gitea B5/B6 phase check order; B17 re-list failure after 422; B9 nil PR nil err; B1 SDK client claim wrong for v0.25.1
== B1-2 (confirms B1-1 on fake B6 ls-remote cwd, B12 stdout, B11 panic value, SetScmLabels key)
- fake B16-B21/B14 GitRepository error wrapping; B1 return alongside error; B2 nil Spec.Fake
- harness: orphaned envtest processes held agent slot (inherited flock fd) -> fixed slot.sh 9>&-
== B3-1 (azuredevops)
- preamble vs B24: generatePullRequestUrl with nil connection; ID-parse vs lookup order (only given for B25/B26); B17 ref validation order
- B3 wrap location; B11 nil id/state; B12 mirror all vs first; B18-B20 success metrics code; B22 nil-ID first PR; B25/B26 empty labels
- B9/B24 missing AzureDevOps config errors; B2 SDK lowercases BaseUrl; GetClient file split
== B3-2 (azuredevops; confirms B3-1 on ID-parse order, B11 nil id/state, B2 BaseUrl lowercase)
- B20 empty MergeSha; B22/B17 missing PR id -> error (B3-1 skipped instead: divergence); B11 vs B12/B25 metrics code inconsistency
- API: "*git.Client satisfies" wrong (interface in SDK v7); B3 cache key nil wi
== B2-2 (gitlab/gitea/forgejo; lookup-vs-parse order: B2-1 & B2-2 both lookup first)
- gitlab B23 NextPage loop guard (both added); B17 labels nil vs empty (B2-1 clone, B2-2 empty); B21 helper double lookup; gitlab B12/gitea B7 nil MR nil err -> error (B2-1: stop no error: divergence)
- gitea B5/B6 phase map order (B2-1 before, B2-2 after: divergence); B15 empty label IDs; B11 nil resp; B17 duplicate label names; B1 nil spec.Gitea
- forgejo B1 typo field foregejoClient only in API
== A7-1 (apiserver; B25 vs B18 empty kind: A7-1 counts "" as ScmProvider, A7-2 literal: divergence)
- B34 multiple metadata.name terms; B24 name with empty namespace; B23/B26 broadcast outside lock dup; B26 watcher stop on ctx; B5 shared namer; B40 wrap
- B7: how tests listen (BindPort 0 fatal) / auth options unspecified
== B4-2 (bitbucket cloud/DC)
- cloud B8/B9/B15/B17 "<%T>" literal vs placeholder; B5 message prefix whose / wrapped; B8 build status name; B1 typed-nil; B16 non-map; B17 which hash
- DC: ID parse vs lookup order; nil BitbucketDataCenter check only in B7; B2 request construction error; B12 unparsable 200; B5 password w/o user; B13 "10" vs maxPages
== B4-1 (bitbucket; DC lookup-vs-parse order: B4-1 lookup first, B4-2 parse first: divergence)
- cloud: missing BitbucketCloud block error; DC: GET before Update/Close/Merge recorded?; <id> raw vs int; B12 empty MergeSha always errors; B14 wrap
== C1-1 (cmd, demo)
- cmd B2 root Run/Long/SilenceUsage; B10 flag order, nil default prints (default []); B11 log text, panic recovery position; B16-B18 panic messages; B30 wait for mgr; B50 OutOrStdout
- demo B2 ctx; step 7 PrivateKey never passed; step 12 duplicate PatchControllerConfiguration; B10/B12 trim; B20 --kubeconfig ignored; B39/B40 output; B50/B51 GetContents errors
== C2-1 (celcost, view2ts, test.utils, scmserver.cmd)
- celcost B7 empty expr backticks; B4 recurse after error; view2ts B6 short name; B4/B5 order/wording; scmserver.cmd B2 Shutdown after failed Start, log attrs; test.utils B1 command format
- NOTE: C2-1 used committed artifacts as oracles (report.md; ui view.gen.ts via npm openapi-typescript) -> golden checks for these are not fully blind
== C1-2 (confirms C1-1: B2 SilenceUsage, B10 (default []), demo PrivateKey empty, GetContents errors)
- cmd B3/B14: --kubeconfig/override flags only feed clientConfig; B14 uses ctrl.GetConfigOrDie() (possible original quirk - check)
- cmd B16/B17 Scheme source; demo B12 byte-by-byte reading
== C2-2 (confirms C2-1 celcost B7/B4, test.utils B1, scmserver.cmd log attr)
- celcost B1 glob error msg, B2 Convert scope; view2ts B2/B5 refToModelName no prefix, B1 -o relative, B7 HTML escaping, B4 float64 vs json.Number; scmserver.cmd "has a CA", ApplyConfig ctx
- harness: test.scmserver.cmd test_cmd `go build ./test/scmserver/cmd/` collided with cmd/ dir -> fixed to -o /dev/null
- blindness: api.v1alpha1 generated derivatives (CRDs, deepcopy, applyconfig, dist, celcost report, view.gen.ts, view openapi) stripped from C4 sandboxes; prepare.sh now does it
== C4-1 (api.v1alpha1) — transcribed API blocks verbatim by script; bodies from B4-B12
- intro: which files get copyright header; B4 init() form; A20 DependentsSuccessfulCommitStatus omitzero on ObjectMeta/ListMeta/Status (openapi API rule violation - original quirk?); A8/A9 `+kubebuilder:object:root:false` typo (original quirk)
- process: make generate must run before make manifests when applyconfiguration/ missing
- blindness: copied generated files to .orig-gen before update but audit shows no content read
== C4-2 (also transcribed API blocks by script; confirms copyright-header gap, init() body, object:root:false typo)
- make order on clean tree (generate before manifests); B12 vs EX4 ref kind compared after defaulting
== ORIGINAL-CODE FINDINGS (collected)
- internal/webrequest/cache.go:47-51 RLock around lru.Get (needs Lock)
- internal/webserver/logr/logr.go:99 brokenPipe branch asserts *os.SyscallError when err is *net.OpError (panic)
- webserver NoRoute redirect loop when no index.html (documented quirk)
- api/v1alpha1 clusterscmprovider_types.go:92, scmprovider_types.go:163: `+kubebuilder:object:root:false` typo
- api/v1alpha1 DependentsSuccessfulCommitStatus omitzero on ObjectMeta/ListMeta/Status (openapi API rule violation)
- applyconfiguration/api/v1alpha1/dependentenvironment.go stale (DependentEnvironment unreferenced)
- cmd/demo: Replacements.PrivateKey never passed (empty placeholder); PatchControllerConfiguration called twice
- cmd B3/B14: --kubeconfig override flags feed clientConfig only; controller uses ctrl.GetConfigOrDie() (verify)
- untested divergences (both rewrites pass, behave differently): webrequest prior phase ""/"pending"; azuredevops nil-PR-ID skip/error; apiserver empty kind as ScmProvider; gitea phase-map order; gitlab/gitea nil MR handling; bitbucket DC parse/lookup order
== D1-1 (controller core)
- harness: go vet of controller pkg impossible in D1 sandbox (held-out suite_test.go defines shared test helpers) -> brief fixed for D1-2? (D1-2 already launched with same brief)
- B2 non-client.Object items; B4 pointer PromotionStrategyRef, API block mentions reflect.Type without import; B4/B5 AddToScheme failure; B6 nil Spec; B16 sort copy; B13 wrap; B9/L2 literal event types
== D1-2 (confirms D1-1 B2/B16/B6/B4-B5)
- B4 SchemeGroupVersion vs GroupVersion alias; B13 per-error format free; B18 instance-ID check location
== D2-1 (5 reconcilers)
- harness: vet fails when OTHER units' remaining tests call helpers in this unit's held-out tests (loadShippedControllerConfigurationForTests) -> brief: vet with overlay
- controllerconfiguration B1 ensureControllerInstanceIDStable?; commitstatus B2-B4 order; B7 missing spec.github; B8 empty oldSha; scm/clusterscm B7/B8 wrap location; delete-only predicate sharing
== D2-2 (confirms D2-1 on vet/loadShippedControllerConfigurationForTests, B7 nil GitHub, B8 empty oldSha)
- UNITS.md: move loadShippedControllerConfigurationForTests from controllerconfiguration test to core (suite) ownership
- RemoveReadyCondition position differs between units; scm kind strict vs scmProviderRefKind default; double dependency check; Named position

== D3-1 (internal.controller--argocdcommitstatus) ==
- B8/EX5: whether the Ready-message wrapper must include sorted branch list (git.LsRemote stderr may not name branches); rewrite added "failed to get head shas for target branches [..]: ..."
- B7/B9: processing order of branch groups unspecified (used sorted branch order)
- B9: empty SHA counts as missing? (treated as missing)
- B7 sort: unknown envs (-1 index) sort first or last? (first)
- B5: <selector> format unstated (used selector.String())
- B10: hysteresis when phase already pending/failure? (always force pending)
- B18: Update predicate "not *argocd.Application" = old or new? (either)
- Concepts/B11: mandates deprecated spec.CommitStatusKey()
- testArgoCDCommitStatusYAML defined in held-out test file but used by promotionstrategy test; not listed in API (ownership fix needed in UNITS.md)

== D3-2 (internal.controller--argocdcommitstatus) ==
- B8/EX5: same ambiguity as D3-1 but opposite choice: kept wrapper "failed to get head shas for target branches: %w" without branch list (divergence between rewrites)
- B7: unknown envs sort first (-1) — same as D3-1
- B10: unconditional pending within 5s window also overrides failure — confirm intent
- B18: only first matching ACS enqueued per Application event — confirm quirk intended
- B2: ensureControllerInstanceIDStable error wrapping unspecified (returned unwrapped)
- testArgoCDCommitStatusYAML source unnamed (held-out test file)
- API: whether ApplicationsInEnvironment must be used internally

== D4-2 (internal.controller--scheduledcommitstatus) ==
- B15: "Active = Next = &windowInfo{}" shared pointer vs equal values (used two values)
- B3/B7/B9/B10: wrapper wording for errors wrapped by Reconcile unspecified (followed TimedCommitStatus style)
- B4: branch-mismatch error bare or wrapped (bare)
- B14: minutes(duration) rounding (floor)
- B14: covering check before stop when Next doesn't advance
- EX11: Active.Allow cell blank but rewrite yields "0 11 * * 1-5" — table likely incomplete
- B17: inactive allow window's next start as candidate when another allow active (literal: no)
- B15/B17: timezone fallback when both empty (LoadLocation("") = UTC)
- NOTE: agent focused envtest starved ~12 min for the single agent slot

== D4-1 (internal.controller--scheduledcommitstatus) ==
- EX11: Active.Allow blank though phase success (rewrite returns "0 11 * * 1-5") — both D4 rewrites flagged
- B14–B17: timezone of returned times unspecified (window's own zone; UTC at status B8)
- B15: Active/Next shared struct vs equal values (separate) — both flagged
- B15/B17: order of duration/cron/tz checks and duration format unspecified
- B4/B5: branch validation before or inside processEnvironments
- B3/B4: Reconcile-level error wrap prefix unspecified (copied TimedCommitStatus) — both flagged
- B11: Next == Active counted twice?

== C3-2 (test.scmserver) == (23 files, 10789 lines; never ran a test — slot starvation)
- B20/B-AZ1: Azure discovery/ResourceAreas auth? (required); area "git" vs real "Location"
- B18: "get CA: %s" filled with resp.Status
- B-FAULT1/B11: Reset restarts fault/ID counters? (no); webhook IDs share global counter
- B-GL4: ci_still_running = pending/running only; B-GL1 is/are missing pluralization
- B-REFRESH: preview recomputed only on head/base move; B-REF "PR head" = current source tip
- B-GH2: JWT exp/iat error wording + 1-minute leeway invented; B-GH5 405 text invented; status POST no sha validation
- B-BB3: "<n> successful builds" n=required contexts; fast_forward msg; async merge 202 empty body
- B-GT1: head==base covers ancestor; label DELETE 422 only for labels repo lacks
- B-AZ5: join ", "; B-AZ6/8 empty state invalid
- B-BBDC2: messages + strategy list invented; autoSubject=false+empty message -> default subject
- B-BBDC1: reopen with open duplicate -> 409 (unspecified); B-BBDC3 messages invented
- B-BBDC4/B-WH: optional fields shape per client needs

== C3-1 (test.scmserver) == (23 files, 10509 lines; smoke test passed incl -race)
- Found+fixed self-deadlock: push webhook called Addr() while holding s.mu (spec's concurrency section could note listener addresses need separate lock / not under s.mu)
- B-GIT/B-AUTH4: auth vs unknown-repo order (auth first)
- B-REFRESH: merge-tree on unrelated histories (allowed)
- B-GH2: missing/expired exp, future iat messages; B-GH4 top-level message vs errors[]; mergeable_state unknown; status on unknown sha 422
- B-RL2: Bitbucket X-Ratelimit-Nearlimit / GitLab Ratelimit-Reset formats
- B-AZ1: route template a5d28130; ResourceAreas area; org case-insensitivity; B-AZ5 messages; deleteSourceBranch not implemented; B-AZ6/8 state sets
- B-MERGE/B-WH5: merge settles other PRs? (yes)
- B-BB3: messages; <n>=required count; close_source_branch doesn't delete branch
- B-GT1: /version without auth; B-GT2 unknown Do 422; force_merge owner check
- B-GL1/3: error envelope key "message"; single-missing-field wording
- B-BBDC1/2: decline/reopen without version (skip check); message formats; GET builds shape; X-Request-ID case

== D5-1 (internal.controller--dependentssuccessfulcommitstatus) ==
- B10/B7/B8: which error gets which of two wrappers (resolve/build -> "failed to build dependency graph", validate -> "invalid dependency graph")
- B10/B15: reset status.environments before or after graph validation (after; error keeps old)
- B17: publishTo set-but-nil slice (send non-nil empty)
- B17: owner-ref kind hardcoded vs TypeMeta (hardcoded)
- B11: root ancestors nil vs empty; self in ancestor list (empty, excluded)
- B12 step 3: "before" semantics / zero times
- B19: cleanupLegacy error wrapper unspecified
- B6: requeue-duration error wording
- B4 vs B2: wrapper only for not-found, not other Get errors

== D6-1 (internal.controller--webrequestcommitstatus) ==
- **CONFIRMED SPEC ERROR** B1 "(a closure is fine)" is wrong: HandleReconciliationResult calls recover() itself (internal.utils B21), so it must be deferred directly; a closure would silently disable panic recovery. FIX: remove parenthetical, say "defer utils.HandleReconciliationResult(...) directly (not inside a closure)".
- B13: no constant for action MakingHTTPRequest (local literal)
- B22: %q content (full URL vs host, redacted?) and redirect-limit error wording (used req.URL.Redacted(), "stopped after %d redirects")
- B21: %q raw u.Host vs lowercased; port detection incl IPv6 (net.SplitHostPort)
- B19: nil secretRef / nil SCM Secret behavior (error)
- B24: publishTo non-nil ptr to nil slice (empty list)
- B17/B16: timeout ctx before NewRequestWithContext (implicit order)
- B26: opt-in label key and per-request timeout default have no named constants

== D5-2 (internal.controller--dependentssuccessfulcommitstatus) ==
- B10: buildDAG (duplicate branch) error prefix (used "failed to build dependency graph:") — D5-1 also flagged
- B5/B19/B20: orphan/legacy cleanup + InheritNotReady error prefixes (cleanups inside B5 "failed to update DAG commit statuses:") — D5-1 differs (separate wrapper)
- B16/B17: duplicate Get of child; share?
- B12 step 6: memoise diamond recursion?
- B13: duplicate direct upstream handling
- B17: bare key as spec.name vs utils.UpsertCommitStatus key/branch — spec should say "do not use UpsertCommitStatus"
- B12 step 3: "before" only parenthetical
- Logging: no log messages given

== C3-1 VERIFY FAIL (1/117): Azure DevOps commit status context ==
- **CONFIRMED SPEC ERROR (FIXED in spec)**: B-AZ6 + Concepts said stored context = `genre/name`; original stores context.name, genre separate; contract test expects bare name. C3-1 followed spec. Fix committed; C3-1 counts as failed; need new rewrite C3-3 from fixed spec.

== D7-1 (internal.controller--restoreactivecommit) ==
- Notes: helpers promotionStrategyForRestore, clearRevertBlockEnvironment live in held-out test file but used by changetransferpolicy test (UNITS.md ownership fix)
- B11/B12.4/Literals: event reasons Restored/AlreadyRestored/RestoreUnblocked lack constants
- B12.4: "reports it wrote the stamp" vs UnblockRestore returning true when already stamped
- B14: GetRequeueDuration error handling unspecified (wrapped)
- B3.1: finalizer-add error wording
- B15: update predicate create/delete/generic returns
- B8: empty spec.sha "restore recorded"

== D6-2 (internal.controller--webrequestcommitstatus) ==
- B13: no MakingHTTPRequest constant (both D6 flagged)
- B16/B17: when timeout ctx attached (OAuth2 token fetch also under it)
- B19: nil secretRef (treated as empty name) — D6-1 returned error (divergence)
- B21: port detection (url.URL.Port()); %q raw host — both flagged
- B22: redacted URL in %q; "previous hop" = via[len(via)-1]
- API/B12: nil httpClient fallback (local 60s client)
- B26: spec doesn't mention existing WebRequestCommitStatusAccessLabel/AccessAllowed constants (D6-1 declared local ones!)

== D8-1 (internal.controller--changetransferpolicyhistory) ==
- B10 step 3: prefetch via GetTrailers (commit-message trailers) vs history note trailers that B11 reads — intended?
- B11: field order; hydrated metadata on GetShaMetadataFromGit error
- B12: non-http(s) URL log message
- B4: CreateGitOperationsProvider 2nd arg only implied
- B20: channel-full log text / map func name free
- B1/B2: not-found path logging
- B22 vs CTP: RestoreActiveCommit predicate differs (create, BlockedDrySha) — confirm intentional

== D8-2 (internal.controller--changetransferpolicyhistory) ==
- B10 step 3: GetTrailers vs note trailers (both D8 flagged)
- B14: remainder "-phase" yields empty key; violates CRD MinLength=1 — spec should say skip empty keys
- B12/B13: Key set on each status? URL error log form
- B11: removeKnownTrailers on zero body
- B2/B4: logging before Get error return; SnapshotRemoteRefs failure log level
- B20: CTP map func wrong-type handling
- API wording: param name activeTrailers misleading

== D7-2 (internal.controller--restoreactivecommit) ==
- Test helpers promotionStrategyForRestore/clearRevertBlockEnvironment not listed (both D7 flagged)
- B12.4 vs internal.git UnblockRestore true when stamp existed (both flagged)
- B14 GetRequeueDuration error (both)
- B3.4: handleFinalizer first result on unblock/Update failure while terminating
- B9/B12.3: clone removal when CloneRepo itself fails
- B12.2: empty ref/branch error wording
- B15: deletion predicate other events (both)
- B11/L: event reason constants missing (both)

== D9-1 (internal.controller--pullrequest) ==
- **CONTRADICTION?** B34 forbids status write after Delete/finalizer removal, but B5/B8 leave deferred status write after them. Check original & reconcile wording.
- B29(b)/(c): only Update events defined
- Concepts "Finalized": does pullRequestStatusIsFinalized check deletion timestamp?
- E3: wrap original? quote finalizer name?
- B5: where "failed to remove finalizer" is added
- B27: name used in unsupported SCM provider error
- B15: no constant for "updated" event message
- Notes: held-out helper names listed without signatures (retainPullRequest, triggerPRReconcile, setPullRequestRequeueDuration, pullRequestResources)
- B29: error wrapper wording
  -> checked: utils.HandleReconciliationResult always writes status unless the Get was NotFound; so after B5/B8 the deferred write still runs (object then usually gone). B34 wording is misleading, not a code requirement; FIX: reword B34 to exclude the deferred status write ("not counting the deferred status write, which after Delete/finalizer release targets a gone or terminating object").

== D9-2 (internal.controller--pullrequest) ==
- B29(b)/(c) other events (both D9 flagged)
- B34 vs B5/B8 (both flagged; see analysis above)
- B14.3/B6.4: empty mergedTargetSha must not overwrite (CEL immutability) — spec should say assign only when non-empty
- E3: quoting/wrapping; Details.Kind may be resource name (e.g. gitrepositories) vs Kind
- E2 vs B11/B14: where create/merge wraps happen
- B7: second RemoveReadyCondition only when finalizer added?
- B27: which name in unsupported provider error (both)

== D10-1 (internal.controller--promotionstrategy) ==
- B22/B23: nudge chains matched by value; A→B→A wakes old chain — acceptable?
- B22: never-enqueued CTP counts as not recent?
- B16: "duplicates kept" conflicts with CTP CRD listType=map/listMapKey=key (SSA rejects duplicate key)
- B9: ctps shorter than env list in calculateStatus
- B2/B13.3: wrapped error wording
- Notes: promotionStrategyResource return types (7 values) not given
- S4: hourly sweep timer never stopped

== D10-2 (internal.controller--promotionstrategy) ==
- **ORIGINAL-CODE FINDING**: promotionstrategy_controller.go:152 and webrequestcommitstatus_controller.go:~87 call utils.HandleReconciliationResult inside a deferred closure, so its recover() (utils.go:439) returns nil — panic recovery silently disabled in those 2 controllers (utils.go:437 comment claims otherwise). controller-runtime still recovers the panic; impact = no error status/Ready event. D10-2 rewrite added its own recover in the closure; D6 rewrites used direct defer. Spec for webrequest B1 "(a closure is fine)" mirrored the buggy original.
- B25 vs EX6: "single-environment PS never enqueues" vs EX6 single-CTP call that enqueues — define as PS env count, not len(ctps)
- B19: event on NotFound delete?
- B10: Patch result TypeMeta empty → inherited Ready message kind empty (set kind)
- B22/B24: never-enqueued = not recent (both D10); retry ticks honour spacing?
- Notes: held-out helper signatures missing (both D10); promotionStrategyResource must set defaulted orderCommitStatusRef

== D11-1 (internal.controller--changetransferpolicy) == (1708 lines; original 2230)
- RISK: changed mergePullRequests signature (deviates from API section) to pass the just-applied PR (B53 vs B33 cache staleness) — held-out tests may call it
- B40: "explicit empty list" labels vs omitempty apply-config tag
- B53 vs B33: cache copy may lack trailers just applied — spec should say use applied object
- B53: nil autoMerge = true?
- B51: owner Get NotFound/other errors
- B13: status slice on List error; index registration location (spec says CommitStatus ctrl, actually promotionstrategy_controller.go) — SPEC ERROR
- B33 step 6: Pull-request-id trailer with empty ID
- B57/B33: no PS → key omitted vs nil
- Events: nil Recorder safety
- Core: expectEventEmitted/hasEventWithReason* defined in CTP held-out tests but used elsewhere (UNITS.md ownership)
- B44: return on failed finalizer-removal Update
- B32: merge time UTC conversion

== C3-3 (test.scmserver, from fixed spec) == (10226 lines; scratch smoke test passed)
- B-RL2: "exactly 2 recorded GETs" relies on go-github client-side refusal
- B-GT1: contradicts docs/contributing/test-scm-server.md on head-contained-in-base (followed spec) — CHECK; sort order unspecified
- B-WH1/B11 subscription ID counter; B-WH2 when delivery recorded; PR delivery Ref/Before/After
- B-AUTH4: Bearer git auth only stated for BBDC (also Azure?)
- B18 query in error path; B-GH2 JWT messages; B-GH4 head without owner
- No rule: wrong method on known route
- B-GL1/3; B-AZ2 TF401181 text truncated; B-AZ5 messages; ResourceAreas "git"?
- B-BB3/B-BB1; B-BBDC1 missing ref status, default direction, version optional
- B17 complete-now when landing fails; Reset ID restart; notes-ref updates as push events

== D11-2 (internal.controller--changetransferpolicy) == (1716 lines)
- B33 order: nil Recorder test vs SettingsMgr deref in step 4 (moved PR lookup earlier)
- B13: index registration location — SPEC ERROR (both D11 flagged)
- B15: copy deprecated ExternallyMergedOrClosed too?
- B47/48/50/51: empty active tip behaviour only stated for B50/B51
- B53: cache staleness vs B33 applied PR (both D11 flagged; both used applied copy)
- B40: explicit empty labels dropped by omitempty (both)
- B51: owner Get semantics (both)
- Events: nil Recorder tolerance (both)
- Held-out helpers listed in RestoreActiveCommit Notes not CTP API

== VERIFY FAILS (round 2) ==
- C3-2 FAIL: self-deadlock — Start held lnMu then called AdminURL (locks lnMu); never tested (slot starvation). C3-1 hit same pattern pre-verify. SPEC CLARIFIED: added S4 (accessors must not be called while holding their lock). Rewriter bug, spec could have warned. Need C3-4.
- D11-1 FAIL 544/545: B35 minimal subject wrote "Promote `x`" instead of "Promote to `x`". Spec was correct (``Promote to `<target>` ``) but nested backticks easy to misread. SPEC CLARIFIED with expression + example. Need D11-3.

== D11-3 (internal.controller--changetransferpolicy, from clarified B35) == (1711 lines)
- B13 index location (3/3 D11 flagged); B13 List error; B40 omitempty; B47 empty tip; B51 Get errors; B53 nil autoMerge; B44
- B30 vs B15: PR with empty ID+state → status.pullRequest nil → once deleted only released by deleting CTP
- B5/B42: Reconcile-level wrap of history error

== WHOLE-TREE ASSEMBLY (tree A) findings ==
- HARNESS: internal/git tests failed in the isolated netns because the machine's global git config signs commits via a local service unreachable from the namespace (original code fails the same way). Pilot P4 verified pre-netns. FIX: netns.sh disables commit/tag signing via GIT_CONFIG_* env.
- SPEC GAP (cross-unit): internal.certrotation spec listed "Flag help text wording" under Freedom, but those strings appear in `promoter controller --help` (cmdhelp golden). A2-1's wording differs → tree A golden cmdhelp FAIL. C1 golden passed only because it ran against original certrotation. FIX: exact usage strings added to B2, Freedom entry removed.

== C3-4 (test.scmserver, from S4-clarified spec) == (10959 lines; scratch smoke test passed)
- B-RL2 unclear; B17 Message replaces whole merge message?; B-REFRESH/MERGE unrelated histories (conflict)
- B-GH2 messages/leeway; B-GH6 check-run context + app.id type (SDK needs number)
- B-AZ1 ResourceAreas area/auth; B-AZ7 "stable GUIDs" per what; per-org PR numbering after delete/Reset
- B-BB3 202 empty body breaks go-bitbucket JSON decode; <n> meaning
- B-AUTH4 refers to undefined "basicPrincipal"
- B-WH3 Gitea X-Hub-Signature hash (sha1?); B-WH6 Azure reopen mapping
- B-GIT1 net/http/cgi rejects chunked bodies (custom CGI runner written)
- B-GL1 singular; B-GT1 ancestor case; B-GT2 repo owner; B-BBDC1 missing version; B-BBDC2 <state> wording

== A2c-1 / A2c-2 (internal.certrotation) ==
- B3 join order unstated (both used bullet order SecretName, Namespace, ServiceName, APIServiceName).
- B5 whether a half-made marker dir is removed on failure (both remove); marker-file wrap partially given (both: "failed to create cert rotation marker file: %w").
- B7 markerDirCleanup.Start ignoring RemoveAll errors unstated (both ignore).
- B9 could say cert-controller reads through mgr.GetClient().
```
