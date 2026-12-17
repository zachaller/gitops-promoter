# Blind rewrite status

Generated 2026-12-17 09:16 UTC. Each group is rewritten twice, independently, from its specs alone;
a group is **certified** when both rewrites pass `hack/blindrewrite/verify.sh` (held-out tests, build, vet,
codegen drift; +ctrl groups also run the full controller suite). Rewritten sources: `_rewrites/<group>-<n>/`.

A group that failed is re-written from the corrected spec; failed attempts stay listed. A group is certified once
two independent rewrites pass.

| Group | Units | Rewrite attempts | Status |
|---|---|---|---|
| P1 (pilot) | internal.labels | #1 PASS, #2 PASS | ✅ certified |
| P2 (pilot) | internal.utils.httpauth | #1 PASS, #2 PASS | ✅ certified |
| P3 (pilot) | internal.scms.github | #1 PASS, #2 PASS | ✅ certified |
| P4 (pilot) | internal.git | #1 PASS (round 2), #2 PASS (round 2) | ✅ certified |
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
| A2c | internal.certrotation | #1 PASS, #2 running | in progress |
