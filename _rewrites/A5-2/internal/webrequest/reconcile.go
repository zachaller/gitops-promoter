package webrequest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// allowedHTTPMethods lists the HTTP methods a WebRequestCommitStatus may use, in message order.
var allowedHTTPMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

// RenderedHTTPRequest is a fully rendered HTTP request (diagnostics / executor input).
type RenderedHTTPRequest struct {
	Branch  string
	Method  string
	URL     string
	Headers map[string]string
	Body    string
}

// BuildRenderedHTTPRequestFromTemplates renders spec.httpRequest (method, URL, body, headers) with td.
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
	valid := false
	for _, m := range allowedHTTPMethods {
		if method == m {
			valid = true
			break
		}
	}
	if !valid {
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

// NewReconciler returns a Reconciler that sends requests through httpExec and emits CommitStatuses
// through commitEmitter.
func NewReconciler(httpExec HTTPEXecutor, commitEmitter CommitStatusEmitter) *Reconciler {
	return &Reconciler{httpExec: httpExec, commitEmitter: commitEmitter}
}

// httpOutcome is the result of one decision + (request or carry-forward) + success evaluation.
type httpOutcome struct {
	phase                  promoterv1alpha1.CommitStatusPhase
	phasePerBranch         map[string]promoterv1alpha1.CommitStatusPhase
	lastRequestTime        *metav1.Time
	lastResponseStatusCode *int
	triggerOutput          *apiextensionsv1.JSON
	responseOutput         *apiextensionsv1.JSON
	successOutput          *apiextensionsv1.JSON
	triggerVariables       map[string]any
	successVariables       map[string]any
}

// decide determines whether the HTTP request should be sent this reconcile and sets td.TriggerVariables.
func (r *Reconciler) decide(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, prev previousState) (shouldFire bool, newTriggerData map[string]any, err error) {
	shouldFire = true
	mode := wrcs.Spec.Mode
	if mode.Polling != nil && prev.LastRequestTime != nil && time.Since(prev.LastRequestTime.Time) < mode.Polling.Interval.Duration {
		shouldFire = false
	}
	var triggerVariables map[string]any
	if mode.Trigger != nil {
		shouldFire, newTriggerData, triggerVariables, err = defaultExpressionEvaluator.evaluateTriggerWhenBranch(ctx, mode.Trigger, *td)
		if err != nil {
			return false, nil, fmt.Errorf("failed to evaluate trigger.when: %w", err)
		}
	}
	td.TriggerVariables = triggerVariables
	return shouldFire, newTriggerData, nil
}

// runOutcome either sends the HTTP request (shouldFire) or carries forward the previous request state,
// then evaluates success.when for the given context.
func (r *Reconciler) runOutcome(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, prev previousState, shouldFire bool, newTriggerData map[string]any, psContext bool) (httpOutcome, error) {
	ev := defaultExpressionEvaluator
	out := httpOutcome{triggerVariables: td.TriggerVariables}

	triggerOutput, err := encodeOutput(newTriggerData)
	if err != nil {
		return httpOutcome{}, fmt.Errorf("failed to marshal trigger output: %w", err)
	}
	out.triggerOutput = triggerOutput

	var resp *HTTPResponse
	phaseErrFmt := "failed to evaluate success.when expression: %w"
	if shouldFire {
		vars, err := ev.EvaluateHTTPRequestVariables(ctx, wrcs.Spec.HTTPRequest.HTTPRequestVariables, *td)
		if err != nil {
			return httpOutcome{}, fmt.Errorf("failed to evaluate httpRequestVariables: %w", err)
		}
		td.HTTPRequestVariables = vars

		response, err := r.httpExec.Execute(ctx, wrcs, *td)
		if err != nil {
			return httpOutcome{}, fmt.Errorf("HTTP request execution: %w", err)
		}
		now := metav1.Now()
		statusCode := response.StatusCode
		out.lastRequestTime = &now
		out.lastResponseStatusCode = &statusCode

		if wrcs.Spec.Mode.Trigger != nil && wrcs.Spec.Mode.Trigger.Response != nil {
			respData, err := ev.evaluateResponseDataExpression(ctx, wrcs.Spec.Mode.Trigger.Response.Output.Expression, response)
			if err != nil {
				return httpOutcome{}, fmt.Errorf("failed to evaluate response data expression: %w", err)
			}
			out.responseOutput, err = encodeOutput(respData)
			if err != nil {
				return httpOutcome{}, fmt.Errorf("failed to marshal response output: %w", err)
			}
			td.ResponseOutput = respData
		}
		resp = &response
		phaseErrFmt = "failed to evaluate validation expression: %w"
	} else {
		out.lastRequestTime = prev.LastRequestTime
		out.lastResponseStatusCode = prev.LastResponseStatusCode
		out.responseOutput = prev.ResponseOutputJSON
	}

	env, err := ev.enrichWhenExprEnv(ctx, wrcs.Spec.Success.When, successWhenExprData(*td, resp))
	if err != nil {
		return httpOutcome{}, fmt.Errorf("failed to evaluate success.when.variables: %w", err)
	}
	if v, ok := env["Variables"].(map[string]any); ok {
		out.successVariables = v
	}

	if psContext {
		out.phase, out.phasePerBranch, err = ev.evaluateValidationExpressionForPromotionStrategy(ctx, wrcs.Spec.Success.When.Expression, env)
	} else {
		out.phase, err = ev.evaluateValidationExpressionForEnvironments(ctx, wrcs.Spec.Success.When.Expression, env)
	}
	if err != nil {
		return httpOutcome{}, fmt.Errorf(phaseErrFmt, err)
	}

	out.successOutput, err = evaluateSuccessOutput(ctx, wrcs, env)
	if err != nil {
		return httpOutcome{}, err
	}
	return out, nil
}

// evaluateSuccessOutput evaluates success.when.output (if set) and returns its JSON encoding.
func evaluateSuccessOutput(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, env map[string]any) (*apiextensionsv1.JSON, error) {
	output := wrcs.Spec.Success.When.Output
	if output == nil || output.Expression == "" {
		return nil, nil
	}
	data, err := defaultExpressionEvaluator.evaluateSuccessDataExpression(ctx, output.Expression, env)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate success.when.output expression: %w", err)
	}
	encoded, err := encodeOutput(data)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal success output: %w", err)
	}
	return encoded, nil
}

