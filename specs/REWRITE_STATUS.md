# Blind rewrite status

Generated 2026-12-17 18:40 UTC. Each group is rewritten twice, independently, from its specs alone;
a group is **certified** when both rewrites pass `hack/blindrewrite/verify.sh` (held-out tests, build, vet,
codegen drift; +ctrl groups also run the full controller suite). Rewritten sources: `_rewrites/<group>-<n>/`.

A group that failed is re-written from the corrected spec; failed attempts stay listed. A group is certified once
two independent rewrites pass.

| Group | Units | Rewrite attempts | Status |
|---|---|---|---|
| P1 (pilot) | internal.labels | #1 PASS, #2 PASS | ✅ certified |
| P2 (pilot) | internal.utils.httpauth | #1 PASS, #2 PASS | ✅ certified |
| P3 (pilot) | internal.scms.github | #1 PASS, #2 PASS | ✅ certified |
| P4 (pilot) | internal.git | #1 PASS (pilot retry after spec fix), #2 PASS (pilot retry after spec fix) | ✅ certified |
| P5 (pilot) | internal.controller--timedcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| P6 (pilot) | internal.controller--gitcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| A1 (+ctrl) | internal.types.argocd, internal.types.conditions, internal.types.constants, internal.kinds, internal.version, internal.utils.gitpaths, internal.gitauth, internal.k8sfault | #1 PASS, #2 PASS | ✅ certified |
| A2 (+ctrl) | internal.cache, internal.certrotation, internal.settings | #1 PASS, #2 PASS | ✅ certified |
| A3 | internal.metrics, internal.webserver, internal.webserver.logr, ui.web, api.view.install, api.view.v1alpha1 | #1 PASS, #2 PASS | ✅ certified |
| A4 (+ctrl) | internal.utils, internal.utils.ordercommitstatusgate | #1 PASS, #2 PASS | ✅ certified |
| A5 (+ctrl) | internal.webrequest, webrequestsimulator, webrequestsimulator.internal.simulate, webrequestsimulator.simulatortypes | #1 PASS, #2 PASS | ✅ certified |
| A6 | internal.webhookreceiver | #1 PASS, #2 PASS | ✅ certified |
| A7 | internal.apiserver | #1 PASS, #2 PASS | ✅ certified |
| B1 (+ctrl) | internal.scms, internal.scms.fake | #1 PASS, #2 PASS | ✅ certified |
| B2 (+scmserver) | internal.scms.gitlab, internal.scms.gitea, internal.scms.forgejo | #1 PASS, #2 PASS | ✅ certified |
| B3 (+scmserver) | internal.scms.azuredevops | #1 PASS, #2 PASS | ✅ certified |
| B4 (+scmserver) | internal.scms.bitbucket_cloud, internal.scms.bitbucket_datacenter | #1 PASS, #2 PASS | ✅ certified |
| C1 | cmd, cmd.demo | #1 PASS, #2 PASS | ✅ certified |
| C2 | hack.celcost, hack.view2ts, test.utils, test.scmserver.cmd | #1 PASS, #2 PASS | ✅ certified |
| C3 | test.scmserver | #1 FAIL, #2 FAIL, #3 PASS, #4 PASS | ✅ certified |
| C4 | api.v1alpha1 | #1 PASS, #2 PASS | ✅ certified |
| D1 | internal.controller--core | #1 PASS, #2 PASS | ✅ certified |
| D2 | internal.controller--commitstatus, internal.controller--scmprovider, internal.controller--clusterscmprovider, internal.controller--gitrepository, internal.controller--controllerconfiguration | #1 PASS, #2 PASS | ✅ certified |
| D3 | internal.controller--argocdcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D4 | internal.controller--scheduledcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D5 | internal.controller--dependentssuccessfulcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D6 | internal.controller--webrequestcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D7 | internal.controller--restoreactivecommit | #1 PASS, #2 PASS | ✅ certified |
| D8 | internal.controller--changetransferpolicyhistory | #1 PASS, #2 PASS | ✅ certified |
| D9 | internal.controller--pullrequest | #1 PASS, #2 PASS | ✅ certified |
| D10 | internal.controller--promotionstrategy | #1 PASS, #2 PASS | ✅ certified |
| D11 | internal.controller--changetransferpolicy | #1 FAIL, #2 PASS, #3 PASS | ✅ certified |
| A2c | internal.certrotation | #1 PASS, #2 PASS | ✅ certified |

## Round 2: main @ e4bc2f3

After 103 upstream commits were merged, the specs of every changed unit were updated (`specs/MAIN_SYNC.md`) and every
group whose source changed was rewritten blind twice more against the new main. Groups whose source did not change
keep their round-1 rewrites, which are re-checked against the new tests by the whole-tree assembly below.

