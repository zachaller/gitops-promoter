// Package webhookreceiver receives SCM push webhooks and triggers ChangeTransferPolicy reconciles.
package webhookreceiver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/tidwall/gjson"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerruntime "sigs.k8s.io/controller-runtime/pkg/manager"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
)

// Provider identifiers returned by DetectProvider.
const (
	ProviderGitHub              = "github"
	ProviderGitLab              = "gitlab"
	ProviderForgejo             = "forgejo"
	ProviderGitea               = "gitea"
	ProviderBitbucketCloud      = "bitbucketCloud"
	ProviderBitbucketDataCenter = "bitbucketDataCenter"
	ProviderAzureDevops         = "azureDevOps"
	ProviderUnknown             = ""
)

// Miss-retry defaults (used when the corresponding WebhookReceiver override is zero).
const (
	missRetryTimeout      = 15 * time.Second
	missRetryBaseDelay    = 100 * time.Millisecond
	missRetryMaxDelay     = 2 * time.Second
	missRetryFactor       = 2.0
	maxPendingMissRetries = 256
)

const (
	proposedHydratedSHAField = ".status.proposed.hydrated.sha"
	activeHydratedSHAField   = ".status.active.hydrated.sha"
)

var logger = ctrl.Log.WithName("webhookReceiver")

// EnqueueFunc enqueues a CTP reconcile request (matches controller.CTPEnqueueFunc).
type EnqueueFunc func(namespace, name string)

// WebhookReceiver listens for webhooks and triggers CTP reconciles.
type WebhookReceiver struct {
	mgr        controllerruntime.Manager
	k8sClient  client.Client // used for CTP List with field selectors
	enqueueCTP EnqueueFunc   // may be nil (then nothing is enqueued)

	baseCtx context.Context // server-lifetime context (set by Start); nil → context.Background()

	pendingMissRetries atomic.Int64 // in-flight miss-retry goroutines

	// Test overrides; values <= 0 mean the package defaults above.
	retryTimeout      time.Duration
	retryBaseDelay    time.Duration
	retryMaxDelay     time.Duration
	retryFactor       float64
	maxPendingRetries int
}

// NewWebhookReceiver returns a receiver using mgr.GetClient() for lookups.
func NewWebhookReceiver(mgr controllerruntime.Manager, enqueueCTP EnqueueFunc) *WebhookReceiver {
	return &WebhookReceiver{
		mgr:        mgr,
		k8sClient:  mgr.GetClient(),
		enqueueCTP: enqueueCTP,
	}
}

