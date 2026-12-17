/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/httpauth"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
)

const (
	// webRequestCommitStatusAccessLabel is the opt-in label an auth Secret must carry (B26).
	webRequestCommitStatusAccessLabel = "promoter.argoproj.io/webrequestcommitstatus-access"
	// webRequestCommitStatusAccessAllowed is the required value of webRequestCommitStatusAccessLabel.
	webRequestCommitStatusAccessAllowed = "allowed"
	// webRequestDefaultTimeout is the per-request timeout when spec.httpRequest.timeout is zero.
	webRequestDefaultTimeout = 30 * time.Second
	// webRequestSharedClientTimeout is the timeout of the shared default HTTP client.
	webRequestSharedClientTimeout = 60 * time.Second
	// webRequestMakingHTTPRequestAction is the event action for HTTP request failures.
	webRequestMakingHTTPRequestAction = "MakingHTTPRequest"
)

// maxSCMRedirects is the redirect limit of the SCM redirect policy.
const maxSCMRedirects = 10

// WebRequestCommitStatusReconciler reconciles WebRequestCommitStatus resources.
type WebRequestCommitStatusReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager
	// EnqueueCTP is a function to enqueue CTP reconcile requests without modifying the CTP object.
	EnqueueCTP CTPEnqueueFunc
	// httpClient is the shared default client, created in SetupWithManager.
	httpClient *http.Client
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// Reconcile loads the WebRequestCommitStatus and its PromotionStrategy, runs the webrequest engine
// and handles events, orphan cleanup, condition inheritance and CTP enqueueing.
func (r *WebRequestCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := logf.FromContext(ctx)
	logger.Info("Reconciling WebRequestCommitStatus", "name", req.Name)
	startTime := time.Now()

	var wrcs promoterv1alpha1.WebRequestCommitStatus
	// The deferred call persists the status via Server-Side Apply. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &wrcs, r.Client, r.Recorder, constants.WebRequestCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &wrcs); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("WebRequestCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get WebRequestCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&wrcs)

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	psName := wrcs.Spec.PromotionStrategyRef.Name
	if err = r.Get(ctx, client.ObjectKey{Namespace: wrcs.Namespace, Name: psName}, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", psName, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", psName, err)
	}

	namespaceMeta, err := r.getNamespaceMetadata(ctx, wrcs.Namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get namespace metadata: %w", err)
	}

	wr := webrequest.NewReconciler(r, wrcsCommitUpserter{r: r})

	previousPhases := wrcsPhasesByBranch(&wrcs.Status)

	var (
		commitStatuses       []*promoterv1alpha1.CommitStatus
		transitionedBranches []string
		requeueAfter         time.Duration
	)
	if wrcs.Spec.Mode.Context == promoterv1alpha1.ContextPromotionStrategy {
		commitStatuses, transitionedBranches, requeueAfter, err = wr.ReconcileWebRequestCommitStatusPromotionStrategy(ctx, &wrcs, &ps, namespaceMeta)
	} else {
		commitStatuses, transitionedBranches, requeueAfter, err = wr.ReconcileWebRequestCommitStatusEnvironments(ctx, &wrcs, &ps, namespaceMeta)
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to process WebRequestCommitStatus: %w", err)
	}

	for branch, phase := range wrcsPhasesByBranch(&wrcs.Status) {
		emitCommitStatusPhaseChangedEvent(r.Recorder, &wrcs, wrcs.Spec.Key, branch, previousPhases[branch], phase)
	}

	if err = utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &wrcs, commitStatuses); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&wrcs, promoterConditions.CommitStatusesNotReady, commitStatuses...)

	utils.EnqueueChangeTransferPolicies(ctx, r.EnqueueCTP, &ps, transitionedBranches, "validation transition")

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *WebRequestCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	r.httpClient = &http.Client{Timeout: webRequestSharedClientTimeout}

	// Use Direct methods: the cache is not started during SetupWithManager.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.WebRequestCommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get WebRequestCommitStatus rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.WebRequestCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get WebRequestCommitStatus max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.WebRequestCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.WebRequestCommitStatusList](r.Client)).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: maxConcurrentReconciles,
			RateLimiter:             rateLimiter,
		}).
		Named("webrequestcommitstatus").
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// Execute implements webrequest.HTTPEXecutor.
func (r *WebRequestCommitStatusReconciler) Execute(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td webrequest.TemplateData) (webrequest.HTTPResponse, error) {
	resp, err := r.makeHTTPRequest(ctx, wrcs, td)
	if err != nil {
		if r.Recorder != nil {
			r.Recorder.Eventf(wrcs, nil, "Warning", constants.WebRequestFailedReason, webRequestMakingHTTPRequestAction,
				constants.WebRequestFailedMessage, wrcs.Spec.Key, err)
		}
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to make HTTP request: %w", err)
	}
	return resp, nil
}

