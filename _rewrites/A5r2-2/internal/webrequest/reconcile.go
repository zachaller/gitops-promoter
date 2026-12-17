package webrequest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// ErrHTTPResponseRequiredWhenTriggerFires is returned by a simulator HTTPEXecutor when the trigger fires
// but no mock response was provided. Message verbatim (L2).
var ErrHTTPResponseRequiredWhenTriggerFires = errors.New("HTTPResponse is required when the trigger fires (fill in a mock response, or craft inputs so the trigger does not fire)")

// allowedHTTPMethods are the methods a rendered request may use, in order (L3).
var allowedHTTPMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

// HTTPResponse is the raw HTTP response, exposed to expressions as Response.
type HTTPResponse struct {
	Body       any
	Headers    map[string][]string
	StatusCode int
}

// HTTPEXecutor performs the HTTP round-trip (auth, transport) for a request the engine already rendered
// (B27). The executor MUST NOT re-render templates: status lastRequest.url is the URL passed here.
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

// Reconciler runs reconcile logic with injected HTTP execution and CommitStatus emission.
type Reconciler struct {
	httpExec      HTTPEXecutor
	commitEmitter CommitStatusEmitter
}

// NewReconciler returns a Reconciler using httpExec for HTTP round-trips and commitEmitter for CommitStatus upserts.
func NewReconciler(httpExec HTTPEXecutor, commitEmitter CommitStatusEmitter) *Reconciler {
	return &Reconciler{httpExec: httpExec, commitEmitter: commitEmitter}
}

// BuildRenderedHTTPRequestFromTemplates renders spec.httpRequest (B30–B34).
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

// triggerDecision is the outcome of B25.
type triggerDecision struct {
	shouldFire       bool
	newTriggerData   map[string]any
	triggerVariables map[string]any
}

// decide determines whether to send the HTTP request this reconcile (B25).
func decide(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData, prev previousState) (triggerDecision, error) {
	d := triggerDecision{shouldFire: true}
	mode := wrcs.Spec.Mode
	if mode.Polling != nil && prev.LastRequest.Time != nil && time.Since(prev.LastRequest.Time.Time) < mode.Polling.Interval.Duration {
		d.shouldFire = false
	}
	if mode.Trigger != nil {
		shouldFire, newTriggerData, triggerVariables, err := defaultExpressionEvaluator.evaluateTriggerWhenBranch(ctx, mode.Trigger, td)
		if err != nil {
			return triggerDecision{}, fmt.Errorf("failed to evaluate trigger.when: %w", err)
		}
		d = triggerDecision{shouldFire: shouldFire, newTriggerData: newTriggerData, triggerVariables: triggerVariables}
	}
	return d, nil
}

// requestOutcome is the result of firing or carrying forward (B26–B28).
type requestOutcome struct {
	phase            promoterv1alpha1.CommitStatusPhase
	phasePerBranch   map[string]promoterv1alpha1.CommitStatusPhase
	lastRequest      promoterv1alpha1.WebRequestCommitStatusLastRequest
	triggerOutput    *apiextensionsv1.JSON
	responseOutput   *apiextensionsv1.JSON
	successOutput    *apiextensionsv1.JSON
	successVariables map[string]any
	// td is the template data after this reconcile's updates (TriggerVariables, HTTPRequestVariables, ResponseOutput).
	td TemplateData
}

// successEvaluation is the result of evaluating success.when (variables, expression, output).
type successEvaluation struct {
	phase            promoterv1alpha1.CommitStatusPhase
	phasePerBranch   map[string]promoterv1alpha1.CommitStatusPhase
	successOutput    *apiextensionsv1.JSON
	successVariables map[string]any
}

// evaluateSuccess runs success.when.variables, success.when.expression (B10/B11) and success.when.output (B28).
func evaluateSuccess(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData, resp *HTTPResponse, psContext bool, phaseErrFormat string) (successEvaluation, error) {
	ev := defaultExpressionEvaluator
	when := wrcs.Spec.Success.When
	env, err := ev.enrichWhenExprEnv(ctx, when, successWhenExprData(td, resp))
	if err != nil {
		return successEvaluation{}, fmt.Errorf("failed to evaluate success.when.variables: %w", err)
	}
	var out successEvaluation
	if vars, ok := env["Variables"].(map[string]any); ok {
		out.successVariables = vars
	}

	if psContext {
		out.phase, out.phasePerBranch, err = ev.evaluateValidationExpressionForPromotionStrategy(ctx, when.Expression, env)
	} else {
		out.phase, err = ev.evaluateValidationExpressionForEnvironments(ctx, when.Expression, env)
	}
	if err != nil {
		return successEvaluation{}, fmt.Errorf(phaseErrFormat, err)
	}

	if when.Output != nil && strings.TrimSpace(when.Output.Expression) != "" {
		data, err := ev.evaluateSuccessDataExpression(ctx, when.Output.Expression, env)
		if err != nil {
			return successEvaluation{}, fmt.Errorf("failed to evaluate success.when.output expression: %w", err)
		}
		out.successOutput, err = encodeOutput(data)
		if err != nil {
			return successEvaluation{}, fmt.Errorf("failed to marshal success output: %w", err)
		}
	}
	return out, nil
}

