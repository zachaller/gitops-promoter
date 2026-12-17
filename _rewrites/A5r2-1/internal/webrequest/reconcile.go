package webrequest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// ErrHTTPResponseRequiredWhenTriggerFires is returned by a simulator HTTPEXecutor when the trigger fires
// but no mock response was provided.
var ErrHTTPResponseRequiredWhenTriggerFires = errors.New("HTTPResponse is required when the trigger fires (fill in a mock response, or craft inputs so the trigger does not fire)")

// reportOnProposed is the ReportOn value for which the skip fast path applies.
const reportOnProposed = "proposed"

// allowedHTTPMethods lists the HTTP methods a request may use, in order.
var allowedHTTPMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

// HTTPEXecutor performs the HTTP round-trip (auth, transport) for a request the engine already rendered.
// The executor MUST NOT re-render templates: status lastRequest.url is the URL passed here.
type HTTPEXecutor interface {
	Execute(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, rendered RenderedHTTPRequest) (HTTPResponse, error)
}

// CommitStatusEmitter creates or updates one CommitStatus per environment per reconcile.
type CommitStatusEmitter interface {
	EmitCommitStatus(
		ctx context.Context,
		wrcs *promoterv1alpha1.WebRequestCommitStatus,
		repositoryRefName, branch, sha string,
		phase promoterv1alpha1.CommitStatusPhase,
		td TemplateData,
	) (*promoterv1alpha1.CommitStatus, error)
}

// RenderedHTTPRequest is a fully rendered HTTP request (diagnostics / executor input).
type RenderedHTTPRequest struct {
	Branch  string
	Method  string
	URL     string
	Headers map[string]string
	Body    string
}

// BuildRenderedHTTPRequestFromTemplates renders spec.httpRequest (method, URL, body and headers) with td.
func BuildRenderedHTTPRequestFromTemplates(wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) (RenderedHTTPRequest, error) {
	spec := wrcs.Spec.HTTPRequest

	method := spec.Method
	if spec.MethodTemplate != "" {
		rendered, err := utils.RenderStringTemplate(spec.MethodTemplate, td)
		if err != nil {
			return RenderedHTTPRequest{}, fmt.Errorf("failed to render method template: %w", err)
		}
		method = strings.ToUpper(strings.TrimSpace(rendered))
	}
	if !slices.Contains(allowedHTTPMethods, method) {
		return RenderedHTTPRequest{}, fmt.Errorf("invalid HTTP method %q (must be one of %s)", method, strings.Join(allowedHTTPMethods, ", "))
	}

	renderedURL, err := utils.RenderStringTemplate(spec.URLTemplate, td)
	if err != nil {
		return RenderedHTTPRequest{}, fmt.Errorf("failed to render URL template: %w", err)
	}

	var body string
	if spec.BodyTemplate != "" {
		body, err = utils.RenderStringTemplate(spec.BodyTemplate, td)
		if err != nil {
			return RenderedHTTPRequest{}, fmt.Errorf("failed to render body template: %w", err)
		}
	}

	var headers map[string]string
	if len(spec.HeaderTemplates) > 0 {
		headers = make(map[string]string, len(spec.HeaderTemplates))
		for name, tmpl := range spec.HeaderTemplates {
			value, err := utils.RenderStringTemplate(tmpl, td)
			if err != nil {
				return RenderedHTTPRequest{}, fmt.Errorf("failed to render header template %q: %w", name, err)
			}
			headers[name] = value
		}
	}

	return RenderedHTTPRequest{
		Branch:  td.Branch,
		Method:  method,
		URL:     renderedURL,
		Headers: headers,
		Body:    body,
	}, nil
}

// Reconciler runs reconcile logic with injected HTTP execution and CommitStatus emission.
type Reconciler struct {
	httpExec      HTTPEXecutor
	commitEmitter CommitStatusEmitter
}

// NewReconciler returns a Reconciler using httpExec for HTTP round-trips and commitEmitter for CommitStatus upserts.
func NewReconciler(httpExec HTTPEXecutor, commitEmitter CommitStatusEmitter) *Reconciler {
	return &Reconciler{httpExec: httpExec, commitEmitter: commitEmitter}
}

// httpDecision is the result of deciding whether to send the HTTP request this reconcile.
type httpDecision struct {
	shouldFire       bool
	newTriggerData   map[string]any
	triggerVariables map[string]any
}

