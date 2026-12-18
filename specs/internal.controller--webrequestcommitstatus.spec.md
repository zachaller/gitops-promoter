---
specmd: 1
id: internal.controller--webrequestcommitstatus
title: WebRequestCommitStatus controller (HTTP-driven commit status gate)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/webrequestcommitstatus_controller.go
generated: []
tests:
  - internal/controller/webrequestcommitstatus_controller_test.go
  - internal/controller/webrequestcommitstatus_scm_redirect_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - applyconfiguration.api.v1alpha1
  - internal.controller--core
  - internal.webrequest
  - internal.utils
  - internal.utils.httpauth
  - internal.metrics
  - internal.settings
  - internal.types.conditions
  - internal.types.constants
---

## Purpose

The WebRequestCommitStatus (WRCS) controller is the Kubernetes/IO shell around the pure reconcile
engine in [[internal.webrequest]]. Per reconcile it loads the WRCS and its PromotionStrategy, hands
them to `webrequest.Reconciler` (which decides per environment — or once for the whole strategy —
whether to fire the HTTP request, evaluates `trigger`/`success` expressions, carries state forward in
`status`, and computes phases), and supplies that engine with two side-effecting callbacks:

- an **HTTP executor** (`Execute`) that sends the already-rendered HTTP request (the engine renders the
  templates once and passes a `webrequest.RenderedHTTPRequest`) with authentication, SCM-host checks and a
  redirect policy, and parses the response;
- a **CommitStatus emitter** that Server-Side-Applies the child `CommitStatus` for one branch.

Afterwards it emits phase-change events, deletes orphaned child CommitStatuses and inherits NotReady
conditions from the children. It does not enqueue ChangeTransferPolicies (the CTP controller watches
CommitStatuses itself).

All expression semantics, polling/trigger decisions, `status.environments[]` /
`status.promotionStrategyContext` contents (including `lastRequest.{method,url,time,responseStatusCode}`), `lastSuccessfulSha`, `responseOutput`, `successOutput`,
dry-SHA guards, context switching and requeue intervals are implemented by [[internal.webrequest]]
(which stays in place during a rewrite of this unit). Most of the 5000-line held-out test exercises that
engine end-to-end **through this controller**; it passes as long as this unit wires the engine exactly as
described here.

## Concepts

- **TemplateData** (`webrequest.TemplateData`): Go-template / expr data (Branch, Phase,
  PromotionStrategy, WebRequestCommitStatus, NamespaceMetadata, TriggerOutput, ResponseOutput,
  SuccessOutput, TriggerVariables, SuccessVariables, HTTPRequestVariables). Built by the engine.
- **SCM auth**: `spec.httpRequest.authentication.scm` — credentials come from the SCM provider of the
  PromotionStrategy's GitRepository, so the request URL host is restricted to that provider's host.
- **allowed SCM host**: see B20.

## API

