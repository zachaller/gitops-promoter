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
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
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
	// defaultWebRequestTimeout is the per-request timeout used when spec.httpRequest.timeout is zero.
	defaultWebRequestTimeout = 30 * time.Second
	// sharedWebRequestClientTimeout is the timeout of the shared default HTTP client.
	sharedWebRequestClientTimeout = 60 * time.Second
)

// maxSCMRedirects is the redirect limit of the SCM redirect policy.
const maxSCMRedirects = 10

// WebRequestCommitStatusReconciler reconciles WebRequestCommitStatus resources.
type WebRequestCommitStatusReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager
	httpClient  *http.Client // shared default client, created in SetupWithManager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// Reconcile loads the WebRequestCommitStatus and its PromotionStrategy, runs the webrequest engine, and
// handles events, orphaned CommitStatus cleanup and condition inheritance.
func (r *WebRequestCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling WebRequestCommitStatus")
	startTime := time.Now()

	var wrcs promoterv1alpha1.WebRequestCommitStatus
	var previousReady *metav1.Condition
	// Persists the status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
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
	psKey := client.ObjectKey{Namespace: wrcs.Namespace, Name: wrcs.Spec.PromotionStrategyRef.Name}
	if err = r.Get(ctx, psKey, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", wrcs.Spec.PromotionStrategyRef.Name, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", wrcs.Spec.PromotionStrategyRef.Name, err)
	}

	namespaceMeta, err := r.getNamespaceMetadata(ctx, wrcs.Namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get namespace metadata: %w", err)
	}

	wr := webrequest.NewReconciler(r, wrcsCommitUpserter{r: r})

	previousPhases := wrcsPhasesByBranch(&wrcs.Status)

	var commitStatuses []*promoterv1alpha1.CommitStatus
	var requeueAfter time.Duration
	if wrcs.Spec.Mode.Context == promoterv1alpha1.ContextPromotionStrategy {
		commitStatuses, requeueAfter, err = wr.ReconcileWebRequestCommitStatusPromotionStrategy(ctx, &wrcs, &ps, namespaceMeta)
	} else {
		commitStatuses, requeueAfter, err = wr.ReconcileWebRequestCommitStatusEnvironments(ctx, &wrcs, &ps, namespaceMeta)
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

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *WebRequestCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// CleanupOrphanedCommitStatuses lists CommitStatuses by their controller owner.
	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{}); err != nil {
		return fmt.Errorf("WebRequestCommitStatus controller: %w", err)
	}

	r.httpClient = &http.Client{Timeout: sharedWebRequestClientTimeout}

	// Read configuration directly from the API server: the cache is not started during setup.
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
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.WebRequestCommitStatusList](r.Client),
			builder.WithPredicates(webRequestCommitStatusPromotionStrategyPredicate())).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Named("webrequestcommitstatus").
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// webRequestCommitStatusPromotionStrategyPredicate limits the PromotionStrategy watch to updates that can change
// what the WebRequestCommitStatus templates and expressions see. They receive the whole PromotionStrategy, so any
// change to status.environments passes; changes limited to conditions, observedGeneration or instanceID are dropped.
// Creates, deletes and generic events pass unchanged.
func webRequestCommitStatusPromotionStrategyPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPS, okOld := e.ObjectOld.(*promoterv1alpha1.PromotionStrategy)
			newPS, okNew := e.ObjectNew.(*promoterv1alpha1.PromotionStrategy)
			if !okOld || !okNew || oldPS.Generation != newPS.Generation {
				return true
			}
			return !equality.Semantic.DeepEqual(oldPS.Status.Environments, newPS.Status.Environments)
		},
	}
}

// wrcsPhasesByBranch flattens per-branch phases from either context mode. Entries from
// status.promotionStrategyContext.phasePerBranch are applied after status.environments (later wins).
func wrcsPhasesByBranch(status *promoterv1alpha1.WebRequestCommitStatusStatus) map[string]string {
	phases := make(map[string]string)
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
	return webrequest.NamespaceMetadata{Labels: ns.Labels, Annotations: ns.Annotations}, nil
}

// Execute implements webrequest.HTTPEXecutor.
func (r *WebRequestCommitStatusReconciler) Execute(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, rendered webrequest.RenderedHTTPRequest) (webrequest.HTTPResponse, error) {
	resp, err := r.makeHTTPRequest(ctx, wrcs, rendered)
	if err != nil {
		r.Recorder.Eventf(wrcs, nil, "Warning", constants.WebRequestFailedReason, "MakingHTTPRequest", constants.WebRequestFailedMessage, wrcs.Spec.Key, err)
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to make HTTP request: %w", err)
	}
	return resp, nil
}

// requestTimeout returns spec.httpRequest.timeout, or the default when it is zero.
func requestTimeout(wrcs *promoterv1alpha1.WebRequestCommitStatus) time.Duration {
	if wrcs.Spec.HTTPRequest.Timeout.Duration != 0 {
		return wrcs.Spec.HTTPRequest.Timeout.Duration
	}
	return defaultWebRequestTimeout
}

