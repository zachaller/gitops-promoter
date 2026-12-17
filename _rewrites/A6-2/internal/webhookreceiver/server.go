// Package webhookreceiver implements an HTTP server that receives SCM push webhooks and triggers
// reconciles of the matching ChangeTransferPolicy.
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
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerruntime "sigs.k8s.io/controller-runtime/pkg/manager"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
)

var logger = ctrl.Log.WithName("webhookReceiver")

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

// Field index names registered by the ChangeTransferPolicy controller.
const (
	proposedHydratedSHAIndex = ".status.proposed.hydrated.sha"
	activeHydratedSHAIndex   = ".status.active.hydrated.sha"
)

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

type ctpLookupOutcome int

const (
	ctpLookupFound ctpLookupOutcome = iota
	ctpLookupNotFound
	ctpLookupTooManyMatches
	ctpLookupListError
)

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

	//nolint:gosec // no server timeouts are configured, matching the original behavior
	server := &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	go func() {
		logger.Info("webhook receiver starting", "addr", addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error(err, "error listening for webhook receiver")
		}
	}()

	<-ctx.Done()
	logger.Info("webhook receiver stopping")

	if err := server.Shutdown(ctx); err != nil {
		logger.Error(err, "webhook receiver shutdown failed")
	}
	logger.Info("webhook receiver stopped")

	return nil
}

// DetectProvider determines the SCM provider from headers (and body for Azure DevOps).
func (wr *WebhookReceiver) DetectProvider(r *http.Request) string {
	h := r.Header
	switch {
	case h.Get("X-Github-Event") != "" || h.Get("X-Github-Delivery") != "":
		return ProviderGitHub
	case h.Get("X-Gitlab-Event") != "" || h.Get("X-Gitlab-Token") != "":
		return ProviderGitLab
	case h.Get("X-Forgejo-Event") != "":
		return ProviderForgejo
	case h.Get("X-Gitea-Event") != "":
		return ProviderGitea
	case h.Get("X-Hook-Uuid") != "":
		return ProviderBitbucketCloud
	case h.Get("X-Event-Key") != "":
		return ProviderBitbucketDataCenter
	}

	if r.ContentLength > 0 && r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return ProviderUnknown
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		if gjson.GetBytes(body, "eventType").Exists() && gjson.GetBytes(body, "publisherId").Exists() {
			return ProviderAzureDevops
		}
	}

	return ProviderUnknown
}