| Group | Units | Rewrite attempts | Status |
|---|---|---|---|
| P3r2 (+scmserver) | internal.scms.github | #1 PASS, #2 PASS | ✅ certified |
| P4r2 (+ctrl) | internal.git | #1 PASS, #2 PASS | ✅ certified |
| P5r2 | internal.controller--timedcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| P6r2 | internal.controller--gitcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| A2r2 (+ctrl) | internal.cache, internal.settings | #1 PASS, #2 PASS | ✅ certified |
| A4r2 (+ctrl) | internal.utils, internal.utils.ordercommitstatusgate | #1 PASS, #2 PASS | ✅ certified |
| A5r2 (+ctrl) | internal.webrequest, webrequestsimulator, webrequestsimulator.internal.simulate, webrequestsimulator.simulatortypes | #1 PASS, #2 PASS | ✅ certified |
| B1r2 (+ctrl) | internal.scms, internal.scms.fake | #1 PASS, #2 PASS | ✅ certified |
| B2r2 (+scmserver) | internal.scms.gitlab, internal.scms.gitea, internal.scms.forgejo | #1 PASS, #2 PASS | ✅ certified |
| B3r2 (+scmserver) | internal.scms.azuredevops | #1 PASS, #2 PASS | ✅ certified |
| B4r2 (+scmserver) | internal.scms.bitbucket_cloud, internal.scms.bitbucket_datacenter | #1 PASS, #2 PASS | ✅ certified |
| C1r2 | cmd, cmd.demo | #1 PASS, #2 PASS | ✅ certified |
| C3r2 | test.scmserver | #1 PASS, #2 PASS | ✅ certified |
| C4r2 | api.v1alpha1 | #1 PASS, #2 PASS | ✅ certified |
| D2r2 | internal.controller--commitstatus, internal.controller--scmprovider, internal.controller--clusterscmprovider, internal.controller--gitrepository, internal.controller--controllerconfiguration | #1 PASS, #2 PASS | ✅ certified |
| D3r2 | internal.controller--argocdcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D4r2 | internal.controller--scheduledcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D5r2 | internal.controller--dependentssuccessfulcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D6r2 | internal.controller--webrequestcommitstatus | #1 PASS, #2 PASS | ✅ certified |
| D8r2 | internal.controller--changetransferpolicyhistory | #1 PASS, #2 PASS | ✅ certified |
| D9r2 | internal.controller--pullrequest | #1 PASS, #2 PASS | ✅ certified |
| D10r2 | internal.controller--promotionstrategy | #1 PASS, #2 PASS | ✅ certified |
| D11r2 | internal.controller--changetransferpolicy | #1 PASS, #2 PASS | ✅ certified |

## Whole-tree assembly — round 1 (main @ 559b254)

Each group passing on its own does not prove the rewrites fit together, so two complete trees were assembled with
`hack/blindrewrite/assemble.sh <pick>`. Each tree starts from a sandbox with **all 62 rewritten units' sources and
tests removed**. It overlays one passing rewrite of every group (`_rewrites/<group>-<n>/`), regenerates the derived
code (deepcopy, CRDs, apply configurations, apiserver) from the *rewritten* API types, and then runs everything:
build, vet, codegen drift, every unit's held-out tests, the full controller suite, and the golden checks
(`promoter --help` output, CEL cost table, generated `view.gen.ts`).

| Tree | Composition | Build / vet / drift | Held-out tests (28 packages) | Controller suite | Golden (cmdhelp, celcost, view2ts) |
|---|---|---|---|---|---|
| A | first passing rewrite of every group (C3-3, D11-2, A2c-1) | ✅ / ✅ / no drift | ✅ all ok | ✅ 611 s | ✅ all ok |
| B | second passing rewrite of every group (C3-4, D11-3, A2c-2) | ✅ / ✅ / no drift | ✅ all ok | ✅ 622 s | ✅ all ok |

The two trees share no rewritten source file: every hand-written, non-test Go file in them was written blind from the specs.
Only the generated code (mock SCM, apply configurations, deepcopy, CRDs) and the held-out tests come from the generators and the original repository.

Two problems showed up only at assembly time; both are fixed.
- **Commit signing in the test network namespace.** This machine's global git config signs commits through a
  local service that the isolated namespace cannot reach, so `internal/git` tests failed. The original code
  failed the same way. `netns.sh` now turns off commit and tag signing.
- **`promoter controller --help` differed in both trees.** The `internal.certrotation` spec left flag help text
  free, but the CLI prints it. The spec now pins the four usage strings (B2). Group **A2c** re-wrote that unit
  twice, blind, and both rewrites pass with the golden `--help` check. The trees use A2c in place of A2's certrotation.

## Whole-tree assembly — round 2 (main @ e4bc2f3)

After merging 103 commits from main, the specs of every affected unit were updated (see the round-2 section of
the feedback log). Each of the 23 changed groups was then rewritten blind **twice more**, as `*r2` groups, from
the updated specs. All 46 round-2 rewrites passed on their first attempt; no spec fix was needed in between,
except one wording fix to `internal.git` E5, made while P4r2 was running. Unchanged groups keep their round-1
rewrites, which these trees re-check against the new tests.

| Tree | Composition | Build / vet / drift | Held-out tests (28 packages) | Controller suite | Golden (cmdhelp, celcost, view2ts) |
|---|---|---|---|---|---|
| A | rewrite #1 of every round-2 group; first passing round-1 rewrite of each unchanged group | ✅ / ✅ / no drift | ✅ all ok | ✅ 697 s | ✅ all ok |
| B | rewrite #2 of every round-2 group; second passing round-1 rewrite of each unchanged group | ✅ / ✅ / no drift | ✅ all ok | ✅ 721 s | ✅ all ok |

One harness problem showed up only at assembly time, and it is fixed. `golden.sh` cached the original's output
once, so `view2ts` was first compared against the **pre-merge** original and failed: main had replaced
`lastRequestTime`/`lastResponseStatusCode` with a `lastRequest` object. The cache is now keyed by the original's
last code commit. With a fresh original, all three golden checks pass on both trees.
