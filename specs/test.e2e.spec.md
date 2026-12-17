---
specmd: 1
id: test.e2e
title: End-to-end suite against a Kind cluster (operator deployment and SCM provider promotions)
package: github.com/argoproj-labs/gitops-promoter/test/e2e
dir: test/e2e
implements: []
generated: []
tests:
  - test/e2e/e2e_suite_test.go
  - test/e2e/e2e_test.go
  - test/e2e/scm_providers_test.go
test_cmd: make test-e2e
depends_on:
  - test.utils
  - test.scmserver
  - test.scmserver.cmd
  - api.v1alpha1
---

## Purpose

This unit is **tests only**: there is no implementation to rewrite. The spec documents what the e2e suite
verifies so that rewrites of the units it exercises (the whole operator: `cmd`, controllers, SCM providers,
webhook receiver, manifests under `config/`, the Makefile image targets, [[test.utils]], [[test.scmserver]] and
[[test.scmserver.cmd]]) keep it passing. It needs Docker, Kind (cluster name from `KIND_CLUSTER`, default
`kind`), `kubectl` and `make`; `make test-e2e` runs
`go test ./test/e2e/ -v -timeout 30m -ginkgo.v -ginkgo.junit-report=$(CURDIR)/e2e-junit.xml`.

## API

```go
package e2e // test files only (package e2e); no exported or implementation identifiers
```

## Behavior

### Suite and operator deployment (`e2e_suite_test.go`, `e2e_test.go`)

- **B1** `TestE2E` registers Gomega's fail handler and runs Ginkgo suite `e2e suite`. The top-level
  `Describe("controller", Ordered)`:
  - BeforeAll: install the Prometheus operator and cert-manager ([[test.utils]]); install the Argo CD
    Application CRD from `test/external_crds/argoproj.io_applications.yaml` unless the cluster already has it;
    create namespace `promoter-system`.
  - AfterAll: uninstall both bundles, delete the namespace, and remove the Application CRD if the suite
    installed it.
- **B2** "Operator should run successfully": `make docker-build IMAGE_TAG=0.0.0-test-e2e` (plus `COVER=1` when
  env `E2E_COVERAGE=1`), `kind load` the image `quay.io/argoprojlabs/gitops-promoter:0.0.0-test-e2e`,
  `make install`, `make deploy IMAGE_TAG=0.0.0-test-e2e`. Verifies the `controller-manager` container runs exactly
  that image. With coverage, creates `/var/promoter-cover` in the `<cluster>-control-plane` node (docker exec),
  and patches the deployment with env `GOCOVERDIR` and a hostPath volume there. Then waits until exactly one
  `control-plane=controller-manager` pod exists and is `Running`.
- **B3** "Dashboard Aggregation API" is skipped unless env `RUN_APISERVER_E2E` is set; when run it applies
  `config/apiserver/certs-builtin` and `config/apiserver/certs-builtin-controller/rbac.yaml`, adds
  `--apiserver-cert-rotation` to the manager args, sets the `promoter-apiserver` image to the e2e image, waits
  (3m) for APIService `v1alpha1.view.promoter.argoproj.io` to be `Available=True`, and (1m) for
  `kubectl get promotionstrategydetails -A` to succeed.

### SCM providers (`scm_providers_test.go`, `Context("SCM providers", Ordered)`)

