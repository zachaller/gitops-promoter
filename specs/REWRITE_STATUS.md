# Blind rewrite status

Generated 2026-12-17 08:17 UTC. Each group is rewritten twice, independently, from its specs alone;
a group is **certified** when both rewrites pass `hack/blindrewrite/verify.sh` (held-out tests, build, vet,
codegen drift; +ctrl groups also run the full controller suite). Rewritten sources: `_rewrites/<group>-<n>/`.

| Group | Units | Rewrite 1 | Rewrite 2 | Status |
|---|---|---|---|---|
| P1 (pilot) | internal.labels | PASS | PASS | ✅ certified |
| P2 (pilot) | internal.utils.httpauth | PASS | PASS | ✅ certified |
| P3 (pilot) | internal.scms.github | PASS | PASS | ✅ certified |
| P4 (pilot) | internal.git | PASS (round 2) | PASS (round 2) | ✅ certified |
| P5 (pilot) | internal.controller--timedcommitstatus | PASS | PASS | ✅ certified |
| P6 (pilot) | internal.controller--gitcommitstatus | PASS | PASS | ✅ certified |
| A1 (+ctrl) | internal.types.argocd, internal.types.conditions, internal.types.constants, internal.kinds, internal.version, internal.utils.gitpaths, internal.gitauth, internal.k8sfault | PASS | PASS | ✅ certified |
| A2 (+ctrl) | internal.cache, internal.certrotation, internal.settings | PASS | PASS | ✅ certified |
| A3 | internal.metrics, internal.webserver, internal.webserver.logr, ui.web, api.view.install, api.view.v1alpha1 | PASS | PASS | ✅ certified |
| A4 (+ctrl) | internal.utils, internal.utils.ordercommitstatusgate | PASS | PASS | ✅ certified |
| A5 (+ctrl) | internal.webrequest, webrequestsimulator, webrequestsimulator.internal.simulate, webrequestsimulator.simulatortypes | PASS | PASS | ✅ certified |
| A6 | internal.webhookreceiver | PASS | PASS | ✅ certified |
| A7 | internal.apiserver | PASS | PASS | ✅ certified |
| B1 (+ctrl) | internal.scms, internal.scms.fake | PASS | PASS | ✅ certified |
| B2 (+scmserver) | internal.scms.gitlab, internal.scms.gitea, internal.scms.forgejo | PASS | PASS | ✅ certified |
| B3 (+scmserver) | internal.scms.azuredevops | PASS | PASS | ✅ certified |
| B4 (+scmserver) | internal.scms.bitbucket_cloud, internal.scms.bitbucket_datacenter | PASS | PASS | ✅ certified |
| C1 | cmd, cmd.demo | PASS | PASS | ✅ certified |
| C2 | hack.celcost, hack.view2ts, test.utils, test.scmserver.cmd | PASS | PASS | ✅ certified |
| C3 | test.scmserver | FAIL | FAIL | ⚠️ failing — spec fix / re-run |
| C4 | api.v1alpha1 | PASS | PASS | ✅ certified |
| D1 | internal.controller--core | PASS | PASS | ✅ certified |
| D2 | internal.controller--commitstatus, internal.controller--scmprovider, internal.controller--clusterscmprovider, internal.controller--gitrepository, internal.controller--controllerconfiguration | PASS | PASS | ✅ certified |
| D3 | internal.controller--argocdcommitstatus | PASS | PASS | ✅ certified |
| D4 | internal.controller--scheduledcommitstatus | PASS | PASS | ✅ certified |
| D5 | internal.controller--dependentssuccessfulcommitstatus | PASS | PASS | ✅ certified |
| D6 | internal.controller--webrequestcommitstatus | PASS | PASS | ✅ certified |
| D7 | internal.controller--restoreactivecommit | PASS | PASS | ✅ certified |
| D8 | internal.controller--changetransferpolicyhistory | PASS | PASS | ✅ certified |
| D9 | internal.controller--pullrequest | PASS | PASS | ✅ certified |
| D10 | internal.controller--promotionstrategy | PASS | PASS | ✅ certified |
| D11 | internal.controller--changetransferpolicy | FAIL | running | ⚠️ failing — spec fix / re-run |
