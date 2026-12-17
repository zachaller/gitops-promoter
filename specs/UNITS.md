# Unit map

Every Go file in the module belongs to exactly one unit (`go run ./hack/speccheck -coverage`).
Unless a row says otherwise, a unit owns all `.go` files in its directory: non-test files go to
`implements` (or `generated` if they start with `// Code generated` or are `zz_generated.*`), and
`_test.go` files go to `tests`.

`hack/speccheck` and `hack/blindrewrite` are the spec tooling itself and are not specified.

## API and generated code

| Unit id | Dir | Notes |
|---|---|---|
| `api.v1alpha1` | api/v1alpha1 | CRD Go types + kubebuilder markers. zz_generated.* are `generated`. |
| `api.view.v1alpha1` | api/view/v1alpha1 | Aggregated-API view types. zz_generated.* are `generated`. |
| `api.view.install` | api/view/install | |
| `applyconfiguration` | applyconfiguration | `utils.go` is generated (applyconfiguration-gen). |
| `applyconfiguration.api.v1alpha1` | applyconfiguration/api/v1alpha1 | entirely generated |
| `applyconfiguration.internal` | applyconfiguration/internal | entirely generated |
| `internal.types.argocd` | internal/types/argocd | |
| `internal.types.conditions` | internal/types/conditions | |
| `internal.types.constants` | internal/types/constants | |

## Controllers (`internal/controller`, split by reconciler)

| Unit id | implements | tests |
|---|---|---|
| `internal.controller--core` | enqueue.go, event_utils.go, fieldindex.go, finalizer_utils.go | suite_test.go, test_manager_test.go, enqueue_test.go, fieldindex_test.go, finalizer_utils_test.go, finalizer_secret_cache_test.go, cache_application_crd_test.go, instanceid_drift_test.go, instanceid_gate_added_test.go, instanceid_migration_test.go, scmtarget_test.go |
| `internal.controller--changetransferpolicy` | changetransferpolicy_controller.go | changetransferpolicy_controller_test.go, changetransferpolicy_labels_test.go |
| `internal.controller--changetransferpolicyhistory` | changetransferpolicyhistory_controller.go | changetransferpolicyhistory_controller_test.go |
| `internal.controller--promotionstrategy` | promotionstrategy_controller.go | promotionstrategy_controller_test.go |
| `internal.controller--pullrequest` | pullrequest_controller.go | pullrequest_controller_test.go, pullrequest_controller_constraints_test.go, pullrequest_labels_test.go |
| `internal.controller--commitstatus` | commitstatus_controller.go | commitstatus_controller_test.go |
| `internal.controller--argocdcommitstatus` | argocdcommitstatus_controller.go | argocdcommitstatus_controller_test.go |
| `internal.controller--timedcommitstatus` | timedcommitstatus_controller.go | timedcommitstatus_controller_test.go |
| `internal.controller--gitcommitstatus` | gitcommitstatus_controller.go | gitcommitstatus_controller_test.go |
| `internal.controller--scheduledcommitstatus` | scheduledcommitstatus_controller.go | scheduledcommitstatus_controller_test.go |
| `internal.controller--dependentssuccessfulcommitstatus` | dependentssuccessfulcommitstatus_controller.go | dependentssuccessfulcommitstatus_controller_test.go |
| `internal.controller--webrequestcommitstatus` | webrequestcommitstatus_controller.go | webrequestcommitstatus_controller_test.go, webrequestcommitstatus_scm_redirect_test.go |
| `internal.controller--restoreactivecommit` | restoreactivecommit_controller.go | restoreactivecommit_controller_test.go |
| `internal.controller--scmprovider` | scmprovider_controller.go | scmprovider_controller_test.go |
| `internal.controller--clusterscmprovider` | clusterscmprovider_controller.go | clusterscmprovider_controller_test.go |
| `internal.controller--gitrepository` | gitrepository_controller.go | gitrepository_controller_test.go |
| `internal.controller--controllerconfiguration` | controllerconfiguration_controller.go | controllerconfiguration_controller_test.go |

## Libraries

| Unit id | Dir |
|---|---|
| `internal.git` | internal/git |
| `internal.gitauth` | internal/gitauth |
| `internal.utils` | internal/utils |
| `internal.utils.gitpaths` | internal/utils/gitpaths |
| `internal.utils.httpauth` | internal/utils/httpauth |
| `internal.utils.ordercommitstatusgate` | internal/utils/ordercommitstatusgate |
| `internal.labels` | internal/labels |
| `internal.kinds` | internal/kinds |
| `internal.version` | internal/version |
| `internal.k8sfault` | internal/k8sfault |
| `internal.cache` | internal/cache |
| `internal.certrotation` | internal/certrotation |
| `internal.metrics` | internal/metrics |
| `internal.settings` | internal/settings |
| `internal.webrequest` | internal/webrequest |
| `internal.webhookreceiver` | internal/webhookreceiver |
| `internal.apiserver` | internal/apiserver |
| `internal.webserver` | internal/webserver |
| `internal.webserver.logr` | internal/webserver/logr |

## SCM providers

| Unit id | Dir | Notes |
|---|---|---|
| `internal.scms` | internal/scms | provider interfaces |
| `internal.scms.github` | internal/scms/github | |
| `internal.scms.gitlab` | internal/scms/gitlab | |
| `internal.scms.gitea` | internal/scms/gitea | |
| `internal.scms.forgejo` | internal/scms/forgejo | |
| `internal.scms.azuredevops` | internal/scms/azuredevops | |
| `internal.scms.bitbucket_cloud` | internal/scms/bitbucket_cloud | |
| `internal.scms.bitbucket_datacenter` | internal/scms/bitbucket_datacenter | |
| `internal.scms.fake` | internal/scms/fake | in-memory provider used by controller tests |
| `internal.scms.mock` | internal/scms/mock | generated (mockery) |

## Binaries, tools, test infrastructure

| Unit id | Dir |
|---|---|
| `cmd` | cmd |
| `cmd.demo` | cmd/demo |
| `hack.celcost` | hack/celcost |
| `hack.view2ts` | hack/view2ts |
| `ui.web` | ui/web |
| `webrequestsimulator` | webrequestsimulator |
| `webrequestsimulator.internal.simulate` | webrequestsimulator/internal/simulate |
| `webrequestsimulator.simulatortypes` | webrequestsimulator/simulatortypes |
| `test.scmserver` | test/scmserver |
| `test.scmserver.cmd` | test/scmserver/cmd |
| `test.utils` | test/utils |
| `test.e2e` | test/e2e | tests only (needs a Kind cluster; `implements` lists none — the spec uses `generated: []` and documents the suite) |
