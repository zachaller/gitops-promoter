// Package metrics defines the custom Prometheus metrics of the promoter controller and helpers to record them.
package metrics

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// GitOperation is the `operation` label of git_operations_* metrics.
type GitOperation string

const (
	// GitOperationClone is a git clone.
	GitOperationClone GitOperation = "clone"
	// GitOperationFetch is a git fetch.
	GitOperationFetch GitOperation = "fetch"
	// GitOperationFetchNotes is a git fetch of notes refs.
	GitOperationFetchNotes GitOperation = "fetch-notes"
	// GitOperationPushNotes is a git push of notes refs.
	GitOperationPushNotes GitOperation = "push-notes"
	// GitOperationPull is a git pull.
	GitOperationPull GitOperation = "pull"
	// GitOperationPush is a git push.
	GitOperationPush GitOperation = "push"
	// GitOperationLsRemote is a git ls-remote.
	GitOperationLsRemote GitOperation = "ls-remote"
)

// GitOperationResult is the `result` label of git_operations_* metrics.
type GitOperationResult string

const (
	// GitOperationResultSuccess marks a successful git operation.
	GitOperationResultSuccess GitOperationResult = "success"
	// GitOperationResultFailure marks a failed git operation.
	GitOperationResultFailure GitOperationResult = "failure"
)

// GitOperationResultFromError returns Success for a nil error, Failure otherwise.
func GitOperationResultFromError(err error) GitOperationResult {
	if err == nil {
		return GitOperationResultSuccess
	}
	return GitOperationResultFailure
}

// SCMAPI is the `api` label of scm_calls_* metrics.
type SCMAPI string

const (
	// SCMAPICommitStatus is the commit status API.
	SCMAPICommitStatus SCMAPI = "CommitStatus"
	// SCMAPIPullRequest is the pull request API.
	SCMAPIPullRequest SCMAPI = "PullRequest"
	// SCMAPIProvider is used for provider-specific calls, e.g. listing GitHub App installations.
	SCMAPIProvider SCMAPI = "Provider"
)

// SCMOperation is the `operation` label of scm_calls_* metrics.
type SCMOperation string

const (
	// SCMOperationCreate is a create call.
	SCMOperationCreate SCMOperation = "create"
	// SCMOperationUpdate is an update call.
	SCMOperationUpdate SCMOperation = "update"
	// SCMOperationMerge is a merge call.
	SCMOperationMerge SCMOperation = "merge"
	// SCMOperationClose is a close call.
	SCMOperationClose SCMOperation = "close"
	// SCMOperationList is a list call.
	SCMOperationList SCMOperation = "list"
	// SCMOperationGet is a get call.
	SCMOperationGet SCMOperation = "get"
	// SCMOperationAddLabels is a call adding labels.
	SCMOperationAddLabels SCMOperation = "add-labels"
	// SCMOperationCreateLabel is a call creating a label.
	SCMOperationCreateLabel SCMOperation = "create-label"
	// SCMOperationListLabels is a call listing labels (one call per page).
	SCMOperationListLabels SCMOperation = "list-labels"
	// SCMOperationRemoveLabels is a call removing labels.
	SCMOperationRemoveLabels SCMOperation = "remove-labels"
)

// GitHubSCMProviderOperation is a GitHub-specific `operation` label value.
type GitHubSCMProviderOperation string

const (
	// GitHubSCMProviderOperationGetOrgInstallation looks up an organization's App installation.
	GitHubSCMProviderOperationGetOrgInstallation GitHubSCMProviderOperation = "get-org-installation"
	// GitHubSCMProviderOperationGetUserInstallation looks up a user's App installation.
	GitHubSCMProviderOperationGetUserInstallation GitHubSCMProviderOperation = "get-user-installation"
)

// RateLimit is the rate-limit information returned by an SCM API call.
type RateLimit struct {
	// Limit is the max requests in the current window.
	Limit int
	// Remaining is the number of requests remaining in the current window.
	Remaining int
	// ResetRemaining is the time until the window resets.
	ResetRemaining time.Duration
}

var (
	gitOperationLabels = []string{"git_repository", "git_repository_namespace", "scm_provider", "scm_provider_namespace", "scm_provider_kind", "operation", "result"}
	scmCallLabels      = []string{"git_repository", "git_repository_namespace", "scm_provider", "scm_provider_namespace", "scm_provider_kind", "api", "operation", "response_code"}
	rateLimitLabels    = []string{"scm_provider", "scm_provider_namespace", "scm_provider_kind", "scm_account"}
	webhookLabels      = []string{"ctp_found", "response_code"}
	webRequestLabels   = []string{"namespace", "name", "response_code"}
)