```go
package controller

import (
	"context"
	"net/http"
	"net/url"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
)

// WebRequestCommitStatusReconciler reconciles WebRequestCommitStatus resources.
// cmd/main.go and the suite set Client, Scheme, Recorder, SettingsMgr; a unit test sets
// only Client and SettingsMgr and calls getNamespaceMetadata.
type WebRequestCommitStatusReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager
	httpClient  *http.Client // shared default client, created in SetupWithManager (B12)
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=webrequestcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// Reconcile: B1–B11.
func (r *WebRequestCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager: B12.
func (r *WebRequestCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// Execute implements webrequest.HTTPEXecutor (B13).
func (r *WebRequestCommitStatusReconciler) Execute(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, rendered webrequest.RenderedHTTPRequest) (webrequest.HTTPResponse, error)

// wrcsCommitUpserter implements webrequest.CommitStatusEmitter by calling r.upsertCommitStatus (B24).
type wrcsCommitUpserter struct {
	r *WebRequestCommitStatusReconciler
}

func (e wrcsCommitUpserter) EmitCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error)

// wrcsPhasesByBranch flattens per-branch phases from either context mode (B7).
func wrcsPhasesByBranch(status *promoterv1alpha1.WebRequestCommitStatusStatus) map[string]string

// makeHTTPRequest authenticates, sends and parses one pre-rendered request (B14–B18).
func (r *WebRequestCommitStatusReconciler) makeHTTPRequest(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, rendered webrequest.RenderedHTTPRequest) (webrequest.HTTPResponse, error)

// applyAuthentication applies spec.httpRequest.authentication (B19); returns a non-nil client only
// for TLS or SCM auth that needs its own client.
func (r *WebRequestCommitStatusReconciler) applyAuthentication(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, req *http.Request) (*http.Client, error)

// getAuthSecret fetches an auth Secret and enforces the opt-in label (B26).
func (r *WebRequestCommitStatusReconciler) getAuthSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error)

// applySCMAuthentication applies SCM-provider credentials for the repository (B19).
func (r *WebRequestCommitStatusReconciler) applySCMAuthentication(ctx context.Context, namespace string, repositoryRef promoterv1alpha1.ObjectReference, req *http.Request) (*http.Client, error)

// upsertCommitStatus SSA-applies the child CommitStatus for one branch (B24).
func (r *WebRequestCommitStatusReconciler) upsertCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName string, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, templateData webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error)

// getNamespaceMetadata returns the namespace's labels/annotations, or empty metadata when the
// feature is disabled (B4). Called directly by a unit test.
func (r *WebRequestCommitStatusReconciler) getNamespaceMetadata(ctx context.Context, namespace string) (webrequest.NamespaceMetadata, error)

// allowedHostsForScmProvider returns the single host allowed for SCM-authenticated requests (B20).
func allowedHostsForScmProvider(spec *promoterv1alpha1.ClusterScmProviderSpec) string

// hostMatches compares a configured host entry with a request host (B21).
func hostMatches(configuredHost, requestHost, requestHostname string) bool

// checkHostAllowed: nil when u's host matches allowed (B21).
func checkHostAllowed(allowed string, u *url.URL) error

// maxSCMRedirects is the redirect limit of the SCM redirect policy.
const maxSCMRedirects = 10

// clientWithSCMRedirectPolicy returns a COPY of base whose CheckRedirect enforces B22. base is not modified.
func clientWithSCMRedirectPolicy(base *http.Client, allowedHost string) *http.Client

// validateURLHostAgainstScmProvider checks renderedURL against the SCM provider and returns the allowed host (B20).
func (r *WebRequestCommitStatusReconciler) validateURLHostAgainstScmProvider(
	ctx context.Context,
	wrcs *promoterv1alpha1.WebRequestCommitStatus,
	renderedURL string,
) (string, error)

// webRequestCommitStatusPromotionStrategyPredicate filters the PromotionStrategy watch (B27). Called by the
// tests with no arguments; they exercise its Create/Delete/Generic/Update methods directly.
func webRequestCommitStatusPromotionStrategyPredicate() predicate.Funcs
```

Used from other units: `CommitStatusGatePromotionStrategyWatchHandler`, `emitCommitStatusPhaseChangedEvent`,
`ensureControllerInstanceIDStable` ([[internal.controller--core]]), `utils.RegisterControllerOwnerUIDFieldIndex`
([[internal.utils]]).

## Behavior

### Reconcile