// emitTemplateData returns td with this reconcile's outputs, variables and the given phase applied,
// for rendering CommitStatus templates.
func emitTemplateData(ctx context.Context, td TemplateData, out httpOutcome, phase string) TemplateData {
	emitTD := td
	if m := decodeOutput(ctx, "responseOutput", out.responseOutput); m != nil {
		emitTD.ResponseOutput = m
	}
	if m := decodeOutput(ctx, "triggerOutput", out.triggerOutput); m != nil {
		emitTD.TriggerOutput = m
	}
	if m := decodeOutput(ctx, "successOutput", out.successOutput); m != nil {
		emitTD.SuccessOutput = m
	}
	emitTD.Phase = phase
	emitTD.TriggerVariables = out.triggerVariables
	emitTD.SuccessVariables = out.successVariables
	return emitTD
}

// skipSuccessVariables computes success.when.variables for the skip fast path; errors yield nil.
func skipSuccessVariables(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) map[string]any {
	env, err := defaultExpressionEvaluator.enrichWhenExprEnv(ctx, wrcs.Spec.Success.When, successWhenExprData(td, nil))
	if err != nil {
		log.FromContext(ctx).Info("failed to evaluate success.when.variables on skip path", "error", err.Error())
		return nil
	}
	if v, ok := env["Variables"].(map[string]any); ok {
		return v
	}
	return nil
}

// requeueAfter returns the requeue duration for the WRCS mode.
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