var (
	gitOperationsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "git_operations_total",
		Help: "A counter of git clone operations.",
	}, gitOperationLabels)

	gitOperationsDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "git_operations_duration_seconds",
		Help:    "A histogram of the duration of git clone operations.",
		Buckets: prometheus.DefBuckets,
	}, gitOperationLabels)

	scmCallsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "scm_calls_total",
		Help: "A counter of SCM API calls.",
	}, scmCallLabels)

	scmCallsDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "scm_calls_duration_seconds",
		Help:    "A histogram of the duration of SCM API calls.",
		Buckets: prometheus.DefBuckets,
	}, scmCallLabels)

	scmCallsRateLimitLimit = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "scm_calls_rate_limit_limit",
		Help: "A gauge for the rate limit of SCM API calls.",
	}, rateLimitLabels)

	scmCallsRateLimitRemaining = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "scm_calls_rate_limit_remaining",
		Help: "A gauge for the remaining rate limit of SCM API calls.",
	}, rateLimitLabels)

	scmCallsRateLimitResetRemainingSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "scm_calls_rate_limit_reset_remaining_seconds",
		Help: "A gauge for the remaining seconds until the SCM API rate limit resets.",
	}, rateLimitLabels)

	webhookCallsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webhook_calls_total",
		Help: "A counter of webhook calls.",
	}, webhookLabels)

	webhookProcessingDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "webhook_processing_duration_seconds",
		Help: "A histogram of the duration of webhook processing.",
	}, webhookLabels)

	webRequestCommitStatusHTTPRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "webrequest_commit_status_http_requests_total",
		Help: "A counter of completed outbound HTTP requests made by WebRequestCommitStatus reconciliation.",
	}, webRequestLabels)

	webRequestCommitStatusHTTPRequestDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "webrequest_commit_status_http_request_duration_seconds",
		Help:    "A histogram of the duration of outbound HTTP requests made by WebRequestCommitStatus reconciliation.",
		Buckets: prometheus.DefBuckets,
	}, webRequestLabels)

	kubernetesResources = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "promoter_kubernetes_resources",
		Help: "Number of promoter.argoproj.io custom resources in the local cluster, by kind and readiness.",
	}, []string{"kind", "readiness"})

	// WebhookMissRetryPending tracks in-flight async webhook miss-retry goroutines.
	WebhookMissRetryPending = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "webhook_miss_retry_pending",
		Help: "Current number of in-flight async webhook miss-retry goroutines.",
	})

	// FinalizerDependentCount tracks dependent resources blocking deletion.
	FinalizerDependentCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "promoter_finalizer_dependent_resources",
		Help: "Number of dependent resources preventing deletion of a resource.",
	}, []string{"resource_type", "resource_name", "namespace"})

	// ApplicationWatchEventsHandled counts ArgoCD application event handler calls.
	ApplicationWatchEventsHandled = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "application_watch_events_handled_total",
		Help: "Number of times the ArgoCD application event handler is called.",
	})
)

func init() {
	// webhookCallsTotal is intentionally not registered.
	metrics.Registry.MustRegister(
		gitOperationsTotal,
		gitOperationsDurationSeconds,
		scmCallsTotal,
		scmCallsDurationSeconds,
		scmCallsRateLimitLimit,
		scmCallsRateLimitRemaining,
		scmCallsRateLimitResetRemainingSeconds,
		webhookProcessingDurationSeconds,
		WebhookMissRetryPending,
		webRequestCommitStatusHTTPRequestsTotal,
		webRequestCommitStatusHTTPRequestDurationSeconds,
		FinalizerDependentCount,
		ApplicationWatchEventsHandled,
		kubernetesResources,
	)
}

var (
	gitRepositoryLabelsMu   sync.RWMutex
	gitRepositoryLabelsMode = v1alpha1.MetricLabelModeAll
)

// countersKeepRepository reports whether counters carry git repository label values under mode.
func countersKeepRepository(mode v1alpha1.MetricLabelMode) bool {
	return mode != v1alpha1.MetricLabelModeNone
}

// histogramsKeepRepository reports whether histograms carry git repository label values under mode.
func histogramsKeepRepository(mode v1alpha1.MetricLabelMode) bool {
	return mode != v1alpha1.MetricLabelModeCounters && mode != v1alpha1.MetricLabelModeNone
}

// SetGitRepositoryLabels sets which metrics carry the git_repository and git_repository_namespace label values.
// Metrics whose labelling changes are reset so that stale series with the old labelling disappear.
func SetGitRepositoryLabels(mode v1alpha1.MetricLabelMode) {
	gitRepositoryLabelsMu.Lock()
	defer gitRepositoryLabelsMu.Unlock()

	old := gitRepositoryLabelsMode
	gitRepositoryLabelsMode = mode

	if countersKeepRepository(old) != countersKeepRepository(mode) {
		gitOperationsTotal.Reset()
		scmCallsTotal.Reset()
	}
	if histogramsKeepRepository(old) != histogramsKeepRepository(mode) {
		gitOperationsDurationSeconds.Reset()
		scmCallsDurationSeconds.Reset()
	}
}

// withoutRepository returns a copy of labels with the first two (repository) values blanked when keep is false.
func withoutRepository(labels []string, keep bool) []string {
	if keep {
		return labels
	}
	out := make([]string, len(labels))
	copy(out, labels)
	out[0] = ""
	out[1] = ""
	return out
}