// makeHTTPRequest authenticates, sends and parses one pre-rendered request.
func (r *WebRequestCommitStatusReconciler) makeHTTPRequest(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, rendered webrequest.RenderedHTTPRequest) (webrequest.HTTPResponse, error) {
	logger := log.FromContext(ctx)
	auth := wrcs.Spec.HTTPRequest.Authentication
	useSCMAuth := auth != nil && auth.Scm != nil

	var allowedHost string
	if useSCMAuth {
		var err error
		allowedHost, err = r.validateURLHostAgainstScmProvider(ctx, wrcs, rendered.URL)
		if err != nil {
			return webrequest.HTTPResponse{}, fmt.Errorf("SCM host validation failed: %w", err)
		}
	}

	var body io.Reader
	if wrcs.Spec.HTTPRequest.BodyTemplate != "" {
		body = strings.NewReader(rendered.Body)
	}

	req, err := http.NewRequestWithContext(ctx, rendered.Method, rendered.URL, body)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to create HTTP request: %w", err)
	}
	for k, v := range rendered.Headers {
		req.Header.Set(k, v)
	}

	httpClient := r.httpClient
	if auth != nil {
		authClient, err := r.applyAuthentication(ctx, wrcs, req)
		if err != nil {
			return webrequest.HTTPResponse{}, fmt.Errorf("failed to apply authentication: %w", err)
		}
		if authClient != nil {
			httpClient = authClient
		}
	}
	if useSCMAuth {
		httpClient = clientWithSCMRedirectPolicy(httpClient, allowedHost)
	}

	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout(wrcs))
	defer cancel()
	req = req.WithContext(reqCtx)

	start := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("HTTP request failed: %w", err)
	}
	if resp == nil {
		return webrequest.HTTPResponse{}, errors.New("HTTP request returned no response")
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			logger.V(4).Info("failed to close HTTP response body", "error", cerr.Error())
		}
	}()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to read HTTP response body: %w", err)
	}
	metrics.RecordWebRequestCommitStatusHTTPRequest(wrcs, resp.StatusCode, time.Since(start))

	var parsed any
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		parsed = string(respBody)
	}

	logger.V(4).Info("HTTP request completed", "statusCode", resp.StatusCode)

	return webrequest.HTTPResponse{
		StatusCode: resp.StatusCode,
		Body:       parsed,
		Headers:    resp.Header,
	}, nil
}

// secretRefName returns the name of a secret reference, or an error when it is nil.
func secretRefName(method string, ref *corev1.LocalObjectReference) (string, error) {
	if ref == nil {
		return "", fmt.Errorf("%s authentication requires secretRef", method)
	}
	return ref.Name, nil
}

// applyAuthentication applies spec.httpRequest.authentication to req. It returns a non-nil client only
// for authentication methods that need their own client (TLS, and SCM when the provider requires it).
func (r *WebRequestCommitStatusReconciler) applyAuthentication(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, req *http.Request) (*http.Client, error) {
	auth := wrcs.Spec.HTTPRequest.Authentication
	if auth == nil {
		return nil, nil
	}

	switch {
	case auth.Basic != nil:
		name, err := secretRefName("basic", auth.Basic.SecretRef)
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, fmt.Errorf("failed to get basic auth secret: %w", err)
		}
		if err := httpauth.ApplyBasicAuth(ctx, secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply basic auth: %w", err)
		}
		return nil, nil
	case auth.Bearer != nil:
		name, err := secretRefName("bearer", auth.Bearer.SecretRef)
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, fmt.Errorf("failed to get bearer auth secret: %w", err)
		}
		if err := httpauth.ApplyBearerAuth(ctx, secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply bearer auth: %w", err)
		}
		return nil, nil
	case auth.OAuth2 != nil:
		name, err := secretRefName("oauth2", auth.OAuth2.SecretRef)
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, fmt.Errorf("failed to get oauth2 secret: %w", err)
		}
		cfg := &httpauth.OAuth2Config{
			SecretName: name,
			TokenURL:   auth.OAuth2.TokenURL,
			Scopes:     auth.OAuth2.Scopes,
		}
		if err := httpauth.ApplyOAuth2Auth(ctx, secret, cfg, req); err != nil {
			return nil, fmt.Errorf("failed to apply oauth2 auth: %w", err)
		}
		return nil, nil
	case auth.TLS != nil:
		name, err := secretRefName("tls", auth.TLS.SecretRef)
		if err != nil {
			return nil, err
		}
		secret, err := r.getAuthSecret(ctx, wrcs.Namespace, name)
		if err != nil {
			return nil, fmt.Errorf("failed to get TLS secret: %w", err)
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
			return nil, fmt.Errorf("failed to apply SCM auth: %w", err)
		}
		return scmClient, nil
	default:
		return nil, nil
	}
}