// decide determines whether the request fires (polling interval or trigger expression) and sets
// td.TriggerVariables.
func (r *Reconciler) decide(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, lastRequestTime *metav1.Time) (httpDecision, error) {
	d := httpDecision{shouldFire: true}
	mode := wrcs.Spec.Mode
	if mode.Polling != nil && lastRequestTime != nil && time.Since(lastRequestTime.Time) < mode.Polling.Interval.Duration {
		d.shouldFire = false
	}
	if mode.Trigger != nil {
		shouldFire, newTriggerData, triggerVariables, err := defaultExpressionEvaluator.evaluateTriggerWhenBranch(ctx, mode.Trigger, *td)
		if err != nil {
			return httpDecision{}, fmt.Errorf("failed to evaluate trigger.when: %w", err)
		}
		d = httpDecision{shouldFire: shouldFire, newTriggerData: newTriggerData, triggerVariables: triggerVariables}
	}
	td.TriggerVariables = d.triggerVariables
	return d, nil
}

// requestOutcome is the result of firing or carrying forward the HTTP request.
type requestOutcome struct {
	phase            promoterv1alpha1.CommitStatusPhase
	phasePerBranch   map[string]promoterv1alpha1.CommitStatusPhase
	lastRequest      promoterv1alpha1.WebRequestCommitStatusLastRequest
	responseOutput   *apiextensionsv1.JSON
	successOutput    *apiextensionsv1.JSON
	successVariables map[string]any
}

// successEvalErrors holds the error prefixes used while evaluating success.when.
type successEvalErrors struct {
	phasePrefix string
}

// evaluateSuccess evaluates success.when.variables, success.when (per context) and success.when.output.
func (r *Reconciler) evaluateSuccess(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData, resp *HTTPResponse, psContext bool, errs successEvalErrors, out *requestOutcome) error {
	ev := defaultExpressionEvaluator
	when := wrcs.Spec.Success.When

	env, err := ev.enrichWhenExprEnv(ctx, when, successWhenExprData(td, resp))
	if err != nil {
		return fmt.Errorf("failed to evaluate success.when.variables: %w", err)
	}
	out.successVariables = variablesFromEnv(env)

	if psContext {
		phase, perBranch, err := ev.evaluateValidationExpressionForPromotionStrategy(ctx, when.Expression, env)
		if err != nil {
			return fmt.Errorf("%s: %w", errs.phasePrefix, err)
		}
		out.phase = phase
		out.phasePerBranch = perBranch
	} else {
		phase, err := ev.evaluateValidationExpressionForEnvironments(ctx, when.Expression, env)
		if err != nil {
			return fmt.Errorf("%s: %w", errs.phasePrefix, err)
		}
		out.phase = phase
	}

	if when.Output != nil && when.Output.Expression != "" {
		successData, err := ev.evaluateSuccessDataExpression(ctx, when.Output.Expression, env)
		if err != nil {
			return fmt.Errorf("failed to evaluate success.when.output expression: %w", err)
		}
		out.successOutput, err = marshalOutput(successData)
		if err != nil {
			return fmt.Errorf("failed to evaluate success.when.output expression: %w", err)
		}
	}
	return nil
}

// carryForward evaluates success.when without an HTTP response, keeping the previous lastRequest and
// ResponseOutput.
func (r *Reconciler) carryForward(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData, prev previousState, psContext bool) (requestOutcome, error) {
	out := requestOutcome{
		lastRequest:    prev.lastRequest(),
		responseOutput: prev.ResponseOutput,
	}
	if err := r.evaluateSuccess(ctx, wrcs, td, nil, psContext, successEvalErrors{phasePrefix: "failed to evaluate success.when expression"}, &out); err != nil {
		return requestOutcome{}, err
	}
	return out, nil
}

// fire renders and sends the HTTP request, then evaluates the response. td is updated with
// HTTPRequestVariables and, when a response output is configured, ResponseOutput.
func (r *Reconciler) fire(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, psContext bool) (requestOutcome, error) {
	vars, err := defaultExpressionEvaluator.EvaluateHTTPRequestVariables(ctx, wrcs.Spec.HTTPRequest.HTTPRequestVariables, *td)
	if err != nil {
		return requestOutcome{}, fmt.Errorf("failed to evaluate httpRequestVariables: %w", err)
	}
	td.HTTPRequestVariables = vars

	rendered, err := BuildRenderedHTTPRequestFromTemplates(wrcs, *td)
	if err != nil {
		return requestOutcome{}, fmt.Errorf("failed to render HTTP request: %w", err)
	}

	resp, err := r.httpExec.Execute(ctx, wrcs, rendered)
	if err != nil {
		return requestOutcome{}, fmt.Errorf("HTTP request execution: %w", err)
	}

	now := metav1.Now()
	statusCode := resp.StatusCode
	out := requestOutcome{
		lastRequest: promoterv1alpha1.WebRequestCommitStatusLastRequest{
			Method:             rendered.Method,
			URL:                rendered.URL,
			Time:               &now,
			ResponseStatusCode: &statusCode,
		},
	}

	if err := r.evaluateResponse(ctx, wrcs, td, resp, psContext, &out); err != nil {
		return requestOutcome{}, fmt.Errorf("failed to evaluate httpResponse for status: %w", err)
	}
	return out, nil
}