- **B4** Setup (BeforeAll):
  - `make docker-build-scm-server` builds `scm-server:e2e` from `test/scmserver/Dockerfile`; load into Kind.
  - Generate a CA and serving cert (`scmserver.GenerateCA` / `GenerateServingCert`) for
    `scm-server.scm-server.svc`, `scm-server.scm-server.svc.cluster.local`, `localhost`, `127.0.0.1`; create
    secret `scm-server-tls` (`tls.crt`, `tls.key`, `ca.crt`) in namespace `scm-server`; apply
    `test/scmserver/deploy` (Deployment + Service, ports 9000–9007; readiness `GET /healthz` on 9000); wait for
    rollout.
  - Patch ControllerConfiguration `promoter-controller-configuration` so every reconciler's
    `requeueDuration` is 1h (only webhooks and watches drive promotions) and the PullRequest rate limiter is
    `maxOf[bucket{qps:10,bucket:100}, fastSlow{fastDelay:1s, slowDelay:5s, maxFastAttempts:3}]`.
  - Mount the CA into the manager and set `SSL_CERT_FILE` and `GIT_SSL_CAINFO` to it; wait for rollout.
  - `kubectl port-forward` the admin API to local port 19000 and wait for it; register token `e2e-token` for
    every provider and GitHub App `424242` (suite RSA key) with installation `4242420` for the GitHub owner;
    create namespace `scm-e2e`.
  - Every scenario runs **concurrently for all seven providers** (`scmserver.AllProviders`), each with its own
    repo, ScmProvider (domain `scm-server.scm-server.svc:<port>`, port 9001..9007), Secret, GitRepository and
    PromotionStrategy (environments `environment/development`, `environment/staging`), and webhooks subscribed
    to `http://promoter-webhook-receiver.promoter-system.svc:3333/`. On failure it prints server diagnostics
    (PRs, deliveries, requests).
- **B5** "promotes through the provider's API with the real provider implementation" (autoMerge): after
  hydrating a dry commit to every `-next` branch, push webhooks to the receiver are delivered with status 204;
  for each environment a PR is merged by the controller and the branch tip equals its `MergeCommitSHA`; merge
  pushes are delivered too; a `dependents-successful` commit status exists on the provider; all PullRequest
  resources are finalized (deleted). For Azure DevOps every PR is `merged` with
  `MergedAt − CompletionRequestedAt ≥ 1s` (the controller waits for the asynchronous completion instead of
  abandoning the PR).
- **B6** "holds a promotion on a proposed commit status and follows the proposal when it moves": development has
  `proposedCommitStatuses: [e2e-gate]` (CommitStatus resources set the gate). With the gate pending on the first
  proposal the PR is held open; a second dry commit moves the proposal; passing the gate on the stale first SHA
  does not merge; passing it on the second SHA merges, and both environments report the second dry SHA active.
- **B7** "promotes pull requests a person merges on the provider with a merge or a squash commit" (autoMerge
  off): the suite merges via admin `PullRequestAction{merge|merge squash}`; the PullRequest resource is finalized,
  the merged PR appears in the ChangeTransferPolicy history of that environment, and every environment reports
  the dry SHA as active.
- **B8** "opens a new pull request when a person closes one on the provider" (requeue temporarily 5s): admin
  `close`; the server delivers the PR closed event to the receiver (accepted, ignored); the controller opens a
  new PR for the same proposed commit, tracks only the new one, and promotes through it.
- **B9** "waits for a merge the provider blocks until a required status passes": admin `SetProtection` with
  `e2e-required` on development; the controller decides to merge but the PR stays open for at least 8s while the
  provider refuses; once a CommitStatus `e2e-required` succeeds on the PR head, the merge retries (slowDelay 5s)
  and both environments promote.
  For Azure DevOps the test SCM server refuses the completion request synchronously while the required status
  has not passed ([[test.scmserver#B-AZ5]]), so the provider's Merge returns an error and the controller
  retries as for the other providers. (`Behavior.AzureAsyncCompletionFailures` models the alternative, an
  accepted completion that fails later; the Azure provider's Merge then waits for the completion and returns
  an error, so the controller retries the same way.)
- **B10** Each scenario has a 12-minute node timeout; per-step polling uses a 5-minute promotion timeout.

## Freedom

- None for this unit's files (they are tests). Rewritten units only need to keep these observable behaviors.

## Notes

- Cannot run without a Kind cluster and Docker; blind rewrites will usually rely on the unit suites
  (`test/scmserver`, controller tests) and treat this suite as an integration check.