// Start serves on addr until ctx is done.
func (wr *WebhookReceiver) Start(ctx context.Context, addr string) error {
	wr.baseCtx = ctx

	mux := http.NewServeMux()
	mux.HandleFunc("/", wr.postRoot)

	server := &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	go func() {
		logger.Info("starting webhook receiver", "addr", addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error(err, "webhook receiver failed to listen")
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down webhook receiver")
	if err := server.Shutdown(ctx); err != nil {
		logger.Error(err, "webhook receiver shutdown error")
	}
	return nil
}

// DetectProvider determines the SCM provider from headers (and body for Azure DevOps).
func (wr *WebhookReceiver) DetectProvider(r *http.Request) string {
	switch {
	case r.Header.Get("X-Github-Event") != "" || r.Header.Get("X-Github-Delivery") != "":
		return ProviderGitHub
	case r.Header.Get("X-Gitlab-Event") != "" || r.Header.Get("X-Gitlab-Token") != "":
		return ProviderGitLab
	case r.Header.Get("X-Forgejo-Event") != "":
		return ProviderForgejo
	case r.Header.Get("X-Gitea-Event") != "":
		return ProviderGitea
	case r.Header.Get("X-Hook-Uuid") != "":
		return ProviderBitbucketCloud
	case r.Header.Get("X-Event-Key") != "":
		return ProviderBitbucketDataCenter
	}

	if r.ContentLength > 0 && r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return ProviderUnknown
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		parsed := gjson.ParseBytes(body)
		if parsed.Get("eventType").Exists() && parsed.Get("publisherId").Exists() {
			return ProviderAzureDevops
		}
	}

	return ProviderUnknown
}

// deliveryID returns the first non-empty delivery identifier header.
func deliveryID(r *http.Request) string {
	for _, h := range []string{
		"X-Github-Delivery",
		"X-Gitlab-Event-Uuid",
		"X-Gitlab-Delivery",
		"X-Forgejo-Delivery",
		"X-Gitea-Delivery",
		"X-Vss-Activityid",
		"X-Request-Uuid",
		"X-Hook-Uuid",
		"X-Request-ID",
	} {
		if v := r.Header.Get(h); v != "" {
			return v
		}
	}
	return ""
}

// postRoot is the HTTP handler for every path.
func (wr *WebhookReceiver) postRoot(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctpFound := false
	responseCode := http.StatusNoContent
	defer func() {
		metrics.RecordWebhookCall(ctpFound, responseCode, time.Since(start))
	}()

	if r.Method != http.MethodPost {
		responseCode = http.StatusMethodNotAllowed
		http.Error(w, "must be a POST request", responseCode)
		return
	}

	provider := wr.DetectProvider(r)
	reqLogger := logger.WithValues("provider", provider, "deliveryID", deliveryID(r))
	ctx := logr.NewContext(r.Context(), reqLogger)

	if provider == ProviderUnknown {
		responseCode = http.StatusBadRequest
		http.Error(w, "unable to detect SCM provider from headers", responseCode)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		reqLogger.Error(err, "error reading webhook body")
		responseCode = http.StatusInternalServerError
		http.Error(w, "error reading body", responseCode)
		return
	}

	beforeSha, ref := parsePayload(provider, body)
	if beforeSha == "" {
		reqLogger.V(4).Info("no before sha in webhook payload, ignoring")
		w.WriteHeader(responseCode)
		return
	}
	reqLogger = reqLogger.WithValues("beforeSha", beforeSha, "ref", ref)
	ctx = logr.NewContext(ctx, reqLogger)

	ctp, outcome, err := wr.lookupCTPByHydratedSHA(ctx, beforeSha, ref)
	switch outcome {
	case ctpLookupFound:
		reqLogger.Info("webhook matched changetransferpolicy, enqueuing reconcile", "namespace", ctp.Namespace, "name", ctp.Name)
		if wr.enqueueCTP != nil {
			wr.enqueueCTP(ctp.Namespace, ctp.Name)
			ctpFound = true
		}
	case ctpLookupNotFound:
		reqLogger.V(4).Info("no changetransferpolicy found for webhook, scheduling retry")
		wr.scheduleMissRetry(beforeSha, ref)
	case ctpLookupListError:
		reqLogger.Error(err, "failed to list changetransferpolicies, scheduling retry")
		wr.scheduleMissRetry(beforeSha, ref)
	case ctpLookupTooManyMatches:
		reqLogger.Error(fmt.Errorf("too many changetransferpolicies found for sha: %s, ref: %s", beforeSha, ref), "unable to determine changetransferpolicy for webhook")
	}

	w.WriteHeader(responseCode)
}

// parsePayload extracts the before SHA and ref from a push payload.
func parsePayload(provider string, body []byte) (beforeSha, ref string) {
	switch provider {
	case ProviderGitHub, ProviderForgejo, ProviderGitea:
		if gjson.GetBytes(body, "before").Exists() && gjson.GetBytes(body, "pusher").Exists() {
			return gjson.GetBytes(body, "before").String(), gjson.GetBytes(body, "ref").String()
		}
	case ProviderGitLab:
		if gjson.GetBytes(body, "before").Exists() && gjson.GetBytes(body, "user_name").Exists() {
			return gjson.GetBytes(body, "before").String(), gjson.GetBytes(body, "ref").String()
		}
	case ProviderBitbucketCloud:
		changes := gjson.GetBytes(body, "push.changes")
		if !changes.Exists() || !gjson.GetBytes(body, "actor").Exists() || !changes.IsArray() {
			return "", ""
		}
		arr := changes.Array()
		if len(arr) == 0 {
			return "", ""
		}
		first := arr[0]
		beforeSha = first.Get("old.target.hash").String()
		switch {
		case first.Get("new.name").Exists():
			ref = "refs/heads/" + first.Get("new.name").String()
		case first.Get("old.name").Exists():
			ref = "refs/heads/" + first.Get("old.name").String()
		}
		return beforeSha, ref
	case ProviderBitbucketDataCenter:
		return extractBitbucketDCPayload(body)
	case ProviderAzureDevops:
		refUpdates := gjson.GetBytes(body, "resource.refUpdates")
		if !refUpdates.IsArray() {
			return "", ""
		}
		arr := refUpdates.Array()
		if len(arr) == 0 {
			return "", ""
		}
		return arr[0].Get("oldObjectId").String(), arr[0].Get("name").String()
	}
	return "", ""
}

// extractBitbucketDCPayload returns fromHash and ref.id of the first change of a Bitbucket DC
// repo:refs_changed payload.
func extractBitbucketDCPayload(jsonBytes []byte) (sha, ref string) {
	if !gjson.GetBytes(jsonBytes, "eventKey").Exists() {
		return "", ""
	}
	changes := gjson.GetBytes(jsonBytes, "changes")
	if !changes.Exists() || !changes.IsArray() {
		return "", ""
	}
	arr := changes.Array()
	if len(arr) == 0 {
		return "", ""
	}
	first := arr[0]
	sha = first.Get("fromHash").String()
	if refID := first.Get("ref.id"); refID.Exists() {
		ref = refID.String()
	}
	return sha, ref
}

type ctpLookupOutcome int

const (
	ctpLookupFound ctpLookupOutcome = iota
	ctpLookupNotFound
	ctpLookupTooManyMatches
	ctpLookupListError
)

// lookupCTPByHydratedSHA finds the single CTP whose proposed (or else active) hydrated SHA equals sha.
func (wr *WebhookReceiver) lookupCTPByHydratedSHA(ctx context.Context, sha, ref string) (*promoterv1alpha1.ChangeTransferPolicy, ctpLookupOutcome, error) {
	ctpList := &promoterv1alpha1.ChangeTransferPolicyList{}
	if err := wr.k8sClient.List(ctx, ctpList, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(proposedHydratedSHAField, sha),
	}); err != nil {
		return nil, ctpLookupListError, fmt.Errorf("failed to list ChangeTransferPolicies by proposed hydrated sha %q (ref %q): %w", sha, ref, err)
	}

	if len(ctpList.Items) == 0 {
		ctpList = &promoterv1alpha1.ChangeTransferPolicyList{}
		if err := wr.k8sClient.List(ctx, ctpList, &client.ListOptions{
			FieldSelector: fields.OneTermEqualSelector(activeHydratedSHAField, sha),
		}); err != nil {
			return nil, ctpLookupListError, fmt.Errorf("failed to list ChangeTransferPolicies by active hydrated sha %q (ref %q): %w", sha, ref, err)
		}
	}

	switch len(ctpList.Items) {
	case 0:
		return nil, ctpLookupNotFound, nil
	case 1:
		ctp := ctpList.Items[0]
		return &ctp, ctpLookupFound, nil
	default:
		return nil, ctpLookupTooManyMatches, nil
	}
}