// wrcsCommitUpserter implements webrequest.CommitStatusEmitter by calling r.upsertCommitStatus.
type wrcsCommitUpserter struct {
	r *WebRequestCommitStatusReconciler
}

// EmitCommitStatus upserts the child CommitStatus for one branch.
func (e wrcsCommitUpserter) EmitCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	return e.r.upsertCommitStatus(ctx, wrcs, repositoryRefName, branch, sha, phase, td)
}

// wrcsPhasesByBranch flattens per-branch phases from either context mode.
func wrcsPhasesByBranch(status *promoterv1alpha1.WebRequestCommitStatusStatus) map[string]string {
	phases := map[string]string{}
	if status == nil {
		return phases
	}
	for _, env := range status.Environments {
		phases[env.Branch] = string(env.Phase)
	}
	if status.PromotionStrategyContext != nil {
		for _, item := range status.PromotionStrategyContext.PhasePerBranch {
			phases[item.Branch] = string(item.Phase)
		}
	}
	return phases
}

// requestTimeout returns spec.httpRequest.timeout or the default when zero.
func requestTimeout(wrcs *promoterv1alpha1.WebRequestCommitStatus) time.Duration {
	if wrcs.Spec.HTTPRequest.Timeout.Duration > 0 {
		return wrcs.Spec.HTTPRequest.Timeout.Duration
	}
	return webRequestDefaultTimeout
}

// makeHTTPRequest renders, authenticates, sends and parses one request.
func (r *WebRequestCommitStatusReconciler) makeHTTPRequest(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, templateData webrequest.TemplateData) (webrequest.HTTPResponse, error) {
	logger := logf.FromContext(ctx)

	rendered, err := webrequest.BuildRenderedHTTPRequestFromTemplates(wrcs, templateData)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to render HTTP request templates: %w", err)
	}

	auth := wrcs.Spec.HTTPRequest.Authentication
	usesSCMAuth := auth != nil && auth.Scm != nil

	var allowedHost string
	if usesSCMAuth {
		allowedHost, err = r.validateURLHostAgainstScmProvider(ctx, wrcs, rendered.URL)
		if err != nil {
			return webrequest.HTTPResponse{}, fmt.Errorf("SCM host validation failed: %w", err)
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout(wrcs))
	defer cancel()

	var body io.Reader
	if wrcs.Spec.HTTPRequest.BodyTemplate != "" {
		body = strings.NewReader(rendered.Body)
	}

	req, err := http.NewRequestWithContext(reqCtx, rendered.Method, rendered.URL, body)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to create HTTP request: %w", err)
	}
	for name, value := range rendered.Headers {
		req.Header.Set(name, value)
	}

	httpClient := r.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: webRequestSharedClientTimeout}
	}
	if auth != nil {
		authClient, err := r.applyAuthentication(ctx, wrcs, req)
		if err != nil {
			return webrequest.HTTPResponse{}, fmt.Errorf("failed to apply authentication: %w", err)
		}
		if authClient != nil {
			httpClient = authClient
		}
	}
	if usesSCMAuth {
		httpClient = clientWithSCMRedirectPolicy(httpClient, allowedHost)
	}

	logger.V(4).Info("Making HTTP request", "method", rendered.Method, "url", redactURLString(rendered.URL))

	start := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("HTTP request failed: %w", err)
	}
	if resp == nil {
		return webrequest.HTTPResponse{}, errors.New("HTTP request returned no response")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to read HTTP response body: %w", err)
	}
	elapsed := time.Since(start)
	metrics.RecordWebRequestCommitStatusHTTPRequest(wrcs, resp.StatusCode, elapsed)

	var parsed any
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		parsed = string(respBody)
	}

	logger.V(4).Info("HTTP request completed", "statusCode", resp.StatusCode, "duration", elapsed)

	return webrequest.HTTPResponse{
		StatusCode: resp.StatusCode,
		Body:       parsed,
		Headers:    resp.Header,
	}, nil
}