// resolveCurrentSHAs returns the reported SHA (per reportOn) of every applicable environment branch.
func resolveCurrentSHAs(ps *promoterv1alpha1.PromotionStrategy, envs []promoterv1alpha1.Environment, reportOn string) (map[string]string, error) {
	shas := make(map[string]string, len(envs))
	for _, env := range envs {
		var found *promoterv1alpha1.EnvironmentStatus
		for i := range ps.Status.Environments {
			if ps.Status.Environments[i].Branch == env.Branch {
				found = &ps.Status.Environments[i]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("environment %q not found in PromotionStrategy status", env.Branch)
		}
		sha := found.Proposed.Hydrated.Sha
		if reportOn == constants.CommitRefActive {
			sha = found.Active.Hydrated.Sha
		}
		if sha == "" {
			return nil, fmt.Errorf("no SHA available for environment %q (reportOn: %q)", env.Branch, reportOn)
		}
		shas[env.Branch] = sha
	}
	return shas, nil
}

// ReconcileWebRequestCommitStatusPromotionStrategy runs one reconcile in context=promotionstrategy: one
// shared decision and (at most) one HTTP request for all applicable environments, with optional
// per-branch phases. It writes wrcs.Status.PromotionStrategyContext.
func (r *Reconciler) ReconcileWebRequestCommitStatusPromotionStrategy(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, transitionedBranches []string, requeueAfterDuration time.Duration, err error) {
	envs := utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)
	if len(envs) == 0 {
		wrcs.Status.Environments = nil
		wrcs.Status.PromotionStrategyContext = nil
		return nil, nil, 0, nil
	}

	snapshot := wrcs.DeepCopy()
	shas, err := resolveCurrentSHAs(ps, envs, wrcs.Spec.ReportOn)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to resolve current SHAs (context=promotionstrategy): %w", err)
	}

	prevContext := snapshot.Status.PromotionStrategyContext
	prev := previousStateFromPromotionStrategyContext(ctx, prevContext)
	prevLastSuccessful := map[string]string{}
	if prevContext != nil {
		for _, item := range prevContext.LastSuccessfulShas {
			prevLastSuccessful[item.Branch] = item.LastSuccessfulSha
		}
	}
	prevDefault := promoterv1alpha1.CommitStatusPhase(prev.Phase)
	repoRefName := ps.Spec.RepositoryReference.Name
	requeue := requeueAfter(wrcs)

	// Skip fast path: polling on proposed and every branch already successful for its current SHA.
	if wrcs.Spec.Mode.Polling != nil && wrcs.Spec.ReportOn == constants.CommitRefProposed && prevContext != nil && len(prevContext.LastSuccessfulShas) > 0 {
		allSuccessful := true
		for _, env := range envs {
			if resolvePhaseForBranch(env.Branch, prevDefault, prev.PhasePerBranch) != promoterv1alpha1.CommitPhaseSuccess {
				allSuccessful = false
				break
			}
			if last, ok := prevLastSuccessful[env.Branch]; !ok || last != shas[env.Branch] {
				allSuccessful = false
				break
			}
		}
		if allSuccessful {
			baseTD := TemplateData{
				NamespaceMetadata:      namespaceMeta,
				PromotionStrategy:      ps,
				WebRequestCommitStatus: snapshot,
				TriggerOutput:          prev.TriggerOutput,
				ResponseOutput:         prev.ResponseOutput,
				SuccessOutput:          prev.SuccessOutput,
				Branch:                 "",
				Phase:                  string(promoterv1alpha1.CommitPhaseSuccess),
			}
			baseTD.SuccessVariables = skipSuccessVariables(ctx, wrcs, baseTD)
			log.FromContext(ctx).V(4).Info("skipping HTTP request; all environments already successful for their SHAs")
			for _, env := range envs {
				td := baseTD
				td.Branch = env.Branch
				cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, env.Branch, shas[env.Branch], promoterv1alpha1.CommitPhaseSuccess, td)
				if emitErr != nil {
					return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q (context=promotionstrategy): %w", env.Branch, emitErr)
				}
				commitStatuses = append(commitStatuses, cs)
			}
			wrcs.Status.Environments = nil
			wrcs.Status.PromotionStrategyContext = prevContext.DeepCopy()
			return commitStatuses, nil, requeue, nil
		}
	}

	td := TemplateData{
		NamespaceMetadata:      namespaceMeta,
		PromotionStrategy:      ps,
		WebRequestCommitStatus: snapshot,
		TriggerOutput:          prev.TriggerOutput,
		ResponseOutput:         prev.ResponseOutput,
		SuccessOutput:          prev.SuccessOutput,
		Branch:                 "",
		Phase:                  prev.Phase,
	}
	shouldFire, newTriggerData, err := r.decide(ctx, wrcs, &td, prev)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("trigger decision (context=promotionstrategy): %w", err)
	}
	out, err := r.runOutcome(ctx, wrcs, &td, prev, shouldFire, newTriggerData, true)
	if err != nil {
		return nil, nil, 0, err
	}

	phases := getPhasesByBranch(envs, out.phase, out.phasePerBranch)

	lastSuccessful := make(map[string]string, len(prevLastSuccessful)+len(envs))
	for b, s := range prevLastSuccessful {
		lastSuccessful[b] = s
	}
	for _, env := range envs {
		if phases[env.Branch] == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessful[env.Branch] = shas[env.Branch]
		}
		prevPhase := resolvePhaseForBranch(env.Branch, prevDefault, prev.PhasePerBranch)
		if prevPhase != promoterv1alpha1.CommitPhaseSuccess && phases[env.Branch] == promoterv1alpha1.CommitPhaseSuccess {
			transitionedBranches = append(transitionedBranches, env.Branch)
		}
	}

	phaseItems := make([]promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem, 0, len(phases))
	for b, p := range phases {
		phaseItems = append(phaseItems, promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem{Branch: b, Phase: p})
	}
	sort.Slice(phaseItems, func(i, j int) bool { return phaseItems[i].Branch < phaseItems[j].Branch })

	var lastSuccessfulItems []promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem
	for b, s := range lastSuccessful {
		lastSuccessfulItems = append(lastSuccessfulItems, promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem{Branch: b, LastSuccessfulSha: s})
	}
	sort.Slice(lastSuccessfulItems, func(i, j int) bool { return lastSuccessfulItems[i].Branch < lastSuccessfulItems[j].Branch })

	// Record the outcome before emitting so a failing emit still persists that the request was sent.
	wrcs.Status.Environments = nil
	wrcs.Status.PromotionStrategyContext = &promoterv1alpha1.WebRequestCommitStatusPromotionStrategyContextStatus{
		PhasePerBranch:         phaseItems,
		LastRequestTime:        out.lastRequestTime,
		LastResponseStatusCode: out.lastResponseStatusCode,
		TriggerOutput:          out.triggerOutput,
		ResponseOutput:         out.responseOutput,
		SuccessOutput:          out.successOutput,
		LastSuccessfulShas:     lastSuccessfulItems,
	}

	for _, env := range envs {
		phase := phases[env.Branch]
		emitTD := emitTemplateData(ctx, td, out, string(phase))
		emitTD.Branch = env.Branch
		cs, emitErr := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, env.Branch, shas[env.Branch], phase, emitTD)
		if emitErr != nil {
			return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q (context=promotionstrategy): %w", env.Branch, emitErr)
		}
		commitStatuses = append(commitStatuses, cs)
	}

	return commitStatuses, transitionedBranches, requeue, nil
}
