# Full blind-rewrite plan

Units are rewritten in **groups** (several small, related units in one sandbox, by one rewriter), two
independent rewrites per group. A group is certified when both rewrites pass
`hack/blindrewrite/verify.sh <units> <workdir>`, which also checks that code generation reproduces the
original CRDs/RBAC/deepcopy/applyconfiguration/openapi exactly. Groups marked **+ctrl** also run the
full controller suite (`EXTRA_TEST_CMD`), because most behavior of those libraries is observed there.
Machine limits: at most 4 rewriters at once; at most 2 test suites at once (`slot.sh`).

Final step: assemble one certified rewrite of every group into a single tree and run the whole suite.

| Group | Units | Extra |
|---|---|---|
| P1–P6 | pilot: labels, utils.httpauth, scms.github, git, controller--timedcommitstatus, controller--gitcommitstatus | done in pilot |
| A1 | internal.types.argocd, internal.types.conditions, internal.types.constants, internal.kinds, internal.version, internal.utils.gitpaths, internal.gitauth, internal.k8sfault | +ctrl |
| A2 | internal.cache, internal.certrotation, internal.settings | +ctrl |
| A3 | internal.metrics, internal.webserver, internal.webserver.logr, ui.web, api.view.install, api.view.v1alpha1 | |
| A4 | internal.utils, internal.utils.ordercommitstatusgate | +ctrl |
| A5 | internal.webrequest, webrequestsimulator, webrequestsimulator.internal.simulate, webrequestsimulator.simulatortypes | +ctrl |
| A6 | internal.webhookreceiver | |
| A7 | internal.apiserver | |
| B1 | internal.scms, internal.scms.fake | +ctrl |
| B2 | internal.scms.gitlab, internal.scms.gitea, internal.scms.forgejo | scmserver suite |
| B3 | internal.scms.azuredevops | scmserver suite |
| B4 | internal.scms.bitbucket_cloud, internal.scms.bitbucket_datacenter | scmserver suite |
| C1 | cmd, cmd.demo | build only (no tests) |
| C2 | hack.celcost, hack.view2ts, test.utils, test.scmserver.cmd | |
| C3 | test.scmserver | |
| C4 | api.v1alpha1 | gen drift is the main check |
| D1 | internal.controller--core | |
| D2 | controller--commitstatus, --scmprovider, --clusterscmprovider, --gitrepository, --controllerconfiguration | |
| D3 | controller--argocdcommitstatus | |
| D4 | controller--scheduledcommitstatus | |
| D5 | controller--dependentssuccessfulcommitstatus | |
| D6 | controller--webrequestcommitstatus | |
| D7 | controller--restoreactivecommit | |
| D8 | controller--changetransferpolicyhistory | |
| D9 | controller--pullrequest | |
| D10 | controller--promotionstrategy | |
| D11 | controller--changetransferpolicy | |

Generated-only units (applyconfiguration*, internal.scms.mock) and test-only test.e2e are not rewritten.
