# Blind rewrite status

Generated 2026-12-17 04:59 UTC. Each group is rewritten twice, independently, from its specs alone;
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
| A3 | internal.metrics, internal.webserver, internal.webserver.logr, ui.web, api.view.install, api.view.v1alpha1 | PASS | FAIL | ⚠️ failing — spec fix / re-run |
| A4 (+ctrl) | internal.utils, internal.utils.ordercommitstatusgate | - | running | in progress |
| A5 (+ctrl) | internal.webrequest, webrequestsimulator, webrequestsimulator.internal.simulate, webrequestsimulator.simulatortypes | PASS | running | in progress |
| A6 | internal.webhookreceiver | running | running | in progress |
| A7 | internal.apiserver | - | - | pending |
| B1 (+ctrl) | internal.scms, internal.scms.fake | - | - | pending |
| B2 (+scmserver) | internal.scms.gitlab, internal.scms.gitea, internal.scms.forgejo | - | - | pending |
| B3 (+scmserver) | internal.scms.azuredevops | - | - | pending |
| B4 (+scmserver) | internal.scms.bitbucket_cloud, internal.scms.bitbucket_datacenter | - | - | pending |
| C1 | cmd, cmd.demo | - | - | pending |
| C2 | hack.celcost, hack.view2ts, test.utils, test.scmserver.cmd | - | - | pending |
| C3 | test.scmserver | - | - | pending |
| C4 | api.v1alpha1 | - | - | pending |
| D1 | internal.controller--core | - | - | pending |
| D2 | internal.controller--commitstatus, internal.controller--scmprovider, internal.controller--clusterscmprovider, internal.controller--gitrepository, internal.controller--controllerconfiguration | - | - | pending |
| D3 | internal.controller--argocdcommitstatus | - | - | pending |
| D4 | internal.controller--scheduledcommitstatus | - | - | pending |
| D5 | internal.controller--dependentssuccessfulcommitstatus | - | - | pending |
| D6 | internal.controller--webrequestcommitstatus | - | - | pending |
| D7 | internal.controller--restoreactivecommit | - | - | pending |
| D8 | internal.controller--changetransferpolicyhistory | - | - | pending |
| D9 | internal.controller--pullrequest | - | - | pending |
| D10 | internal.controller--promotionstrategy | - | - | pending |
| D11 | internal.controller--changetransferpolicy | - | - | pending |