// redactURLString returns the URL with any password redacted, or the input when it cannot be parsed.
func redactURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Redacted()
}

// secretRefName returns the name of a secret reference or an error when it is missing.
func secretRefName(ref *corev1.LocalObjectReference, method string) (string, error) {
	if ref == nil || ref.Name == "" {
		return "", fmt.Errorf("%s authentication requires secretRef", method)
	}
	return ref.Name, nil
}

// applyAuthentication applies spec.httpRequest.authentication; returns a non-nil client only
// for TLS or SCM auth that needs its own client.
func (r *WebRequestCommitStatusReconciler) applyAuthentication(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, req *http.Request) (*http.Client, error) {
	auth := wrcs.Spec.HTTPRequest.Authentication
	if auth == nil {
		return nil, nil
	}

	switch {
	case auth.Basic != nil:
		name, err := secretRefName(auth.Basic.SecretRef, "basic")
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, err
		}
		if err := httpauth.ApplyBasicAuth(ctx, secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply basic authentication: %w", err)
		}
		return nil, nil

	case auth.Bearer != nil:
		name, err := secretRefName(auth.Bearer.SecretRef, "bearer")
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, err
		}
		if err := httpauth.ApplyBearerAuth(ctx, secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply bearer authentication: %w", err)
		}
		return nil, nil

	case auth.OAuth2 != nil:
		name, err := secretRefName(auth.OAuth2.SecretRef, "oauth2")
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, err
		}
		cfg := &httpauth.OAuth2Config{
			SecretName: name,
			TokenURL:   auth.OAuth2.TokenURL,
			Scopes:     auth.OAuth2.Scopes,
		}
		if err := httpauth.ApplyOAuth2Auth(ctx, secret, cfg, req); err != nil {
			return nil, fmt.Errorf("failed to apply OAuth2 authentication: %w", err)
		}
		return nil, nil

	case auth.TLS != nil:
		name, err := secretRefName(auth.TLS.SecretRef, "tls")
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, err
		}
		tlsClient, err := httpauth.BuildTLSClient(ctx, secret, requestTimeout(wrcs))
		if err != nil {
			return nil, fmt.Errorf("failed to build TLS client: %w", err)
		}
		return tlsClient, nil

	case auth.Scm != nil:
		var ps promoterv1alpha1.PromotionStrategy
		psKey := client.ObjectKey{Namespace: wrcs.Namespace, Name: wrcs.Spec.PromotionStrategyRef.Name}
		if err := r.Get(ctx, psKey, &ps); err != nil {
			return nil, fmt.Errorf("failed to get PromotionStrategy %q for SCM authentication: %w", psKey.Name, err)
		}
		scmClient, err := r.applySCMAuthentication(ctx, wrcs.Namespace, ps.Spec.RepositoryReference, req)
		if err != nil {
			return nil, fmt.Errorf("failed to apply SCM authentication: %w", err)
		}
		return scmClient, nil
	}

	return nil, nil
}

// getAuthSecret fetches an auth Secret and enforces the opt-in label.
func (r *WebRequestCommitStatusReconciler) getAuthSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	var secret corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret); err != nil {
		return nil, fmt.Errorf("failed to get secret %q: %w", name, err)
	}
	if secret.Labels[webRequestCommitStatusAccessLabel] != webRequestCommitStatusAccessAllowed {
		return nil, fmt.Errorf("secret %q is not opted in for WebRequestCommitStatus authentication: label it %s=%q",
			name, webRequestCommitStatusAccessLabel, webRequestCommitStatusAccessAllowed)
	}
	return &secret, nil
}