- **B1** Register first, as a direct `defer` statement (NOT wrapped in a closure: the function calls
  `recover()` itself, see [[internal.utils#B21]], and `recover()` only works when it is the deferred
  function), `defer utils.HandleReconciliationResult(ctx, startTime, &wrcs, r.Client, r.Recorder,
  constants.WebRequestCommitStatusControllerFieldOwner, &result, &err, &previousReady)`. It persists the
  whole in-memory status (engine-written fields + conditions) via SSA and sets `Ready`:
  True/`Reconciliation successful`, or False with message `Reconciliation failed: <err>`. Never write
  status directly.
- **B2** Get the WRCS; NotFound → `ctrl.Result{}`, nil. Other errors → wrapped error.
- **B3** `previousReady = utils.RemoveReadyCondition(&wrcs)`; then
  `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)` (error returned as-is).
- **B25** Get the PromotionStrategy `{wrcs.Namespace, spec.promotionStrategyRef.name}`. NotFound →
  error `referenced PromotionStrategy %q not found: %w`; other errors wrapped. `status.environments`
  stays empty in that case (tested with `Consistently`).
- **B4** `getNamespaceMetadata(ctx, wrcs.Namespace)` (error → `failed to get namespace metadata: %w`):
  read the mode with `r.SettingsMgr.GetWebRequestCommitStatusNamespaceMetadata(ctx)` (error wrapped);
  when the mode is `promoterv1alpha1.FeatureModeDisabled` return `webrequest.NamespaceMetadata{}` (zero
  value) **without** reading the Namespace. Otherwise Get the cluster-scoped `corev1.Namespace` by name
  exactly once (error `failed to get namespace %q: %w`) and return `{Labels: ns.Labels, Annotations:
  ns.Annotations}`.
- **B5** Build the engine `wr := webrequest.NewReconciler(r, wrcsCommitUpserter{r: r})` (r is the
  `HTTPEXecutor`).
- **B6** Snapshot `previousPhases := wrcsPhasesByBranch(&wrcs.Status)` **before** running the engine.
  Then: when `wrcs.Spec.Mode.Context == promoterv1alpha1.ContextPromotionStrategy` call
  `wr.ReconcileWebRequestCommitStatusPromotionStrategy(ctx, &wrcs, &ps, namespaceMeta)`, otherwise
  `wr.ReconcileWebRequestCommitStatusEnvironments(ctx, &wrcs, &ps, namespaceMeta)`. Both return
  `(commitStatuses, requeueAfter, err)` and mutate `wrcs.Status`. Error → return
  `failed to process WebRequestCommitStatus: %w` (the cause text MUST be preserved: tests look for
  `failed to make HTTP request`, `SCM host validation failed`, `refusing to follow redirect`, the
  opt-in label key, and engine messages such as `when.variables expression must return`).
- **B7** For every `(branch, phase)` in `wrcsPhasesByBranch(&wrcs.Status)` after the engine ran, call
  `emitCommitStatusPhaseChangedEvent(r.Recorder, &wrcs, wrcs.Spec.Key, branch, previousPhases[branch], phase)`
  (core helper: no-op when unchanged; reason `CommitStatusPhaseChanged`; message ends
  `from <prev or <none>> to <phase>`; Warning when phase is `failure`). `wrcsPhasesByBranch` merges
  `status.environments[].{branch,phase}` and, when `status.promotionStrategyContext != nil`, its
  `phasePerBranch[].{branch,phase}` (later wins).
- **B8** `utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, &wrcs, commitStatuses)`
  (error → wrapped). Removes children of this WRCS for environments no longer applicable.
- **B9** `utils.InheritNotReadyConditionFromObjects(&wrcs, promoterConditions.CommitStatusesNotReady, commitStatuses...)`.
- **B11** Return `ctrl.Result{RequeueAfter: requeueAfter}` (value from the engine), nil.

### Setup

- **B12** `SetupWithManager`: first call
  `utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{})`
  (`CleanupOrphanedCommitStatuses` lists children by controller owner; error → `WebRequestCommitStatus controller: <cause>`);
  then set `r.httpClient = &http.Client{Timeout: 60 * time.Second}`; get
  `settings.GetRateLimiterDirect[promoterv1alpha1.WebRequestCommitStatusConfiguration, ctrl.Request]` and
  `settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.WebRequestCommitStatusConfiguration]`
  (errors wrapped); build with `For(&WebRequestCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`,
  `Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.WebRequestCommitStatusList](r.Client), builder.WithPredicates(webRequestCommitStatusPromotionStrategyPredicate()))`,
  `WithOptions(controller.Options{MaxConcurrentReconciles, RateLimiter})`, `Named("webrequestcommitstatus")`.
- **B27** `webRequestCommitStatusPromotionStrategyPredicate()` returns a `predicate.Funcs` whose Create, Delete
  and Generic return `true` (unset funcs) and whose Update returns `true` iff either object is not a
  `*PromotionStrategy`, `metadata.generation` differs, or `status.environments` differs as a whole
  (`!equality.Semantic.DeepEqual(old.Status.Environments, new.Status.Environments)`). Templates and trigger
  expressions see the whole PromotionStrategy, so any environment field (dry/hydrated SHAs, pull request,
  commit statuses, history) passes; only changes limited to `status.conditions`, `observedGeneration` or
  `instanceID` (or no change) are dropped.

### HTTP execution

- **B13** `Execute` calls `makeHTTPRequest`. On error it MUST emit a Warning event on the WRCS with
  reason `WebRequestFailed`, action `MakingHTTPRequest` (a string literal; there is no constant for the
  action), message
  `fmt.Sprintf("HTTP request for commit status %q failed: %v", wrcs.Spec.Key, err)` (constants
  `WebRequestFailedReason` / `WebRequestFailedMessage`), on every failure (not transition-gated), and
  return `failed to make HTTP request: %w`. On success it returns the response.
- **B14** `makeHTTPRequest` receives the request already rendered by the engine
  (`webrequest.RenderedHTTPRequest{Method, URL, Headers, Body}`, produced by
  `webrequest.BuildRenderedHTTPRequestFromTemplates`, see [[internal.webrequest]]); it MUST NOT re-render
  templates, so the URL it requests is exactly the one the engine records in `status ... lastRequest.url`.
- **B15** WHEN `authentication != nil && authentication.scm != nil` THEN before building the request
  call `validateURLHostAgainstScmProvider(ctx, wrcs, rendered.URL)`; error →
  `SCM host validation failed: %w` (no request is sent). Keep the returned allowed host.
- **B16** Create the request with `http.NewRequestWithContext(ctx, rendered.Method, rendered.URL, body)`
  where body is `strings.NewReader(rendered.Body)` only when `spec.httpRequest.bodyTemplate != ""`, else
  nil. Set every rendered header with `req.Header.Set`.
- **B17** Client choice: start from `r.httpClient` (never reassign the shared field — reconciles run
  concurrently); when `authentication != nil`, call `applyAuthentication` (error →
  `failed to apply authentication: %w`); a non-nil returned client replaces it for this request. When SCM
  auth is used, wrap the chosen client with `clientWithSCMRedirectPolicy(client, allowedHost)`. Timeout:
  `spec.httpRequest.timeout` or 30 s when zero, applied via `context.WithTimeout(ctx, timeout)` and
  `req = req.WithContext(reqCtx)` **after** authentication was applied and the client chosen (so an
  OAuth2 token fetch inside `applyAuthentication` runs under the reconcile ctx, not the timeout ctx).
  Order inside `makeHTTPRequest`: SCM host check (B15) → `NewRequestWithContext(ctx, ...)`
  and headers (B16) → authentication → redirect wrapper → timeout ctx → `Do` (B18).
  - **B17.1** `r.httpClient` is set by `SetupWithManager` (B12); tests that construct the reconciler
    directly set it themselves. A nil `r.httpClient` is not handled (no fallback client).
- **B18** `Do` error → `HTTP request failed: %w`; nil response → error. Read the whole body (error
  wrapped). Record `metrics.RecordWebRequestCommitStatusHTTPRequest(wrcs, resp.StatusCode, elapsed)`
  where elapsed spans `Do` through body read (only for completed round-trips). Parse the body with
  `json.Unmarshal` into `any`; on failure use the raw body string. Return
  `webrequest.HTTPResponse{StatusCode, Body: parsed, Headers: resp.Header}`. Non-2xx status codes are
  NOT errors (e.g. a 500 yields a response with `StatusCode 500`).
- **B19** `applyAuthentication` uses the first configured method in this order:
  - `basic`: `getAuthSecret(ns, basic.secretRef.name)` then `httpauth.ApplyBasicAuth(ctx, secret, req)`; returns nil client;
  - `bearer`: same with `httpauth.ApplyBearerAuth`;
  - `oauth2`: secret via `getAuthSecret`, then `httpauth.ApplyOAuth2Auth(ctx, secret,
    &httpauth.OAuth2Config{SecretName: ref name, TokenURL: oauth2.tokenURL, Scopes: oauth2.scopes}, req)`;
  - `tls`: secret via `getAuthSecret`, return `httpauth.BuildTLSClient(ctx, secret, timeout)` (timeout
    as in B17);
  - `scm`: Get the PromotionStrategy again and call `applySCMAuthentication(ctx, wrcs.Namespace,
    ps.Spec.RepositoryReference, req)`, which resolves `(provider, secret, gitRepo)` with
    `utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr,
    repositoryRef, &metav1.ObjectMeta{Namespace: namespace})` and returns
    `httpauth.ApplySCMAuth(ctx, provider, *secret, req, gitRepo)` (for the Fake provider this adds no
    `Authorization`/`Private-Token` header — tested).
  - none set → nil, nil. Errors are wrapped (wording free).
  - `secretRef` is a `*corev1.LocalObjectReference` that the CRD marks required (no `omitempty`); the
    original dereferences `secretRef.Name` without a nil check. A rewrite MAY return an error for a nil
    `secretRef` instead; tests never create one.
- **B26** `getAuthSecret` Gets the Secret (`failed to get secret %q: %w`) and returns it only when its
  label `promoter.argoproj.io/webrequestcommitstatus-access` equals `allowed` (use the existing
  [[api.v1alpha1]] constants `promoterv1alpha1.WebRequestCommitStatusAccessLabel` and
  `promoterv1alpha1.AccessAllowed` (type `promoterv1alpha1.Access`); do not declare local copies); otherwise it returns
  `secret %q is not opted in for WebRequestCommitStatus authentication: label it promoter.argoproj.io/webrequestcommitstatus-access="allowed"`
  before reading any data. (Tested: an unlabeled bearer Secret gives `Ready=False` whose message
  contains the label key and no `status.environments`; after labeling and a spec bump the request
  succeeds.) SCM auth does not go through this check.

### SCM host restriction

- **B20** `validateURLHostAgainstScmProvider`: parse the URL (error wrapped); Get the PromotionStrategy;
  `utils.GetGitRepositoryFromObjectKey(ctx, r.Client, {wrcs.Namespace, ps.Spec.RepositoryReference.Name})`;
  `utils.GetScmProviderFromGitRepository(ctx, r.Client, r.SettingsMgr, gitRepo, wrcs)`;
  `allowed := allowedHostsForScmProvider(provider.GetSpec())`; return `checkHostAllowed(allowed, parsed)`'s
  error or `allowed`. `allowedHostsForScmProvider` picks the first non-nil provider block:
  | block | allowed host |
  |---|---|
  | GitHub | `Domain` or `api.github.com` |
  | GitLab | `Domain` or `gitlab.com` |
  | Forgejo | `Domain` |
  | Gitea | `Domain` |
  | BitbucketCloud | `Domain` or `api.bitbucket.org` |
  | BitbucketDataCenter | `Domain` |
  | AzureDevOps | `Domain` or `dev.azure.com` |
  | Fake | `Domain` |
  | none | `""` |
- **B21** `checkHostAllowed(allowed, u)`: empty `u.Host` → error `URL %q has no host` (`u.Redacted()`).
  `hostMatches(allowed, lower(u.Host), lower(u.Hostname()))`: the configured entry "has a port" when
  `(&url.URL{Host: configured}).Port() != ""` (so `[::1]:8443` has one and `[::1]` does not; an unbracketed
  IPv6 literal such as `::1` parses as having port `1`, so it only matches a request host of exactly `::1`);
  if it has a port, compare `lower(configured)` with the full request `lower(u.Host)`; otherwise compare
  `lower((&url.URL{Host: configured}).Hostname())` with the request hostname (any port allowed).
  Mismatch → error `URL host %q is not allowed for the configured SCM provider; permitted host: %q`
  where the first `%q` is the lowercased request hostname `lower(u.Hostname())` (no port) and the
  second is `allowed` as configured (not lowercased).
- **B22** `clientWithSCMRedirectPolicy(base, allowed)` returns a shallow copy of `*base` (same Timeout,
  Transport, Jar) with `CheckRedirect` set; `base.CheckRedirect` MUST stay nil/unchanged. For each
  redirect, checked in this order: `len(via) >= maxSCMRedirects` → `stopped after 10 redirects`
  (`fmt.Errorf("stopped after %d redirects", maxSCMRedirects)`); target fails `checkHostAllowed` →
  `refusing to follow redirect to %q with SCM credentials: %w`; previous hop (`via[len(via)-1].URL`)
  scheme `https` and target scheme not `https` (case-insensitive) →
  `refusing to follow redirect to %q with SCM credentials: scheme downgrade from https to <scheme>`
  (`<scheme>` = target `URL.Scheme` as written); else follow. Every `%q` here is the target
  `req.URL.Redacted()` (full URL, password redacted). Refused hosts MUST never receive a request.

### Child CommitStatus

- **B24** `upsertCommitStatus` (via `wrcsCommitUpserter.EmitCommitStatus`) SSA-applies (`Patch` with
  `utils.ApplyPatch{ApplyConfig}`, field owner `constants.WebRequestCommitStatusControllerFieldOwner`,
  `client.ForceOwnership`):
  - name `utils.CommitStatusResourceName(ctx, wrcs, branch)`, namespace `wrcs.Namespace`;
  - labels `utils.CommitStatusStandardLabels(wrcs, branch, wrcs.Spec.Key)`;
  - controller owner reference to the WRCS (apiVersion `promoter.argoproj.io/v1alpha1`, kind
    `WebRequestCommitStatus`, name, UID, controller and blockOwnerDeletion true);
  - spec: `repositoryReference.name = repositoryRefName`, `name = wrcs.Spec.Key + "/" + branch`,
    `description` = `utils.RenderStringTemplate(spec.descriptionTemplate, td)` when the template is
    non-empty else `""`, `phase`, `sha`; `publishTo = *spec.publishTo` only when non-nil (explicit empty
    list preserved; a non-nil pointer to a nil slice is passed through unchanged); `url` = rendered `spec.urlTemplate` only when that template is non-empty.
  Render errors → returned (wrapped). Returns the applied object.

## Errors

- **E1** Normative substrings (tests match them in the `Ready` message or returned errors):
  `failed to make HTTP request`, `SCM host validation failed`, `refusing to follow redirect`,
  `https to http`, and the opt-in label key `promoter.argoproj.io/webrequestcommitstatus-access`.

## Literals

| Item | Value |
|---|---|
| SSA field owner | `promoter.argoproj.io/webrequestcommitstatus-controller` |
| Controller name | `webrequestcommitstatus` |
| Shared client timeout | 60 s; per-request default timeout 30 s |
| Event (HTTP failure) | Warning, reason `WebRequestFailed`, action `MakingHTTPRequest`, message `HTTP request for commit status %q failed: %v` |
| Event (phase change) | reason `CommitStatusPhaseChanged` (core helper) |
| Metrics | `webrequest_commit_status_http_requests_total`, `webrequest_commit_status_http_request_duration_seconds` labels `namespace,name,response_code` (via `metrics.RecordWebRequestCommitStatusHTTPRequest`) |
| Opt-in label | `promoter.argoproj.io/webrequestcommitstatus-access` = `allowed` |
| CommitStatus spec.name | `<key>/<branch>` |

## State and Concurrency

- **S1** One reconciler instance serves concurrent reconciles; per-request clients (TLS/SCM, redirect
  wrapper) MUST be local values, never stored on the reconciler.
- **S2** HTTP dedup across reconciles relies on the engine reading state persisted in `status` by the
  previous reconcile's deferred SSA; this controller MUST read the WRCS through the manager client
  (`r.Get`) and must not reset engine-owned status fields.

## Side Effects

- **X1** Outbound HTTP requests (one per environment or one shared, as decided by the engine).
- **X2** SSA of child CommitStatuses; deletion of orphaned children; events; metrics.
- **X3** Registers the CommitStatus controller-owner-UID field index on the manager's field indexer (B12).

## Examples

- **EX1** URL template `<server>/validate/{{ .Branch }}?sha=...`, method POST, header templates
  `X-Branch: {{ .Branch }}`, body template containing the branch: the server receives URL, header
  `X-Branch` and body containing the branch; the child CommitStatus description
  `Checking {{ .Branch }} ({{ .Phase }})` contains the branch and its URL starts with the rendered
  `urlTemplate`.
- **EX2** Closed server URL → `Ready=False` containing `failed to make HTTP request` and a
  `WebRequestFailed` event on the WRCS.
- **EX3** Fake provider domain `allowed.example.com`, URL on `127.0.0.1:<port>` with SCM auth →
  `Ready=False` containing `SCM host validation failed`.
- **EX4** Fake provider domain = SCM server `host:port`; SCM server redirects `/same-host` to `/final` on
  itself → followed, phase success; redirects `/cross-host` to another server → `Ready=False` containing
  `refusing to follow redirect`, the other server gets no request.
- **EX5** Namespace metadata enabled → `getNamespaceMetadata("team-a")` returns the Namespace labels and
  annotations after exactly one Namespace Get; disabled → zero value and zero Namespace Gets.
- **EX6** Predicate (B27), base PS generation 1 with one env `environment/development` (active dry/hydrated
  `dry-a`/`hyd-a`, proposed `dry-p`/`hyd-p`): Create/Delete/Generic → true; unchanged update → false;
  generation+1 → true; an env `environment/staging` appended → true; active hydrated, proposed hydrated or
  active dry SHA changed → true; `PullRequest = {ID: "7"}` → true; only `status.conditions` set → false.
- **EX7** Status assertions in the tests read `status.environments[].lastRequest.time`,
  `.lastRequest.responseStatusCode` (e.g. 200, 500, 503) and `status.promotionStrategyContext.lastRequest.*`;
  `lastRequest.time` stays nil when the trigger never fired. These fields are filled by [[internal.webrequest]].

## Freedom

- Log messages and V-levels; wrapped-error prefixes other than those in E1/B13/B15/B26.
- How `Execute` and the emitter adapter are structured, as long as the listed identifiers exist with the
  given signatures.

## Notes

- Test fixtures `testdata/WebRequestCommitStatus*.yaml` strict-unmarshal is [[api.v1alpha1]].
- Original behaviour: the original wraps `utils.HandleReconciliationResult` in a deferred closure
  (`defer func() { utils.HandleReconciliationResult(...) }()`). Because `recover()` inside it is then not
  called directly by the deferred function, it returns nil and panic recovery is silently disabled for
  this controller (controller-runtime still recovers the panic, but no `Ready=False`/event is written).
  Tests do not observe this. B1 requires the direct `defer`, which restores the intended recovery.
- The webrequest simulator (`webrequestsimulator/`) reuses [[internal.webrequest]] with its own executor
  and emitter; it does not import this file.