// fireOrCarryForward sends the HTTP request (B27) or carries the previous request forward (B26).
func (r *Reconciler) fireOrCarryForward(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData, prev previousState, d triggerDecision, psContext bool) (requestOutcome, error) {
	logger := log.FromContext(ctx)
	td.TriggerVariables = d.triggerVariables

	triggerOutput, err := encodeOutput(d.newTriggerData)
	if err != nil {
		return requestOutcome{}, fmt.Errorf("failed to marshal trigger output: %w", err)
	}

	if !d.shouldFire {
		logger.V(4).Info("Not sending HTTP request this reconcile", "branch", td.Branch)
		se, err := evaluateSuccess(ctx, wrcs, td, nil, psContext, "failed to evaluate success.when expression: %w")
		if err != nil {
			return requestOutcome{}, err
		}
		td.SuccessVariables = se.successVariables
		return requestOutcome{
			phase:            se.phase,
			phasePerBranch:   se.phasePerBranch,
			lastRequest:      *prev.LastRequest.DeepCopy(),
			triggerOutput:    triggerOutput,
			responseOutput:   prev.ResponseOutputRaw.DeepCopy(),
			successOutput:    se.successOutput,
			successVariables: se.successVariables,
			td:               td,
		}, nil
	}

	httpVars, err := defaultExpressionEvaluator.EvaluateHTTPRequestVariables(ctx, wrcs.Spec.HTTPRequest.HTTPRequestVariables, td)
	if err != nil {
		return requestOutcome{}, fmt.Errorf("failed to evaluate httpRequestVariables: %w", err)
	}
	td.HTTPRequestVariables = httpVars

	rendered, err := BuildRenderedHTTPRequestFromTemplates(wrcs, td)
	if err != nil {
		return requestOutcome{}, fmt.Errorf("failed to render HTTP request: %w", err)
	}

	logger.V(4).Info("Sending HTTP request", "branch", td.Branch, "method", rendered.Method, "url", rendered.URL)
	resp, err := r.httpExec.Execute(ctx, wrcs, rendered)
	if err != nil {
		return requestOutcome{}, fmt.Errorf("HTTP request execution: %w", err)
	}

	statusCode := resp.StatusCode
	now := metav1.Now()
	lastRequest := promoterv1alpha1.WebRequestCommitStatusLastRequest{
		Method:             rendered.Method,
		URL:                rendered.URL,
		Time:               &now,
		ResponseStatusCode: &statusCode,
	}

	var responseOutput *apiextensionsv1.JSON
	if wrcs.Spec.Mode.Trigger != nil && wrcs.Spec.Mode.Trigger.Response != nil {
		data, err := defaultExpressionEvaluator.evaluateResponseDataExpression(ctx, wrcs.Spec.Mode.Trigger.Response.Output.Expression, resp)
		if err != nil {
			return requestOutcome{}, fmt.Errorf("failed to evaluate httpResponse for status: %w", fmt.Errorf("failed to evaluate response data expression: %w", err))
		}
		responseOutput, err = encodeOutput(data)
		if err != nil {
			return requestOutcome{}, fmt.Errorf("failed to evaluate httpResponse for status: %w", err)
		}
		td.ResponseOutput = data
	}

	se, err := evaluateSuccess(ctx, wrcs, td, &resp, psContext, "failed to evaluate validation expression: %w")
	if err != nil {
		return requestOutcome{}, fmt.Errorf("failed to evaluate httpResponse for status: %w", err)
	}
	td.SuccessVariables = se.successVariables

	return requestOutcome{
		phase:            se.phase,
		phasePerBranch:   se.phasePerBranch,
		lastRequest:      lastRequest,
		triggerOutput:    triggerOutput,
		responseOutput:   responseOutput,
		successOutput:    se.successOutput,
		successVariables: se.successVariables,
		td:               td,
	}, nil
}

// emitTemplateData builds the template data passed to the CommitStatus emitter (B47, B57).
func emitTemplateData(o requestOutcome, branch string, phase promoterv1alpha1.CommitStatusPhase) TemplateData {
	td := o.td
	td.Branch = branch
	td.Phase = string(phase)
	if m := decodeNewOutput(o.responseOutput); m != nil {
		td.ResponseOutput = m
	}
	if m := decodeNewOutput(o.triggerOutput); m != nil {
		td.TriggerOutput = m
	}
	if m := decodeNewOutput(o.successOutput); m != nil {
		td.SuccessOutput = m
	}
	td.SuccessVariables = o.successVariables
	return td
}

// skipSuccessVariables evaluates success.when.variables for the skip fast path (B43, B52); errors are
// logged and yield nil.
func skipSuccessVariables(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) map[string]any {
	env, err := defaultExpressionEvaluator.enrichWhenExprEnv(ctx, wrcs.Spec.Success.When, successWhenExprData(td, nil))
	if err != nil {
		log.FromContext(ctx).Info("Failed to evaluate success.when.variables on skip path", "branch", td.Branch, "error", err.Error())
		return nil
	}
	if vars, ok := env["Variables"].(map[string]any); ok {
		return vars
	}
	return nil
}

// requeueAfter returns the requeue interval for the WRCS mode (B29).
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
