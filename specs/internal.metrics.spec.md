---
specmd: 1
id: internal.metrics
title: Prometheus metrics (git, SCM, webhook, WebRequestCommitStatus, resource counts)
package: github.com/argoproj-labs/gitops-promoter/internal/metrics
dir: internal/metrics
implements:
  - internal/metrics/metrics.go
  - internal/metrics/resource_count.go
  - internal/metrics/server_filter.go
generated: []
tests:
  - internal/metrics/git_repository_labels_test.go
  - internal/metrics/resource_count_test.go
  - internal/metrics/scm_provider_metrics_test.go
  - internal/metrics/webrequest_commit_status_metrics_test.go
test_cmd: go test ./internal/metrics/
depends_on:
  - api.v1alpha1
  - internal.kinds
  - internal.types.conditions
  - internal.utils
---

## Purpose

Defines every custom Prometheus metric of the controller, registers them on controller-runtime's
global registry (`sigs.k8s.io/controller-runtime/pkg/metrics.Registry`) at package init, and offers
recording helpers used by the git layer ([[internal.git]]), SCM providers (`internal/scms/*`), the
webhook receiver ([[internal.webhookreceiver]]), controllers, and `cmd`. Also provides a periodic
runnable that publishes counts of promoter custom resources by readiness, and a request-logging filter
for the metrics HTTP server. Metrics are documented in `docs/monitoring/metrics.md`.

## Concepts

- **scope** (`v1alpha1.SCMCallScope`): an object (a `*GitRepository`, `*ScmProvider`,
  `*ClusterScmProvider`) that supplies label values via `SCMCallGitRepository()`,
  `SCMCallGitRepositoryNamespace()`, `SCMCallSCMProvider()`, `SCMCallSCMProviderNamespace()`,
  `SCMCallSCMProviderKind()` and `SCMCallAccount()`. Those methods live in [[api.v1alpha1]]; this unit
  only reads them. (E.g. a provider-only scope returns empty git_repository values; a GitRepository
  referencing a ClusterScmProvider returns empty scm_provider_namespace; scm_account is the lower-cased
  GitHub owner for GitHub repos and empty otherwise.)
- **git repository label mode** (`v1alpha1.MetricLabelMode`: `All`, `Counters`, `None`; set from
  ControllerConfiguration `spec.metrics.labels.gitRepository`): which metrics carry real
  `git_repository`/`git_repository_namespace` values; the others get `""` for both (the labels remain
  part of the label set).

## API