// evaluateResponse evaluates trigger.response.output (if any) and success.when against resp.
func (r *Reconciler) evaluateResponse(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, resp HTTPResponse, psContext bool, out *requestOutcome) error {
	trigger := wrcs.Spec.Mode.Trigger
	if trigger != nil && trigger.Response != nil {
		responseData, err := defaultExpressionEvaluator.evaluateResponseDataExpression(ctx, trigger.Response.Output.Expression, resp)
		if err != nil {
			return fmt.Errorf("failed to evaluate response data expression: %w", err)
		}
		out.responseOutput, err = marshalOutput(responseData)
		if err != nil {
			return fmt.Errorf("failed to evaluate response data expression: %w", err)
		}
		td.ResponseOutput = responseData
	}
	return r.evaluateSuccess(ctx, wrcs, *td, &resp, psContext, successEvalErrors{phasePrefix: "failed to evaluate validation expression"}, out)
}

// fireOrCarryForward runs the HTTP request when d.shouldFire, else carries the previous state forward.
func (r *Reconciler) fireOrCarryForward(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, prev previousState, d httpDecision, psContext bool) (requestOutcome, error) {
	if d.shouldFire {
		return r.fire(ctx, wrcs, td, psContext)
	}
	return r.carryForward(ctx, wrcs, *td, prev, psContext)
}

// requeueAfter returns the requeue interval for the configured mode.
func requeueAfter(wrcs *promoterv1alpha1.WebRequestCommitStatus) time.Duration {
	switch {
	case wrcs.Spec.Mode.Polling != nil:
		return wrcs.Spec.Mode.Polling.Interval.Duration
	case wrcs.Spec.Mode.Trigger != nil:
		return wrcs.Spec.Mode.Trigger.RequeueDuration.Duration
	default:
		return 0
	}
}

// skipSuccessVariables evaluates success.when.variables for the skip fast path; errors are logged and yield nil.
func skipSuccessVariables(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) map[string]any {
	env, err := defaultExpressionEvaluator.enrichWhenExprEnv(ctx, wrcs.Spec.Success.When, successWhenExprData(td, nil))
	if err != nil {
		log.FromContext(ctx).Info("failed to evaluate success.when.variables for skipped reconcile", "error", err.Error())
		return nil
	}
	return variablesFromEnv(env)
}

// emitTemplateData returns td with the new outputs (when present), phase and variables applied, for emission.
func emitTemplateData(td TemplateData, triggerOutput, responseOutput, successOutput *apiextensionsv1.JSON, phase promoterv1alpha1.CommitStatusPhase, successVariables map[string]any) TemplateData {
	if m := outputMap(triggerOutput); m != nil {
		td.TriggerOutput = m
	}
	if m := outputMap(responseOutput); m != nil {
		td.ResponseOutput = m
	}
	if m := outputMap(successOutput); m != nil {
		td.SuccessOutput = m
	}
	td.Phase = string(phase)
	td.SuccessVariables = successVariables
	return td
}