// scheduleMissRetry starts an asynchronous, bounded retry of the CTP lookup.
func (wr *WebhookReceiver) scheduleMissRetry(sha, ref string) {
	maxPending := int64(maxPendingMissRetries)
	if wr.maxPendingRetries > 0 {
		maxPending = int64(wr.maxPendingRetries)
	}

	if wr.pendingMissRetries.Add(1) > maxPending {
		wr.pendingMissRetries.Add(-1)
		logger.Info("too many pending webhook miss retries, dropping retry", "sha", sha, "ref", ref, "maxPending", maxPending)
		return
	}
	metrics.IncWebhookMissRetryPending()

	parent := wr.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	timeout := missRetryTimeout
	if wr.retryTimeout > 0 {
		timeout = wr.retryTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)

	go func() {
		defer func() {
			cancel()
			wr.pendingMissRetries.Add(-1)
			metrics.DecWebhookMissRetryPending()
		}()
		wr.runMissRetry(ctx, sha, ref)
	}()
}

// runMissRetry retries the lookup with exponential backoff until found, a terminal outcome, or ctx is done.
func (wr *WebhookReceiver) runMissRetry(ctx context.Context, sha, ref string) {
	retryLogger := logger.WithValues("sha", sha, "ref", ref)

	baseDelay := missRetryBaseDelay
	if wr.retryBaseDelay > 0 {
		baseDelay = wr.retryBaseDelay
	}
	maxDelay := missRetryMaxDelay
	if wr.retryMaxDelay > 0 {
		maxDelay = wr.retryMaxDelay
	}
	factor := missRetryFactor
	if wr.retryFactor > 0 {
		factor = wr.retryFactor
	}

	backoff := wait.Backoff{
		Duration: baseDelay,
		Factor:   factor,
		Cap:      maxDelay,
		Steps:    math.MaxInt32,
	}

	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		ctp, outcome, lookupErr := wr.lookupCTPByHydratedSHA(ctx, sha, ref)
		switch outcome {
		case ctpLookupFound:
			retryLogger.Info("webhook miss retry matched changetransferpolicy, enqueuing reconcile", "namespace", ctp.Namespace, "name", ctp.Name)
			if wr.enqueueCTP != nil {
				wr.enqueueCTP(ctp.Namespace, ctp.Name)
			}
			return true, nil
		case ctpLookupNotFound:
			return false, nil
		case ctpLookupListError:
			retryLogger.V(4).Info("webhook miss retry lookup failed, retrying", "error", lookupErr.Error())
			return false, nil
		case ctpLookupTooManyMatches:
			return false, fmt.Errorf("too many changetransferpolicies found for sha: %s, ref: %s", sha, ref)
		default:
			return false, fmt.Errorf("unexpected changetransferpolicy lookup outcome %d", outcome)
		}
	})
	if err != nil {
		if ctx.Err() != nil || wait.Interrupted(err) {
			retryLogger.V(4).Info("webhook miss retry ended without match", "reason", err.Error())
			return
		}
		retryLogger.Error(err, "webhook miss retry stopped")
	}
}