```go
package metrics

import (
	"context"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// GitOperation is the `operation` label of git_operations_* metrics.
type GitOperation string

const (
	GitOperationClone      GitOperation = "clone"
	GitOperationFetch      GitOperation = "fetch"
	GitOperationFetchNotes GitOperation = "fetch-notes"
	GitOperationPushNotes  GitOperation = "push-notes"
	GitOperationPull       GitOperation = "pull"
	GitOperationPush       GitOperation = "push"
	GitOperationLsRemote   GitOperation = "ls-remote"
)

// GitOperationResult is the `result` label of git_operations_* metrics.
type GitOperationResult string

const (
	GitOperationResultSuccess GitOperationResult = "success"
	GitOperationResultFailure GitOperationResult = "failure"
)

// GitOperationResultFromError returns Success for a nil error, Failure otherwise.
func GitOperationResultFromError(err error) GitOperationResult

// SCMAPI is the `api` label of scm_calls_* metrics.
type SCMAPI string

const (
	SCMAPICommitStatus SCMAPI = "CommitStatus"
	SCMAPIPullRequest  SCMAPI = "PullRequest"
	SCMAPIProvider     SCMAPI = "Provider" // provider-specific calls, e.g. listing GitHub App installations
)

// SCMOperation is the `operation` label of scm_calls_* metrics.
type SCMOperation string

const (
	SCMOperationCreate       SCMOperation = "create"
	SCMOperationUpdate       SCMOperation = "update"
	SCMOperationMerge        SCMOperation = "merge"
	SCMOperationClose        SCMOperation = "close"
	SCMOperationList         SCMOperation = "list"
	SCMOperationGet          SCMOperation = "get"
	SCMOperationAddLabels    SCMOperation = "add-labels"
	SCMOperationCreateLabel  SCMOperation = "create-label"
	SCMOperationListLabels   SCMOperation = "list-labels" // one call per page
	SCMOperationRemoveLabels SCMOperation = "remove-labels"
)

// GitHubSCMProviderOperation is a GitHub-specific `operation` label value.
type GitHubSCMProviderOperation string

const (
	GitHubSCMProviderOperationGetOrgInstallation  GitHubSCMProviderOperation = "get-org-installation"
	GitHubSCMProviderOperationGetUserInstallation GitHubSCMProviderOperation = "get-user-installation"
)

// RateLimit is the rate-limit information returned by an SCM API call.
type RateLimit struct {
	Limit          int           // max requests in the current window
	Remaining      int           // requests remaining in the current window
	ResetRemaining time.Duration // time until the window resets
}

// Metric collectors (see L1 for names, help, labels and buckets). The unexported ones are read
// directly by the unit's tests, so these exact variable names and Go types are required.
var (
	gitOperationsTotal                               *prometheus.CounterVec
	gitOperationsDurationSeconds                     *prometheus.HistogramVec
	scmCallsTotal                                    *prometheus.CounterVec
	scmCallsDurationSeconds                          *prometheus.HistogramVec
	scmCallsRateLimitLimit                           *prometheus.GaugeVec
	scmCallsRateLimitRemaining                       *prometheus.GaugeVec
	scmCallsRateLimitResetRemainingSeconds           *prometheus.GaugeVec
	webhookCallsTotal                                *prometheus.CounterVec
	webhookProcessingDurationSeconds                 *prometheus.HistogramVec
	webRequestCommitStatusHTTPRequestsTotal          *prometheus.CounterVec
	webRequestCommitStatusHTTPRequestDurationSeconds *prometheus.HistogramVec
	kubernetesResources                              *prometheus.GaugeVec

	// WebhookMissRetryPending tracks in-flight async webhook miss-retry goroutines.
	WebhookMissRetryPending prometheus.Gauge
	// FinalizerDependentCount tracks dependent resources blocking deletion.
	FinalizerDependentCount *prometheus.GaugeVec
	// ApplicationWatchEventsHandled counts ArgoCD application event handler calls.
	ApplicationWatchEventsHandled prometheus.Counter
)

// readinessBuckets enumerates all values of the `readiness` label, in this order.
var readinessBuckets = []string{"True", "False", "Unknown", ""}

const resourceCountInterval = 30 * time.Second

// SetGitRepositoryLabels sets the git repository label mode (B4–B6).
func SetGitRepositoryLabels(mode v1alpha1.MetricLabelMode)

// RecordGitOperation increments git_operations_total and observes git_operations_duration_seconds (B7).
func RecordGitOperation(gitRepo *v1alpha1.GitRepository, operation GitOperation, result GitOperationResult, duration time.Duration)

// RecordSCMCall records scm_calls_* and, when rateLimit != nil, the rate-limit gauges (B8–B10).
// operation is an SCMOperation or a provider-specific string type such as GitHubSCMProviderOperation.
func RecordSCMCall[O ~string](ctx context.Context, scope v1alpha1.SCMCallScope, api SCMAPI, operation O, responseCode int, duration time.Duration, rateLimit *RateLimit)

// RecordWebhookCall records webhook_calls_total and webhook_processing_duration_seconds (B11).
func RecordWebhookCall(ctpFound bool, responseCode int, duration time.Duration)

// IncWebhookMissRetryPending / DecWebhookMissRetryPending adjust WebhookMissRetryPending by ±1.
func IncWebhookMissRetryPending()
func DecWebhookMissRetryPending()

// RecordWebRequestCommitStatusHTTPRequest records the outbound HTTP metrics of a WebRequestCommitStatus (B12).
func RecordWebRequestCommitStatusHTTPRequest(wrcs *v1alpha1.WebRequestCommitStatus, responseCode int, duration time.Duration)

// readinessFromObject returns the Ready condition status of obj, or "" (B13).
func readinessFromObject(obj any) string

// resourceCountInformerSource is the cache subset used for counting; cache.Cache satisfies it.
type resourceCountInformerSource interface {
	List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
}

// refreshKubernetesResourceCounts updates promoter_kubernetes_resources once (B14–B16).
func refreshKubernetesResourceCounts(ctx context.Context, c resourceCountInformerSource, log logr.Logger, clusterScmProviderEnabled bool)

// ResourceCountRunnable periodically refreshes promoter_kubernetes_resources (manager.Runnable).
type ResourceCountRunnable struct {
	Cache                     resourceCountInformerSource
	ClusterScmProviderEnabled bool // whether ClusterScmProviders are counted
	tickInterval              time.Duration // delay between refreshes; <= 0 means resourceCountInterval
}

// NewResourceCountRunnable returns a runnable with Cache c (tickInterval zero).
func NewResourceCountRunnable(c cache.Cache, clusterScmProviderEnabled bool) *ResourceCountRunnable

// Start implements manager.Runnable (B17).
func (r *ResourceCountRunnable) Start(ctx context.Context) error

// ScrapeLogFilterProvider returns a metrics-server FilterProvider that logs each request (B18).
func ScrapeLogFilterProvider() func(*rest.Config, *http.Client) (metricsserver.Filter, error)
```