// RecordGitOperation increments git_operations_total and observes git_operations_duration_seconds.
func RecordGitOperation(gitRepo *v1alpha1.GitRepository, operation GitOperation, result GitOperationResult, duration time.Duration) {
	labels := []string{
		gitRepo.Name,
		gitRepo.Namespace,
		gitRepo.SCMCallSCMProvider(),
		gitRepo.SCMCallSCMProviderNamespace(),
		gitRepo.SCMCallSCMProviderKind(),
		string(operation),
		string(result),
	}

	gitRepositoryLabelsMu.RLock()
	defer gitRepositoryLabelsMu.RUnlock()
	mode := gitRepositoryLabelsMode
	gitOperationsTotal.WithLabelValues(withoutRepository(labels, countersKeepRepository(mode))...).Inc()
	gitOperationsDurationSeconds.WithLabelValues(withoutRepository(labels, histogramsKeepRepository(mode))...).Observe(duration.Seconds())
}

// RecordSCMCall records scm_calls_total and scm_calls_duration_seconds and, when rateLimit is not nil, the
// rate-limit gauges. operation is an SCMOperation or a provider-specific string type such as
// GitHubSCMProviderOperation.
func RecordSCMCall[O ~string](ctx context.Context, scope v1alpha1.SCMCallScope, api SCMAPI, operation O, responseCode int, duration time.Duration, rateLimit *RateLimit) {
	gitRepository := scope.SCMCallGitRepository()
	gitRepositoryNamespace := scope.SCMCallGitRepositoryNamespace()
	scmProvider := scope.SCMCallSCMProvider()
	scmProviderNamespace := scope.SCMCallSCMProviderNamespace()
	scmProviderKind := scope.SCMCallSCMProviderKind()
	scmAccount := scope.SCMCallAccount()

	labels := []string{
		gitRepository,
		gitRepositoryNamespace,
		scmProvider,
		scmProviderNamespace,
		scmProviderKind,
		string(api),
		string(operation),
		strconv.Itoa(responseCode),
	}

	func() {
		gitRepositoryLabelsMu.RLock()
		defer gitRepositoryLabelsMu.RUnlock()
		mode := gitRepositoryLabelsMode
		scmCallsTotal.WithLabelValues(withoutRepository(labels, countersKeepRepository(mode))...).Inc()
		scmCallsDurationSeconds.WithLabelValues(withoutRepository(labels, histogramsKeepRepository(mode))...).Observe(duration.Seconds())
	}()

	log.FromContext(ctx).V(1).Info("SCM API call",
		"git_repository", gitRepository,
		"git_repository_namespace", gitRepositoryNamespace,
		"scm_provider", scmProvider,
		"scm_provider_namespace", scmProviderNamespace,
		"scm_provider_kind", scmProviderKind,
		"scm_account", scmAccount,
		"api", string(api),
		"operation", string(operation),
		"response_code", responseCode,
		"duration_seconds", duration.Seconds(),
	)

	if rateLimit != nil {
		rateLimitLabelValues := []string{scmProvider, scmProviderNamespace, scmProviderKind, scmAccount}
		scmCallsRateLimitLimit.WithLabelValues(rateLimitLabelValues...).Set(float64(rateLimit.Limit))
		scmCallsRateLimitRemaining.WithLabelValues(rateLimitLabelValues...).Set(float64(rateLimit.Remaining))
		scmCallsRateLimitResetRemainingSeconds.WithLabelValues(rateLimitLabelValues...).Set(rateLimit.ResetRemaining.Seconds())
	}
}

// RecordWebhookCall records webhook_calls_total and webhook_processing_duration_seconds.
func RecordWebhookCall(ctpFound bool, responseCode int, duration time.Duration) {
	labels := []string{strconv.FormatBool(ctpFound), strconv.Itoa(responseCode)}
	webhookCallsTotal.WithLabelValues(labels...).Inc()
	webhookProcessingDurationSeconds.WithLabelValues(labels...).Observe(duration.Seconds())
}

// IncWebhookMissRetryPending increments WebhookMissRetryPending by one.
func IncWebhookMissRetryPending() {
	WebhookMissRetryPending.Inc()
}

// DecWebhookMissRetryPending decrements WebhookMissRetryPending by one.
func DecWebhookMissRetryPending() {
	WebhookMissRetryPending.Dec()
}

// RecordWebRequestCommitStatusHTTPRequest records the outbound HTTP metrics of a WebRequestCommitStatus.
func RecordWebRequestCommitStatusHTTPRequest(wrcs *v1alpha1.WebRequestCommitStatus, responseCode int, duration time.Duration) {
	labels := []string{wrcs.Namespace, wrcs.Name, strconv.Itoa(responseCode)}
	webRequestCommitStatusHTTPRequestsTotal.WithLabelValues(labels...).Inc()
	webRequestCommitStatusHTTPRequestDurationSeconds.WithLabelValues(labels...).Observe(duration.Seconds())
}
