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

==== ROUND 2 (main @ e4bc2f3) ====
== P3r2-1 / P3r2-2 (internal.scms.github) ==
- nil Spec.GitHub on provider/repository unspecified (both error / empty owner).
- B4.3 vs E1: owner case (original vs lower) in lookup URL and not-found error unclear; B4/S2 re-read of cache after lookup can miss with TTL 0.
- B5/B6: lookup timeout derived from first caller's ctx (waiters fail if it cancels) unspecified.
- B22/B26: empty label list behaviour; B23 label escaping in DELETE path; B26/B28 exact vs case-insensitive label match.
- B11/B12 write BaseURL on shared cached transport (race); B34 order of ID parse vs repo lookup; B35 "has an ID" = ID != nil.
== P4r2-1 (internal.git) ==
- E5 vs E9 CONTRADICTION: E5 format lacks "is not in the history of active branch" that the text says the message contains (rewriter added a parenthetical).
- E1 stderr trimmed?; B26/B30/B35a/B49 "(stderr: …)" suffix duplicates stderr already in E1 <err>.
- B34 first fetch error aborts?; B11/B24/B26-28/B34 E2 when no clone?; B39 notes show cached?; B53/B56-58 "non-empty" multi-valued trailer; B42 env; B10a/B12/B24 failed local ref read.
== A2r2-1 (internal.cache, internal.settings) ==
- settings B1 vs B5: does GetScopeDirect's error include the accessor's second wrap?; B5 NotFound cause contents; B10 AddToScheme wrap, cached id pointer vs copy, concurrent bootstrap; B2 list omits GetScopeDirect.
- cache B2 invalid instance-id label value; B8 discovery-failure wording; B9 nil ByObject; PartitionedControllerConfigurationObject panic message; L1 githubAppPrivateKey literal duplicated.
== A2r2-2 ==
- settings L2/B9 quoting of <c>/<l>; B2 vs B1 GetInstanceID wrap exception; B11 cached pointer vs copy; cache B12 transform result alongside strip error; B8 Kind literal.
== P4r2-2 (internal.git) ==
- E5 contradiction (same as P4r2-1; spec fixed after both rewrites started).
- E1 stderr trimming / duplicate (stderr: …) suffix; B34 error combination; B45 step-6 trailer-read wrap and SHA case; B56/B57 first vs any value; B45-B55 range cites nonexistent B51/B52/B54/B55; B27a zero-byte temp index; proxyRelatedEnvVars name referenced by internal/utils/http_tls.go not in spec.
== A4r2-1 (internal.utils, ordercommitstatusgate) ==
- ocsg E1 vs B1: raw vs defaulted ref in <group>/<kind> (same for B2/B5); B3 <gvk> format; B4 remembered non-NotFound error.
- utils B24/B27 old-error quoting and wrapping (affects B28 conflict-only event suppression); B21/B28 nil recorder; B61 invalid template option panic; B42 <Kind> fallback when TypeMeta empty; B59 "comparable indexer"; B29 LastTransitionTime "now" vs SetStatusCondition preserve.
== A4r2-2 ==
- utils B55 event on NotFound delete; B28 Eventf with message as format string (% mangling); B42 return values besides error; B59 nil indexer; B21-B28 startTime purpose; (plus E1/B3/B24/B29 as A4r2-1).
== B1r2-1 (internal.scms, fake) ==
- fake: nil Spec.Fake; B6 temp-dir pattern & unparsable ls-remote lines; B12 checks on ctx-cancel Wait error; B13 ctx & stdout wording; B15 in-place label slice; B5.4 nil vs empty labels; API lists vars then says names free.
- scms B3.4 vs MergeResult doc comment (Azure) contradiction (intentional).
== A5r2-1 (webrequest, simulator) ==
- simulatortypes Response doc (JSON-decoded) vs simulate#B3 (copy Body); simulate#B6 omits publishTo vs controller B24.
- webrequest B5 "must return bool, got %T" unreachable with expr.AsBool; B28 "empty" vs B8/B9/B12 "blank"; B52 status on partial emit failure; B20 phase error prefix in env context; B48 branches without previous entry; B27 output marshal error; B42 duplicate branches; B30 deprecated Method not normalized.
== B1r2-2 ==
- fake API import block lists the package under two names; B12 result string / non-exit errors; B11 temp-dir removal failure, empty commit message; B3 vs B16-B21 lookup wrap implied.
== A5r2-2 ==
- simulate B3 vs Response doc (this one decodes JSON strings — differs from A5r2-1); B4/B5/B9/B10 double-wrapping of compile errors; B27 ResponseOutput carry-over without trigger.response, blank output expression; B54 stale non-applicable branches in LastSuccessfulShas; B42 previous SuccessOutput unused.
== B2r2-1 (gitlab, gitea, forgejo) ==
- gitlab B17 FindOpen metrics op; B19 GetUrl lookup prefix; B21/B22 IID parse vs ensureProjectLabels order, empty label list; B10 nil status+nil err; B23 dedupe creates; API corev1/v1 double alias.
- gitea B7/B9/B13 nil PR "panic" vs MAY-alternative only for Create; B17 re-list failure after 422; B15 zero label IDs; B12 nil vs empty SCMLabels, nil head/base; B11 resp nil; B18 no paging safety bound. forgejo spec depends wholly on gitea spec.
== B3r2-1 (azuredevops) ==
- rule numbering gaps (no B7, B13/B14; B27 between B20/B21); B27 metrics ctx (caller vs poll), cut-off request error choice; B12 no-match value; B23 nil status; B19/B26 success codes; B25/B26 label quoting; FindOpen nil fields; status-code helper B12/B25 vs B11/B20; B4 interface assertions; API comment *git.Client wrong; B11 deref.
== B2r2-2 ==
- gitlab B17 nil response+nil err status; B23 409 metrics; B1/B4 nil spec.GitLab; API scmProvider arg for logGitLabRateLimitsIfAvailable undefined.
- gitea B1 SDK client+error on unknown server version; forgejo B4 Body without omitempty sends "body":"" on Close.
== B3r2-2 ==
- B27 deadline-cut request (keeps polling vs B3r2-1 returns timeout); B12 metrics codes vs 500; FindOpen/GetUrl call order; nil AzureDevOps spec / nil PR status; B10 org source; B3 credential caching; B12 response without Id.
== B4r2-1 (bitbucket cloud + DC) ==
- nil BitbucketCloud/DataCenter specs; cloud B8 SDK name field; B17 hash quoted; B5 typed-nil provider.
- DC B10 vs B9/B11/B12 pre-fetch recording; B2 NewRequest error text; B5 username requirement; B12 empty MergeSha always fails guard; B12/B14 empty mergeCommit.id; B18 empty commit id.
== C4r2-1 (api.v1alpha1) ==
- B1 "byte-identical to committed CRDs" uncheckable in sandbox; copyright header text/year unspecified; view.gen.ts needs make generate-ui-types (npm), not named; scratch .go files in WORKDIR get picked up by controller-gen; openapi-gen API-rule warnings expected (could say so).
== C4r2-2 ==
- copyright header text; B4 one init per file registering kind+List; B11 assertions vs root:false markers; B12 ClusterScmProviderKind vs literal; generate-ui-types not among listed targets.
== B4r2-2 ==
- "<%T>" brackets literal?; cloud B16 non-string state; B4 GetToken nil secret; dc B12 empty latestCommit; dc B4 provider name for nil provider; dc getPR recording (this one does not record; B4r2-1 does).
== C1r2-1 (cmd, cmd.demo) ==
- cmd B11.3/B11 log/exit wording; B16/B17/X2 panic messages "or similar"; B50 Run vs RunE; B14 nil instanceID logging.
- demo B2 context source (cmd.Context() nil under Execute); B12 reader per prompt loses buffered input (struct fields constrained); B39/B51/B61 wording; B20 missing current context.
== C1r2-2 ==
- cmd B50 Run vs RunE (this uses RunE); B11.1 Namespace() error path; B18 runCtx shutdown deferral; B30.8 manager error check blocking?; demo B2.12 wrapping; B39 parent ctx cancel; B50/B51 go-github Content/nil SHA.
== D11r2-1 (CTP controller) ==
- B13 non-TooMany List error wrapping; which TooMany error remembered; B33.4/B57 template-render error wrapping; B44 history-delete wrapper; B50/B51 event object & AlreadyExists; B53 nil autoMerge deref; B60 Generic events; B11 atomic status assignment; B33.4 trailing newline trimming; B12 hint/suffix order; Notes changeTransferPolicyResources helper underspecified; ctpPullRequestListOptions with no PS label.
== D11r2-2 ==
- B11 FindMatchingHydratorNote error; B33.6 encodeTrailerDescription wrapping; B44 inner PR list/Get messages; B42 history upsert wrapper; B53 return server object vs cached; B15 vs API ExternallyMergedOrClosed field; Notes should say changeTransferPolicyResources seeds the test git repo.
== C3r2-2 (test.scmserver) ==
- B-GH2 JWT exp/iat errors; B-RL2 stable number / BB threshold / GitLab Ratelimit-Resettime format; B19 dropped-connection status; B-MERGE refresh of other PRs; Azure route template/ResourceAreas literal/abandon-merged 400 text; B-FAULT2 Faults() not in API; B-BB1 empty title/description; B-GL1 single missing field wording; B-ARCH4 angle brackets; B-GT2 force_merge owner, Gitea combined-state precedence; B11 Init webhooks; B-BBDC1/2/4 order, <state> case, start version.
== D9r2-1 (PullRequest ctrl) ==
- B11/E2 CreateFailed on GetUrl failure; B14.1 MergeFailed on trailer step; B11 digest vs GetUrl order; B5/B33 releaseFinalizer NotFound; B29(c) old Terminating; E3 wrapping; B12 intent; status.externallyMergedOrClosed never mentioned.
== C3r2-1 (test.scmserver) ==
- B-GL1 single missing field; B-GH4 422 detail; B-REF PR head after source change; B-GH3 on smart HTTP; Azure OPTIONS/ResourceAreas auth, B-AZ7 label GUID numbering, B-AZ5 policy message; B-ARCH4 brackets; B-BB3 <n>; B-WH4 GitLab user_name/Bitbucket actor needed by webhook receiver; B-BBDC1/2/3 exception names, <state> case; Reset keeps ID counter.
- PROCESS NOTE: this agent ran the controller suite and an scm-server outside slot.sh (load 32) and its server initially wrote temp dirs under /tmp; stopped on request.
--- D10r2-1 (promotionstrategy) ---
B1: recover() allowed but no panic error text (reused "panic in reconciliation: %v"). B2: wrapped Get error wording unspecified. B9: calculateStatus when len(ctps)!=len(envs) or nil CTP unspecified; duplicate branch in status.environments — which wins unstated (kept first). B12/B13: wrap text for requeue-duration and rate-limiter errors not given. S4: 1h sweep cutoff strictness unspecified. B13/Purpose: does not say a PS created before its gate recovers only via the fast retries (maxFastAttempts 3) then 5 min; tests depend on gate appearing quickly. B17: owner-reference kind literal vs reflect unspecified.
--- D10r2-2 (promotionstrategy) ---
B1/B2: whether deferred status write is skipped on NotFound unclear. B9: nil/missing ctps[i] and duplicate branches unspecified. B16: empty commit-status list -> omit vs empty unspecified. B23/S4: whether a retry tick re-creates swept state unclear. B18: "exactly one call to utils.StampInstanceIDLabel" fragile if labels built in a helper; say explicitly. Notes: whether promotionStrategyResource (held-out test helper) calls setupInitialTestGitRepoOnServer is unstated.
--- D8r2-1 (changetransferpolicyhistory) ---
B4: %q slot values unspecified (used spec.RepositoryReference.Name / scmProvider.GetName()). B10.3: dedup proposed shas before LoadCommits unstated. B10.4: whether skipped failures are logged unstated. B11: partial value alongside error — keep or zero unstated; whether removeKnownTrailers runs on read failure unstated. B12/B13: error value to log for non-http(s) URL unstated. B20: For predicate form unclear; CTP map fn not named in API, non-CTP behaviour unstated.
--- D8r2-2 (changetransferpolicyhistory) ---
B10.3: first vs all GetTrailers values, dedup unstated; whether LoadCommitAndMetadataBlobs/LoadHistoryNotes are skipped on empty rev-list unstated. B11/Concepts: which value of a multi-valued trailer to use unstated (used first). B11: removeKnownTrailers on GetShaMetadataFromGit failure unstated. B4: %q arg and ObjectKey only "as the CTP controller does". B12/B13: missing phase trailer unhandled. B20: CTP map fn request not named. Notes vs B14: empty-key quirk conflicts with CRD MinLength=1.
--- D6r2-2 (webrequestcommitstatus) ---
API: predicate fn returns predicate.Funcs but import block omits predicate (and builder, controller, event, equality, metav1). B20/B21: Fake provider with empty Domain -> allowed host "" rejects every URL; tests' default fake has no domain — spec should say so. B21: whether hostMatches lowercases itself unstated. B26: message given as literal; format not stated. B4/B19: not stated that wrapping must preserve B26 text. B12: builder call order listed but irrelevant. B18: nil-response error wording unspecified. B17/B19: no named constants for 30s/60s timeouts.
--- D9r2-2 (pullrequest) ---
B11/B14.2: whether Warning event fires when helper fails on trailer step / GetUrl unstated. B11: labels not pushed until next reconcile after Create — say explicitly. B29(c): whether old object must also be Terminating unstated. B31: whether provider.GetUrl counts as provider.Get under text check unclear. B27: nil Spec.GitHub handling unstated. B5 releaseFinalizer: NotFound on release Update ignored or not unstated. Notes: pullRequestResources helper should say PR carries a valid >=40-char mergeSha (CRD constraint).
--- D2r2-1 (commitstatus, scmprovider, clusterscmprovider, gitrepository, controllerconfiguration) ---
controllerconfiguration Notes: "must provide a stand-in" for loadShippedControllerConfigurationForTests but not where — say "in a scratch _test.go". scmprovider B10 / clusterscmprovider B10 / gitrepository B8: "Delete events only" predicate — shared helper allowed? (sibling rewrites could collide; wrote inline). scmprovider B5.1 / clusterscmprovider B5: double List of dependents implied not stated; cluster pre-step error wording unspecified. commitstatus B7: nil spec.github -> error (MAY). commitstatus B3/B4: order of empty sha/phase vs already-published check unstated. commitstatus B9: wrap wording unspecified.
--- D6r2-1 (webrequestcommitstatus) ---
B21: "bare IPv6 literal has no port" wrong for unbracketed ::1 (url.Port() returns "1"); only [::1] behaves as described. B21 hostMatches lowercasing responsibility unclear. B19: nil secretRef error wording free. B19/B18: nil Secret and nil-response error text unspecified. B12: Named("webrequestcommitstatus") required though siblings don't call Named. B6/B7: should note engine only fires for envs whose PS proposed/activeCommitStatuses contain spec.key. B18: empty body -> json.Unmarshal fails -> "" not stated.
--- D3r2-1 (argocdcommitstatus) ---
B7/EX1: "failed to get Application" wrap for steps 1-3 odd for step 2 (cross-app check). B4: nil KubeConfigProvider unspecified. B8: inner wrap text for GetScmProviderAndSecretFromRepositoryReference/CreateGitOperationsProvider not given. B17/B19: per-cluster handler construction unstated; PS handler ClusterName empty? B16: controller name unstated; SkipNameValidation pointer vs value. B11: kind literal vs reflect. B12 vs B13: order of URL rendering vs previous-phase Get unstated.
--- D2r2-2 (commitstatus, scmprovider, clusterscmprovider, gitrepository, controllerconfiguration) ---
commitstatus B6: nil provider+nil error — original message ends in %!w(<nil>); wording free. commitstatus B7: nil spec.github -> error (MAY). commitstatus B2/B3: order of empty sha/phase check vs ensureControllerInstanceIDStable unstated. scmprovider B10/gitrepository B8/clusterscmprovider B10: Delete-only predicate construct unnamed. controllerconfiguration: non-NotFound Get error behaviour unstated. scmprovider/clusterscmprovider B5: double-wrap of checkDependencies errors unstated.
--- D3r2-2 (argocdcommitstatus) ---
B18: whether Update maps old and new (metric L5 increments twice) unstated. B7: partial applicationsSelected on mid-failure written by B1 — intended? B7 sort stability unstated. B16/B17: controller name / WithClusterNotFoundWrapper unstated. B2/B3/B4/B11/B14: wrap wording free. B8: wrapper for CreateGitOperationsProvider error unstated. B18: lastTransitionTime comparison (nil handling) unstated. Notes vs API: testArgoCDCommitStatusYAML stand-in needed for vet only noted in Notes.
--- D4r2-1 (scheduledcommitstatus) ---
B15/B17/B19: <tz> in `invalid timezone "<tz>"` — window field or resolved zone? B14: Next(now-duration) already > now-duration so "c+duration > now" filter is vacuous; real stop is c <= now. B15/B17: "latest end" compared as instants across zones — unstated. B17: whether all allow windows are validated after one is active unstated. B12: wrap wording free. B4 vs B6: spec-vs-status branch lookup easy to miss. Rule order B18-B20 out of sequence.
--- D5r2-2 (dependentssuccessfulcommitstatus) ---
B19: "PS environment at index >= 1" — spec.environments or status.environments? Legacy object with mismatched label skipped silently? B16: whether kept existing CS feeds B20 condition inheritance unstated. B17: previousPhase from child CS spec.phase vs previous status (TimedCS uses latter). B12.3: comparison helper unnamed. B9: duplicate dependsOn entries and in-degree counting unstated. B11/B12: no recursion guard on unvalidated graph. B21: wrap wording free. B23: Create/Delete/Generic "return true" vs zero predicate.Funcs.
--- P5r2-1 (timedcommitstatus) ---
B15: whether to call .Named unstated. B5-B9: env branch not in PS spec — skip vs error (ScheduledCS errors). B2/B4: log level for missing PS unstated. B14 vs B7: "pending with remaining>0" redundant. Literals jump L4->L6. API names processEnvironments/calculateRequeueDuration vs Freedom "names free"; calculateCommitStatusPhase mentioned but not declared.
--- D4r2-2 (scheduledcommitstatus) ---
B5/B3a/B4: order of status.environments reset vs branch validation not explicit. B4: ps.Name vs spec ref name. B12: wrap wording free. B14 vs B19: step cap stated twice; numbering out of order. B20: duplicate branch in status undefined. EX16: CRD rejects env with no allow/exclude window — not mentioned. Front matter lists internal.settings; API omits robfig/cron/v3 import.
--- D5r2-1 (dependentssuccessfulcommitstatus) ---
B19: spec vs status environments for "index >= 1"; whether OrphanedCommitStatusDeleted event fires on NotFound delete. B20 vs conditions package: CommitStatusesNotReady vs DependentsSuccessfulCommitStatusNotReady. B11: how to guarantee b not in its own ancestor list unstated. B16/B17: order of URL render vs apply-config build. B17: what object goes into the valid set for B19/B20. B6/B21: wrap wording partly given.
--- P5r2-2 (timedcommitstatus) ---
B15: .Named unstated. B9 vs API: tcs.Spec.CommitStatusKey() required but marked Deprecated in type file. B7/B8: pending with remaining 0 impossible — B14 check redundant. B11: event vs upserted-list order unstated. B2/B4: no Errors section though B4 requires strategy name in message. B5: nil vs empty list unstated. Literals: L5 missing.
--- P6r2-1 (gitcommitstatus) ---
EX1/EX6/B6.1: PS via promotionStrategyResource also needs a DependentsSuccessfulCommitStatus, else PS status never fills — unstated. EX8: direct reconciler must use managerClient (field index for orphan cleanup), EX8 says "Client". B6.3: partial error text. B4: not-found/get-failed wording unspecified. B8: non-bool run result handling unstated. B14: Named/WithOptions order irrelevant. B1-B4 vs B13: top-level "failed to process environments" wrap unspecified.
--- P6r2-2 (gitcommitstatus) ---
EX8: should name managerClient (k8sClient lacks controller-owner-UID field index -> "field label not supported"). B4: not-found wording open. B6.3: empty-SHA error text not given. B8: outer wrap level unspecified. Concepts/B6 vs API field comments: types describe pending phase + nil ExpressionResult on compile failure, spec says whole reconcile fails. B14: Named vs Watches order.
```