## Behavior

- **B1** All collectors are created at package-variable initialization with exactly the names, help,
  label names (in order) and buckets of L1.
- **B2** In `init`, these MUST be registered on controller-runtime's `metrics.Registry` with
  `MustRegister`: `gitOperationsTotal`, `gitOperationsDurationSeconds`, `scmCallsTotal`,
  `scmCallsDurationSeconds`, `scmCallsRateLimitLimit`, `scmCallsRateLimitRemaining`,
  `scmCallsRateLimitResetRemainingSeconds`, `webhookProcessingDurationSeconds`,
  `WebhookMissRetryPending`, `webRequestCommitStatusHTTPRequestsTotal`,
  `webRequestCommitStatusHTTPRequestDurationSeconds`, `FinalizerDependentCount`,
  `ApplicationWatchEventsHandled`, `kubernetesResources`. (`webhookCallsTotal` is created and
  incremented but is NOT registered — preserve this.)
- **B3** `GitOperationResultFromError(nil)` = `success`; any non-nil error = `failure`.
- **B4** Label mode state: a package-level mode, initially `MetricLabelModeAll`, guarded by a
  `sync.RWMutex`. "Counters keep repository" ⇔ mode ≠ `None`. "Histograms keep repository" ⇔ mode ∉
  {`Counters`, `None`}. (So the empty string behaves like `All`.)
- **B5** `SetGitRepositoryLabels(mode)` (under the write lock) stores the mode. If "counters keep
  repository" changed between old and new mode, it MUST `Reset()` `gitOperationsTotal` and
  `scmCallsTotal`. If "histograms keep repository" changed, it MUST `Reset()`
  `gitOperationsDurationSeconds` and `scmCallsDurationSeconds`. Metrics whose labelling does not change
  MUST NOT be reset (e.g. Counters→All resets only the two histograms and keeps counter series).
- **B6** Recording functions hold the read lock while reading the mode and writing the git/scm
  counter+histogram series, so a concurrent mode change cannot interleave.
- **B7** `RecordGitOperation` labels: `git_repository`=`gitRepo.Name`,
  `git_repository_namespace`=`gitRepo.Namespace`, `scm_provider`=`gitRepo.SCMCallSCMProvider()`,
  `scm_provider_namespace`=`gitRepo.SCMCallSCMProviderNamespace()`,
  `scm_provider_kind`=`gitRepo.SCMCallSCMProviderKind()`, `operation`, `result`. Increments
  `gitOperationsTotal` and observes `duration.Seconds()` on `gitOperationsDurationSeconds`; for each,
  if that metric does not keep the repository under the current mode, both repository label values
  are replaced by `""` (on a copy; the label names stay).
- **B8** `RecordSCMCall` labels: `git_repository`=`scope.SCMCallGitRepository()`,
  `git_repository_namespace`=`scope.SCMCallGitRepositoryNamespace()`, `scm_provider`,
  `scm_provider_namespace`, `scm_provider_kind` from the scope, `api`=`string(api)`,
  `operation`=`string(operation)`, `response_code`=`strconv.Itoa(responseCode)`. Increments
  `scmCallsTotal`, observes `scmCallsDurationSeconds`, with the same blanking rule as B7.