// deliveryID returns the first non-empty delivery identifier header.
func deliveryID(r *http.Request) string {
	for _, name := range []string{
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
		if v := r.Header.Get(name); v != "" {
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

	if provider == ProviderUnknown {
		reqLogger.V(4).Info("unable to detect SCM provider from headers")
		responseCode = http.StatusBadRequest
		http.Error(w, "unable to detect SCM provider from headers", responseCode)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		reqLogger.Error(err, "error reading body")
		responseCode = http.StatusInternalServerError
		http.Error(w, "error reading body", responseCode)
		return
	}

	beforeSha, ref := parsePayload(provider, body)
	reqLogger = reqLogger.WithValues("beforeSha", beforeSha, "ref", ref)

	if beforeSha == "" {
		reqLogger.V(4).Info("no before sha found in webhook payload, ignoring")
		w.WriteHeader(responseCode)
		return
	}

	ctx := logr.NewContext(r.Context(), reqLogger)
	ctp, outcome, err := wr.lookupCTPByHydratedSHA(ctx, beforeSha, ref)
	switch outcome {
	case ctpLookupFound:
		reqLogger.Info("enqueueing changetransferpolicy from webhook", "namespace", ctp.Namespace, "name", ctp.Name)
		if wr.enqueueCTP != nil {
			wr.enqueueCTP(ctp.Namespace, ctp.Name)
			ctpFound = true
		}
	case ctpLookupNotFound:
		reqLogger.V(4).Info("no changetransferpolicy found for webhook yet, scheduling retry")
		wr.scheduleMissRetry(reqLogger, beforeSha, ref)
	case ctpLookupListError:
		reqLogger.Error(err, "failed to list changetransferpolicies, scheduling retry")
		wr.scheduleMissRetry(reqLogger, beforeSha, ref)
	case ctpLookupTooManyMatches:
		reqLogger.Error(err, fmt.Sprintf("too many changetransferpolicies found for sha: %s, ref: %s", beforeSha, ref))
	default:
		reqLogger.Error(err, "unexpected changetransferpolicy lookup outcome", "outcome", outcome)
	}

	w.WriteHeader(responseCode)
}

// parsePayload extracts the before SHA and ref from the payload for the given provider.
func parsePayload(provider string, body []byte) (beforeSha, ref string) {
	switch provider {
	case ProviderGitHub, ProviderForgejo, ProviderGitea:
		before := gjson.GetBytes(body, "before")
		if before.Exists() && gjson.GetBytes(body, "pusher").Exists() {
			return before.String(), gjson.GetBytes(body, "ref").String()
		}
	case ProviderGitLab:
		before := gjson.GetBytes(body, "before")
		if before.Exists() && gjson.GetBytes(body, "user_name").Exists() {
			return before.String(), gjson.GetBytes(body, "ref").String()
		}
	case ProviderBitbucketCloud:
		changes := gjson.GetBytes(body, "push.changes")
		if !changes.Exists() || !gjson.GetBytes(body, "actor").Exists() {
			return "", ""
		}
		if !changes.IsArray() || len(changes.Array()) == 0 {
			return "", ""
		}
		first := changes.Array()[0]
		beforeSha = first.Get("old.target.hash").String()
		if newName := first.Get("new.name"); newName.Exists() {
			ref = "refs/heads/" + newName.String()
		} else if oldName := first.Get("old.name"); oldName.Exists() {
			ref = "refs/heads/" + oldName.String()
		}
		return beforeSha, ref
	case ProviderBitbucketDataCenter:
		return extractBitbucketDCPayload(body)
	case ProviderAzureDevops:
		refUpdates := gjson.GetBytes(body, "resource.refUpdates")
		if !refUpdates.IsArray() || len(refUpdates.Array()) == 0 {
			return "", ""
		}
		first := refUpdates.Array()[0]
		return first.Get("oldObjectId").String(), first.Get("name").String()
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
	if !changes.Exists() || !changes.IsArray() || len(changes.Array()) == 0 {
		return "", ""
	}
	first := changes.Array()[0]
	sha = first.Get("fromHash").String()
	if refID := first.Get("ref.id"); refID.Exists() {
		ref = refID.String()
	}
	return sha, ref
}

// lookupCTPByHydratedSHA finds the single ChangeTransferPolicy whose proposed (or else active)
// hydrated SHA equals sha.
func (wr *WebhookReceiver) lookupCTPByHydratedSHA(ctx context.Context, sha, ref string) (*promoterv1alpha1.ChangeTransferPolicy, ctpLookupOutcome, error) {
	ctpList := &promoterv1alpha1.ChangeTransferPolicyList{}
	if err := wr.k8sClient.List(ctx, ctpList, client.MatchingFields{proposedHydratedSHAIndex: sha}); err != nil {
		return nil, ctpLookupListError, fmt.Errorf("failed to list ChangeTransferPolicies by proposed hydrated sha %q: %w", sha, err)
	}

	if len(ctpList.Items) == 0 {
		// The PR may have been merged manually on the SCM, so the sha may now be the active one.
		ctpList = &promoterv1alpha1.ChangeTransferPolicyList{}
		if err := wr.k8sClient.List(ctx, ctpList, client.MatchingFields{activeHydratedSHAIndex: sha}); err != nil {
			return nil, ctpLookupListError, fmt.Errorf("failed to list ChangeTransferPolicies by active hydrated sha %q: %w", sha, err)
		}
	}

	switch len(ctpList.Items) {
	case 0:
		return nil, ctpLookupNotFound, nil
	case 1:
		return &ctpList.Items[0], ctpLookupFound, nil
	default:
		return nil, ctpLookupTooManyMatches, fmt.Errorf("too many changetransferpolicies found for sha: %s, ref: %s", sha, ref)
	}
}

func (wr *WebhookReceiver) getRetryTimeout() time.Duration {
	if wr.retryTimeout > 0 {
		return wr.retryTimeout
	}
	return missRetryTimeout
}

func (wr *WebhookReceiver) getRetryBaseDelay() time.Duration {
	if wr.retryBaseDelay > 0 {
		return wr.retryBaseDelay
	}
	return missRetryBaseDelay
}

func (wr *WebhookReceiver) getRetryMaxDelay() time.Duration {
	if wr.retryMaxDelay > 0 {
		return wr.retryMaxDelay
	}
	return missRetryMaxDelay
}

func (wr *WebhookReceiver) getRetryFactor() float64 {
	if wr.retryFactor > 0 {
		return wr.retryFactor
	}
	return missRetryFactor
}

func (wr *WebhookReceiver) getMaxPendingRetries() int64 {
	if wr.maxPendingRetries > 0 {
		return int64(wr.maxPendingRetries)
	}
	return maxPendingMissRetries
}

// scheduleMissRetry starts an asynchronous retry of the CTP lookup, bounded by the max pending
// retries. The retry context is derived from the server context, not from the HTTP request.
func (wr *WebhookReceiver) scheduleMissRetry(log logr.Logger, sha, ref string) {
	if wr.pendingMissRetries.Add(1) > wr.getMaxPendingRetries() {
		wr.pendingMissRetries.Add(-1)
		log.Info("too many pending webhook miss retries, dropping retry")
		return
	}
	metrics.IncWebhookMissRetryPending()

	parent := wr.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, wr.getRetryTimeout())

	go func() {
		defer func() {
			cancel()
			wr.pendingMissRetries.Add(-1)
			metrics.DecWebhookMissRetryPending()
		}()
		wr.runMissRetry(logr.NewContext(ctx, log), log, sha, ref)
	}()
}

// runMissRetry retries the CTP lookup with exponential backoff until a CTP is found, an
// unrecoverable outcome occurs, or ctx ends.
func (wr *WebhookReceiver) runMissRetry(ctx context.Context, log logr.Logger, sha, ref string) {
	backoff := wait.Backoff{
		Duration: wr.getRetryBaseDelay(),
		Factor:   wr.getRetryFactor(),
		Cap:      wr.getRetryMaxDelay(),
		Steps:    math.MaxInt32,
	}

	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		ctp, outcome, err := wr.lookupCTPByHydratedSHA(ctx, sha, ref)
		switch outcome {
		case ctpLookupFound:
			log.Info("enqueueing changetransferpolicy from webhook retry", "namespace", ctp.Namespace, "name", ctp.Name)
			if wr.enqueueCTP != nil {
				wr.enqueueCTP(ctp.Namespace, ctp.Name)
			}
			return true, nil
		case ctpLookupNotFound:
			return false, nil
		case ctpLookupListError:
			log.V(4).Info("failed to list changetransferpolicies during webhook retry", "error", err.Error())
			return false, nil
		case ctpLookupTooManyMatches:
			return false, err
		default:
			return false, fmt.Errorf("unexpected changetransferpolicy lookup outcome %d", outcome)
		}
	})
	if err == nil {
		return
	}
	if ctx.Err() != nil || wait.Interrupted(err) {
		log.V(4).Info("webhook miss retry ended without finding a changetransferpolicy", "reason", err.Error())
		return
	}
	log.Error(err, "webhook miss retry stopped")
}