// applySCMAuthentication applies SCM-provider credentials for the repository.
func (r *WebRequestCommitStatusReconciler) applySCMAuthentication(ctx context.Context, namespace string, repositoryRef promoterv1alpha1.ObjectReference, req *http.Request) (*http.Client, error) {
	provider, secret, gitRepo, err := utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr, repositoryRef, &metav1.ObjectMeta{Namespace: namespace})
	if err != nil {
		return nil, fmt.Errorf("failed to get SCM provider and secret: %w", err)
	}
	if secret == nil {
		return nil, errors.New("SCM provider secret not found")
	}
	scmClient, err := httpauth.ApplySCMAuth(ctx, provider, *secret, req, gitRepo)
	if err != nil {
		return nil, fmt.Errorf("failed to apply SCM credentials: %w", err)
	}
	return scmClient, nil
}

// upsertCommitStatus SSA-applies the child CommitStatus for one branch.
func (r *WebRequestCommitStatusReconciler) upsertCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName string, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, templateData webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	name := utils.CommitStatusResourceName(ctx, wrcs, branch)

	description := ""
	if wrcs.Spec.DescriptionTemplate != "" {
		rendered, err := utils.RenderStringTemplate(wrcs.Spec.DescriptionTemplate, templateData)
		if err != nil {
			return nil, fmt.Errorf("failed to render description template: %w", err)
		}
		description = rendered
	}

	spec := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(repositoryRefName)).
		WithName(wrcs.Spec.Key + "/" + branch).
		WithDescription(description).
		WithPhase(phase).
		WithSha(sha)
	if wrcs.Spec.PublishTo != nil {
		publishTo := *wrcs.Spec.PublishTo
		if publishTo == nil {
			publishTo = []promoterv1alpha1.CommitStatusPublishTo{}
		}
		spec = spec.WithPublishTo(publishTo)
	}
	if wrcs.Spec.UrlTemplate != "" {
		renderedURL, err := utils.RenderStringTemplate(wrcs.Spec.UrlTemplate, templateData)
		if err != nil {
			return nil, fmt.Errorf("failed to render URL template: %w", err)
		}
		spec = spec.WithUrl(renderedURL)
	}

	apply := acv1alpha1.CommitStatus(name, wrcs.Namespace).
		WithLabels(utils.CommitStatusStandardLabels(wrcs, branch, wrcs.Spec.Key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind("WebRequestCommitStatus").
			WithName(wrcs.Name).
			WithUID(wrcs.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	cs := &promoterv1alpha1.CommitStatus{}
	cs.Name = name
	cs.Namespace = wrcs.Namespace
	if err := r.Patch(ctx, cs, utils.ApplyPatch{ApplyConfig: apply}, client.FieldOwner(constants.WebRequestCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus %q: %w", name, err)
	}
	return cs, nil
}

// getNamespaceMetadata returns the namespace's labels/annotations, or empty metadata when the
// feature is disabled.
func (r *WebRequestCommitStatusReconciler) getNamespaceMetadata(ctx context.Context, namespace string) (webrequest.NamespaceMetadata, error) {
	mode, err := r.SettingsMgr.GetWebRequestCommitStatusNamespaceMetadata(ctx)
	if err != nil {
		return webrequest.NamespaceMetadata{}, fmt.Errorf("failed to get namespace metadata mode: %w", err)
	}
	if mode == promoterv1alpha1.FeatureModeDisabled {
		return webrequest.NamespaceMetadata{}, nil
	}

	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
		return webrequest.NamespaceMetadata{}, fmt.Errorf("failed to get namespace %q: %w", namespace, err)
	}
	return webrequest.NamespaceMetadata{
		Labels:      ns.Labels,
		Annotations: ns.Annotations,
	}, nil
}

// allowedHostsForScmProvider returns the single host allowed for SCM-authenticated requests.
func allowedHostsForScmProvider(spec *promoterv1alpha1.ClusterScmProviderSpec) string {
	if spec == nil {
		return ""
	}
	orDefault := func(domain, def string) string {
		if domain != "" {
			return domain
		}
		return def
	}
	switch {
	case spec.GitHub != nil:
		return orDefault(spec.GitHub.Domain, "api.github.com")
	case spec.GitLab != nil:
		return orDefault(spec.GitLab.Domain, "gitlab.com")
	case spec.Forgejo != nil:
		return spec.Forgejo.Domain
	case spec.Gitea != nil:
		return spec.Gitea.Domain
	case spec.BitbucketCloud != nil:
		return orDefault(spec.BitbucketCloud.Domain, "api.bitbucket.org")
	case spec.BitbucketDataCenter != nil:
		return spec.BitbucketDataCenter.Domain
	case spec.AzureDevOps != nil:
		return orDefault(spec.AzureDevOps.Domain, "dev.azure.com")
	case spec.Fake != nil:
		return spec.Fake.Domain
	}
	return ""
}

// hostMatches compares a configured host entry with a request host. When the configured entry has a
// port, the full host:port must match; otherwise only the hostname is compared (any port allowed).
func hostMatches(configuredHost, requestHost, requestHostname string) bool {
	configured := strings.ToLower(strings.TrimSpace(configuredHost))
	if configured == "" {
		return false
	}
	if _, port, err := net.SplitHostPort(configured); err == nil && port != "" {
		return configured == requestHost
	}
	configuredHostname := strings.TrimSuffix(strings.TrimPrefix(configured, "["), "]")
	return configuredHostname == requestHostname
}

// checkHostAllowed returns nil when u's host matches allowed.
func checkHostAllowed(allowed string, u *url.URL) error {
	if u == nil || u.Host == "" {
		redacted := ""
		if u != nil {
			redacted = u.Redacted()
		}
		return fmt.Errorf("URL %q has no host", redacted)
	}
	if !hostMatches(allowed, strings.ToLower(u.Host), strings.ToLower(u.Hostname())) {
		return fmt.Errorf("URL host %q is not allowed for the configured SCM provider; permitted host: %q", u.Host, allowed)
	}
	return nil
}

// clientWithSCMRedirectPolicy returns a copy of base whose CheckRedirect only follows redirects to the
// allowed host without downgrading from https. base is not modified.
func clientWithSCMRedirectPolicy(base *http.Client, allowedHost string) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxSCMRedirects {
			return fmt.Errorf("stopped after %d redirects", maxSCMRedirects)
		}
		target := req.URL.Redacted()
		if err := checkHostAllowed(allowedHost, req.URL); err != nil {
			return fmt.Errorf("refusing to follow redirect to %q with SCM credentials: %w", target, err)
		}
		if len(via) > 0 {
			prev := via[len(via)-1]
			if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing to follow redirect to %q with SCM credentials: scheme downgrade from https to %s",
					target, strings.ToLower(req.URL.Scheme))
			}
		}
		return nil
	}
	return &c
}