- **B9** `RecordSCMCall` then logs at `log.FromContext(ctx).V(1)` message `SCM API call` with keys
  `git_repository`, `git_repository_namespace`, `scm_provider`, `scm_provider_namespace`,
  `scm_provider_kind`, `scm_account`, `api`, `operation`, `response_code` (int), `duration_seconds`.
- **B10** When `rateLimit != nil`, set with labels `scm_provider`, `scm_provider_namespace`,
  `scm_provider_kind`, `scm_account`=`scope.SCMCallAccount()`: `scm_calls_rate_limit_limit` =
  `Limit`, `scm_calls_rate_limit_remaining` = `Remaining`,
  `scm_calls_rate_limit_reset_remaining_seconds` = `ResetRemaining.Seconds()`. Rate-limit gauges are
  never affected by the label mode.
- **B11** `RecordWebhookCall` labels `ctp_found`=`strconv.FormatBool(ctpFound)`,
  `response_code`=`strconv.Itoa(code)`; increments `webhookCallsTotal` and observes seconds on
  `webhookProcessingDurationSeconds`.
- **B12** `RecordWebRequestCommitStatusHTTPRequest` labels `namespace`=`wrcs.Namespace`,
  `name`=`wrcs.Name`, `response_code`=`strconv.Itoa(code)` (0 → `"0"`); increments the counter and
  observes seconds on the histogram.
- **B13** `readinessFromObject(obj)`: if obj implements `GetConditions() *[]metav1.Condition`, return
  `string(Status)` of the first condition whose Type is `Ready` (`conditions.Ready`); otherwise, or if
  absent, return `""`. Non-object values (e.g. `struct{}{}`) → `""`.
- **B14** `refreshKubernetesResourceCounts` iterates `kinds.All(utils.GetScheme())` in order and for each
  kind (`kinds.Kind`): skips `ControllerConfiguration` without listing it; skips `ClusterScmProvider`
  (`v1alpha1.ClusterScmProviderKind`) without listing it when `clusterScmProviderEnabled` is false.
- **B15** For other kinds it resolves the GVK via `apiutil.GVKForObject(obj, scheme)`, builds the list
  object `scheme.New(<group/version>, Kind+"List")` (must be a `client.ObjectList`), calls
  `c.List(ctx, list, client.UnsafeDisableDeepCopy)` exactly once per kind per refresh, counts items by
  `readinessFromObject`, and sets `promoter_kubernetes_resources{kind, readiness}` for EVERY value in
  `readinessBuckets` (missing buckets → 0).
- **B16** On any error for a kind (GVK, list type, List, iteration) it logs with `log.Error(err,
  "counting resources for promoter_kubernetes_resources metric", "kind", kind)`, sets all four
  readiness buckets of that kind to 0, and continues with the next kind.
- **B17** `ResourceCountRunnable.Start`: if `Cache` is nil return error
  `resource count runnable cache is nil`. Otherwise refresh immediately (logger
  `ctrl.Log.WithName("promoter-resource-counts")`), then refresh on a ticker every `tickInterval`
  (or `resourceCountInterval` = 30s when `<= 0`) until ctx is done, then return nil.
- **B18** `ScrapeLogFilterProvider()` returns a provider (ignoring its config/client args, never
  erroring) whose filter wraps the handler: it serves the request through a writer that captures the
  status code (default 200, updated on `WriteHeader`), then logs `log.Info("metrics HTTP request",
  "method", …, "remoteAddr", …, "userAgent", …, "status", <code>, "duration", <elapsed>)` using the
  logger passed to the filter.

## Literals