// getAuthSecret fetches an auth Secret and returns it only when it carries the WebRequestCommitStatus
// opt-in label.
func (r *WebRequestCommitStatusReconciler) getAuthSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	var secret corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret); err != nil {
		return nil, fmt.Errorf("failed to get secret %q: %w", name, err)
	}
	if secret.Labels[promoterv1alpha1.WebRequestCommitStatusAccessLabel] != string(promoterv1alpha1.AccessAllowed) {
		return nil, fmt.Errorf("secret %q is not opted in for WebRequestCommitStatus authentication: label it %s=%q",
			name, promoterv1alpha1.WebRequestCommitStatusAccessLabel, string(promoterv1alpha1.AccessAllowed))
	}
	return &secret, nil
}

// applySCMAuthentication applies the SCM provider credentials of the repository to req.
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

// validateURLHostAgainstScmProvider checks renderedURL against the SCM provider of the PromotionStrategy's
// repository and returns the allowed host.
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
		return "", fmt.Errorf("failed to get GitRepository %q: %w", ps.Spec.RepositoryReference.Name, err)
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

// allowedHostsForScmProvider returns the single host allowed for SCM-authenticated requests, taken from
// the first configured provider block.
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
	default:
		return ""
	}
}

// hostMatches compares a configured host entry with a request host. A configured entry with a port must
// match the full request host (host:port); one without a port matches the request hostname on any port.
func hostMatches(configuredHost, requestHost, requestHostname string) bool {
	configured := &url.URL{Host: configuredHost}
	if configured.Port() != "" {
		return strings.ToLower(configuredHost) == requestHost
	}
	return strings.ToLower(configured.Hostname()) == requestHostname
}

// checkHostAllowed returns nil when u's host matches allowed.
func checkHostAllowed(allowed string, u *url.URL) error {
	if u.Host == "" {
		return fmt.Errorf("URL %q has no host", u.Redacted())
	}
	requestHostname := strings.ToLower(u.Hostname())
	if !hostMatches(allowed, strings.ToLower(u.Host), requestHostname) {
		return fmt.Errorf("URL host %q is not allowed for the configured SCM provider; permitted host: %q", requestHostname, allowed)
	}
	return nil
}

// clientWithSCMRedirectPolicy returns a copy of base whose CheckRedirect only follows redirects to the
// allowed host, without a scheme downgrade from https, and at most maxSCMRedirects times. base is not modified.
func clientWithSCMRedirectPolicy(base *http.Client, allowedHost string) *http.Client {
	c := *base
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxSCMRedirects {
			return fmt.Errorf("stopped after %d redirects", maxSCMRedirects)
		}
		if err := checkHostAllowed(allowedHost, req.URL); err != nil {
			return fmt.Errorf("refusing to follow redirect to %q with SCM credentials: %w", req.URL.Redacted(), err)
		}
		if len(via) > 0 {
			prev := via[len(via)-1].URL
			if strings.EqualFold(prev.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing to follow redirect to %q with SCM credentials: scheme downgrade from https to %s",
					req.URL.Redacted(), req.URL.Scheme)
			}
		}
		return nil
	}
	return &c
}

// wrcsCommitUpserter implements webrequest.CommitStatusEmitter by calling r.upsertCommitStatus.
type wrcsCommitUpserter struct {
	r *WebRequestCommitStatusReconciler
}

// EmitCommitStatus implements webrequest.CommitStatusEmitter.
func (e wrcsCommitUpserter) EmitCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	return e.r.upsertCommitStatus(ctx, wrcs, repositoryRefName, branch, sha, phase, td)
}

// upsertCommitStatus Server-Side-Applies the child CommitStatus for one branch.
func (r *WebRequestCommitStatusReconciler) upsertCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName string, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, templateData webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	commitStatusName := utils.CommitStatusResourceName(ctx, wrcs, branch)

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

	if wrcs.Spec.UrlTemplate != "" {
		renderedURL, err := utils.RenderStringTemplate(wrcs.Spec.UrlTemplate, templateData)
		if err != nil {
			return nil, fmt.Errorf("failed to render URL template: %w", err)
		}
		spec = spec.WithUrl(renderedURL)
	}

	if wrcs.Spec.PublishTo != nil {
		// A non-nil list, including an empty one, is explicit.
		spec = spec.WithPublishTo(*wrcs.Spec.PublishTo)
	}

	commitStatusApply := acv1alpha1.CommitStatus(commitStatusName, wrcs.Namespace).
		WithLabels(utils.CommitStatusStandardLabels(wrcs, branch, wrcs.Spec.Key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind("WebRequestCommitStatus").
			WithName(wrcs.Name).
			WithUID(wrcs.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	commitStatus := &promoterv1alpha1.CommitStatus{}
	commitStatus.Name = commitStatusName
	commitStatus.Namespace = wrcs.Namespace
	if err := r.Patch(ctx, commitStatus, utils.ApplyPatch{ApplyConfig: commitStatusApply}, client.FieldOwner(constants.WebRequestCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus %q: %w", commitStatusName, err)
	}
	return commitStatus, nil
}