// validateURLHostAgainstScmProvider checks renderedURL against the SCM provider and returns the allowed host.
func (r *WebRequestCommitStatusReconciler) validateURLHostAgainstScmProvider(
	ctx context.Context,
	wrcs *promoterv1alpha1.WebRequestCommitStatus,
	renderedURL string,
) (string, error) {
	parsed, err := url.Parse(renderedURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse URL: %w", err)
	}

	var ps promoterv1alpha1.PromotionStrategy
	psKey := client.ObjectKey{Namespace: wrcs.Namespace, Name: wrcs.Spec.PromotionStrategyRef.Name}
	if err := r.Get(ctx, psKey, &ps); err != nil {
		return "", fmt.Errorf("failed to get PromotionStrategy %q: %w", psKey.Name, err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: wrcs.Namespace, Name: ps.Spec.RepositoryReference.Name})
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	provider, err := utils.GetScmProviderFromGitRepository(ctx, r.Client, r.SettingsMgr, gitRepo, wrcs)
	if err != nil {
		return "", fmt.Errorf("failed to get SCM provider: %w", err)
	}

	allowed := allowedHostsForScmProvider(provider.GetSpec())
	if err := checkHostAllowed(allowed, parsed); err != nil {
		return "", err
	}
	return allowed, nil
}