// ReconcileWebRequestCommitStatusPromotionStrategy reconciles a WRCS in promotionstrategy context: one
// shared decision and request for all applicable environments, optionally with per-branch phases.
func (r *Reconciler) ReconcileWebRequestCommitStatusPromotionStrategy(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, requeueAfterDuration time.Duration, err error) {
	logger := log.FromContext(ctx)
	envs := applicableEnvironments(wrcs, ps)
	if len(envs) == 0 {
		wrcs.Status.Environments = nil
		wrcs.Status.PromotionStrategyContext = nil
		return nil, 0, nil
	}

	snapshot := wrcs.DeepCopy()
	shas, err := resolveCurrentSHAs(ps, envs, wrcs.Spec.ReportOn)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to resolve current SHAs (context=promotionstrategy): %w", err)
	}

	prevCtx := snapshot.Status.PromotionStrategyContext
	prev := previousStateFromPromotionStrategyContext(ctx, prevCtx)
	repoRefName := ps.Spec.RepositoryReference.Name
	requeue := requeueAfter(wrcs)

	prevLastSuccessful := map[string]string{}
	if prevCtx != nil {
		for _, item := range prevCtx.LastSuccessfulShas {
			prevLastSuccessful[item.Branch] = item.LastSuccessfulSha
		}
	}

	// Skip fast path: every applicable branch already succeeded on its current SHA.
	if wrcs.Spec.Mode.Polling != nil && wrcs.Spec.ReportOn == reportOnProposed && prevCtx != nil && len(prevCtx.LastSuccessfulShas) > 0 {
		allSucceeded := true
		for _, env := range envs {
			phase, ok := prev.PhasePerBranch[env.Branch]
			if !ok || phase != promoterv1alpha1.CommitPhaseSuccess || prevLastSuccessful[env.Branch] != shas[env.Branch] {
				allSucceeded = false
				break
			}
		}
		if allSucceeded {
			logger.V(4).Info("all environments already succeeded on current SHAs, skipping HTTP request (context=promotionstrategy)")
			baseTD := TemplateData{
				Phase:                  string(promoterv1alpha1.CommitPhaseSuccess),
				Branch:                 "",
				PromotionStrategy:      ps,
				WebRequestCommitStatus: snapshot,
				NamespaceMetadata:      namespaceMeta,
				TriggerOutput:          prev.TriggerOutputMap,
				ResponseOutput:         prev.ResponseOutputMap,
				SuccessOutput:          prev.SuccessOutputMap,
			}
			baseTD.SuccessVariables = skipSuccessVariables(ctx, wrcs, baseTD)
			statuses := make([]*promoterv1alpha1.CommitStatus, 0, len(envs))
			for _, env := range envs {
				td := baseTD
				td.Branch = env.Branch
				cs, err := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, env.Branch, shas[env.Branch], promoterv1alpha1.CommitPhaseSuccess, td)
				if err != nil {
					return nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q (context=promotionstrategy): %w", env.Branch, err)
				}
				statuses = append(statuses, cs)
			}
			wrcs.Status.Environments = nil
			wrcs.Status.PromotionStrategyContext = prevCtx.DeepCopy()
			return statuses, requeue, nil
		}
	}

	td := TemplateData{
		Branch:                 "",
		Phase:                  string(prev.Phase),
		PromotionStrategy:      ps,
		WebRequestCommitStatus: snapshot,
		NamespaceMetadata:      namespaceMeta,
		TriggerOutput:          prev.TriggerOutputMap,
		ResponseOutput:         prev.ResponseOutputMap,
		SuccessOutput:          prev.SuccessOutputMap,
	}
	decision, err := r.decide(ctx, wrcs, &td, prev.LastRequestTime)
	if err != nil {
		return nil, 0, fmt.Errorf("trigger decision (context=promotionstrategy): %w", err)
	}
	out, err := r.fireOrCarryForward(ctx, wrcs, &td, prev, decision, true)
	if err != nil {
		return nil, 0, err
	}
	triggerOutput, err := marshalOutput(decision.newTriggerData)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to marshal trigger output (context=promotionstrategy): %w", err)
	}

	// Last successful SHAs.
	lastSuccessful := make(map[string]string, len(prevLastSuccessful)+len(envs))
	for b, sha := range prevLastSuccessful {
		lastSuccessful[b] = sha
	}
	phases := getPhasesByBranch(envs, out.phase, out.phasePerBranch)
	for _, env := range envs {
		if phases[env.Branch] == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessful[env.Branch] = shas[env.Branch]
		}
	}

	phaseItems := make([]promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem, 0, len(phases))
	for b, p := range phases {
		phaseItems = append(phaseItems, promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem{Branch: b, Phase: p})
	}
	sort.Slice(phaseItems, func(i, j int) bool { return phaseItems[i].Branch < phaseItems[j].Branch })

	var shaItems []promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem
	for b, sha := range lastSuccessful {
		shaItems = append(shaItems, promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem{Branch: b, LastSuccessfulSha: sha})
	}
	sort.Slice(shaItems, func(i, j int) bool { return shaItems[i].Branch < shaItems[j].Branch })

	// Record status before emitting so a failing emit still records that the request was sent.
	wrcs.Status.Environments = nil
	wrcs.Status.PromotionStrategyContext = &promoterv1alpha1.WebRequestCommitStatusPromotionStrategyContextStatus{
		PhasePerBranch:     phaseItems,
		LastRequest:        out.lastRequest,
		TriggerOutput:      triggerOutput,
		ResponseOutput:     out.responseOutput,
		SuccessOutput:      out.successOutput,
		LastSuccessfulShas: shaItems,
	}

	statuses := make([]*promoterv1alpha1.CommitStatus, 0, len(envs))
	for _, env := range envs {
		phase := phases[env.Branch]
		emitTD := emitTemplateData(td, triggerOutput, out.responseOutput, out.successOutput, phase, out.successVariables)
		emitTD.Branch = env.Branch
		cs, err := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, env.Branch, shas[env.Branch], phase, emitTD)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q (context=promotionstrategy): %w", env.Branch, err)
		}
		statuses = append(statuses, cs)
	}
	return statuses, requeue, nil
}