- **L1** Metric table (label order is normative; tests call `WithLabelValues` positionally):

  | var | name | type | labels | buckets |
  |---|---|---|---|---|
  | gitOperationsTotal | `git_operations_total` | counter vec | git_repository, git_repository_namespace, scm_provider, scm_provider_namespace, scm_provider_kind, operation, result | |
  | gitOperationsDurationSeconds | `git_operations_duration_seconds` | histogram vec | same as above | `prometheus.DefBuckets` |
  | scmCallsTotal | `scm_calls_total` | counter vec | git_repository, git_repository_namespace, scm_provider, scm_provider_namespace, scm_provider_kind, api, operation, response_code | |
  | scmCallsDurationSeconds | `scm_calls_duration_seconds` | histogram vec | same as scm_calls_total | `prometheus.DefBuckets` |
  | scmCallsRateLimitLimit | `scm_calls_rate_limit_limit` | gauge vec | scm_provider, scm_provider_namespace, scm_provider_kind, scm_account | |
  | scmCallsRateLimitRemaining | `scm_calls_rate_limit_remaining` | gauge vec | same | |
  | scmCallsRateLimitResetRemainingSeconds | `scm_calls_rate_limit_reset_remaining_seconds` | gauge vec | same | |
  | webhookCallsTotal | `webhook_calls_total` | counter vec | ctp_found, response_code | |
  | webhookProcessingDurationSeconds | `webhook_processing_duration_seconds` | histogram vec | ctp_found, response_code | default (unset) |
  | WebhookMissRetryPending | `webhook_miss_retry_pending` | gauge | — | |
  | webRequestCommitStatusHTTPRequestsTotal | `webrequest_commit_status_http_requests_total` | counter vec | namespace, name, response_code | |
  | webRequestCommitStatusHTTPRequestDurationSeconds | `webrequest_commit_status_http_request_duration_seconds` | histogram vec | namespace, name, response_code | `prometheus.DefBuckets` |
  | FinalizerDependentCount | `promoter_finalizer_dependent_resources` | gauge vec | resource_type, resource_name, namespace | |
  | ApplicationWatchEventsHandled | `application_watch_events_handled_total` | counter | — | |
  | kubernetesResources | `promoter_kubernetes_resources` | gauge vec | kind, readiness | |

- **L2** Help strings (informative, copy if convenient): `A counter of git clone operations.`,
  `A histogram of the duration of git clone operations.`, `A counter of SCM API calls.`,
  `A histogram of the duration of SCM API calls.`, `A gauge for the rate limit of SCM API calls.`,
  `A gauge for the remaining rate limit of SCM API calls.`,
  `A gauge for the remaining seconds until the SCM API rate limit resets.`,
  `A counter of webhook calls.`, `A histogram of the duration of webhook processing.`,
  `Current number of in-flight async webhook miss-retry goroutines.`,
  `Number of times the ArgoCD application event handler is called.`.

## State and Concurrency

- **S1** Collectors are process-global and registered once (init). The label mode is a global guarded
  by an RWMutex (B4–B6).

## Examples

- **EX1** Mode `Counters`, record fetch/success for repos `repo-a` and `repo-b` (namespace
  `repo-labels-test`, provider `repo-labels-provider`): `git_operations_total` has two series
  (`repo-a`, `repo-labels-test`, `repo-labels-provider`, `repo-labels-test`, `ScmProvider`, `fetch`,
  `success`) = 1 each; `git_operations_duration_seconds` has ONE series with `git_repository=""`,
  `git_repository_namespace=""` and 2 samples. Same pattern for scm_calls_* (`PullRequest`, `get`, `200`).
- **EX2** Mode `None`: counters and histograms each collapse to one series (counter value 2).
- **EX3** Counters → All: both histograms have 0 series; counter series remain.
- **EX4** `RecordSCMCall(ctx, &ClusterScmProvider{Name: "p"}, SCMAPIProvider,
  GitHubSCMProviderOperationGetOrgInstallation, 200, …, nil)` → `scm_calls_total{"", "", "p", "",
  "ClusterScmProvider", "Provider", "get-org-installation", "200"}` += 1.
- **EX5** GitHub repos owned by `org-a` and `Org-A` on the same provider share the rate-limit series with
  `scm_account="org-a"` (lower-casing is done by `SCMCallAccount` in [[api.v1alpha1]]).

## Freedom

- Help text wording; log wording except the B16 message (asserted by substring) and the `kind` key.
- How labels are copied for blanking; how the writer captures status.

## Notes

- If you add metrics, document them in `docs/monitoring/metrics.md`.
