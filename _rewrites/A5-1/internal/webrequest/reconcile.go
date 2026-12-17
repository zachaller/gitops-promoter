// Package webrequest implements the reconcile logic of WebRequestCommitStatus: HTTP request decisions
// (polling interval or trigger expression), expression evaluation, request template rendering, phase
// computation and status bookkeeping. HTTP execution and CommitStatus emission are injected, so the same
// logic serves the controller and the webrequest simulator.
package webrequest

import (
	"context"
	"fmt"
	"slices"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// HTTPEXecutor performs the HTTP round-trip (render, auth, transport) for td.
type HTTPEXecutor interface {
	Execute(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) (HTTPResponse, error)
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

// Reconciler runs reconcile logic with injected HTTP execution and CommitStatus emission.
type Reconciler struct {
	httpExec      HTTPEXecutor
	commitEmitter CommitStatusEmitter
}

// NewReconciler returns a Reconciler using httpExec for HTTP requests and commitEmitter for CommitStatuses.
func NewReconciler(httpExec HTTPEXecutor, commitEmitter CommitStatusEmitter) *Reconciler {
	return &Reconciler{httpExec: httpExec, commitEmitter: commitEmitter}
}

// requestOutcome is the result of deciding, optionally sending the request, and evaluating success.when.
type requestOutcome struct {
	phase                  promoterv1alpha1.CommitStatusPhase
	phasePerBranch         map[string]promoterv1alpha1.CommitStatusPhase
	newTriggerData         map[string]any
	lastRequestTime        *metav1.Time
	lastResponseStatusCode *int
	responseOutput         *apiextensionsv1.JSON
	successOutput          *apiextensionsv1.JSON
}

// requeueAfter returns the polling interval, the trigger requeue duration, or 0.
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

// decide determines whether the HTTP request should be sent this reconcile. In trigger mode it also
// returns the new trigger output and sets td.TriggerVariables.
func decide(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, prev previousState) (bool, map[string]any, error) {
	shouldFire := true
	if polling := wrcs.Spec.Mode.Polling; polling != nil && prev.lastRequestTime != nil {
		if time.Since(prev.lastRequestTime.Time) < polling.Interval.Duration {
			shouldFire = false
		}
	}

	var newTriggerData, triggerVariables map[string]any
	if trigger := wrcs.Spec.Mode.Trigger; trigger != nil {
		fire, data, vars, err := defaultExpressionEvaluator.evaluateTriggerWhenBranch(ctx, trigger, *td)
		if err != nil {
			return false, nil, fmt.Errorf("failed to evaluate trigger.when: %w", err)
		}
		shouldFire = fire
		newTriggerData = data
		triggerVariables = vars
	}
	td.TriggerVariables = triggerVariables
	return shouldFire, newTriggerData, nil
}

// run sends the HTTP request when shouldFire (or carries the previous request state forward otherwise),
// then evaluates success.when. td is updated with HTTPRequestVariables, ResponseOutput (trigger response
// output) and SuccessVariables.
func (r *Reconciler) run(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td *TemplateData, prev previousState, shouldFire bool, psContext bool) (requestOutcome, error) {
	ev := defaultExpressionEvaluator
	out := requestOutcome{}

	var resp *HTTPResponse
	phaseErrPrefix := "failed to evaluate success.when expression"
	if shouldFire {
		vars, err := ev.EvaluateHTTPRequestVariables(ctx, wrcs.Spec.HTTPRequest.HTTPRequestVariables, *td)
		if err != nil {
			return out, fmt.Errorf("failed to evaluate httpRequestVariables: %w", err)
		}
		td.HTTPRequestVariables = vars

		response, err := r.httpExec.Execute(ctx, wrcs, *td)
		if err != nil {
			return out, fmt.Errorf("HTTP request execution: %w", err)
		}
		now := metav1.Now()
		out.lastRequestTime = &now
		code := response.StatusCode
		out.lastResponseStatusCode = &code

		if trigger := wrcs.Spec.Mode.Trigger; trigger != nil && trigger.Response != nil {
			data, err := ev.evaluateResponseDataExpression(ctx, trigger.Response.Output.Expression, response)
			if err != nil {
				return out, fmt.Errorf("failed to evaluate response data expression: %w", err)
			}
			out.responseOutput, err = encodeOutput("response output", data)
			if err != nil {
				return out, err
			}
			td.ResponseOutput = data
		}
		resp = &response
		phaseErrPrefix = "failed to evaluate validation expression"
	} else {
		out.lastRequestTime = prev.lastRequestTime
		out.lastResponseStatusCode = prev.lastResponseStatusCode
		out.responseOutput = prev.responseOutputJSON
	}

	env, err := ev.enrichWhenExprEnv(ctx, wrcs.Spec.Success.When, successWhenExprData(*td, resp))
	if err != nil {
		return out, fmt.Errorf("failed to evaluate success.when.variables: %w", err)
	}
	td.SuccessVariables = variablesFromEnv(env)

	if psContext {
		out.phase, out.phasePerBranch, err = ev.evaluateValidationExpressionForPromotionStrategy(ctx, wrcs.Spec.Success.When.Expression, env)
	} else {
		out.phase, err = ev.evaluateValidationExpressionForEnvironments(ctx, wrcs.Spec.Success.When.Expression, env)
	}
	if err != nil {
		return out, fmt.Errorf("%s: %w", phaseErrPrefix, err)
	}

	out.successOutput, err = evaluateSuccessOutput(ctx, wrcs, env)
	if err != nil {
		return out, err
	}
	return out, nil
}

// evaluateSuccessOutput evaluates success.when.output (when configured) and returns it as JSON.
func evaluateSuccessOutput(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, env map[string]any) (*apiextensionsv1.JSON, error) {
	output := wrcs.Spec.Success.When.Output
	if output == nil || output.Expression == "" {
		return nil, nil
	}
	data, err := defaultExpressionEvaluator.evaluateSuccessDataExpression(ctx, output.Expression, env)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate success.when.output expression: %w", err)
	}
	return encodeOutput("success output", data)
}

// successVariablesForSkip evaluates success.when.variables for the skip fast path; errors are logged
// and yield nil.
func successVariablesForSkip(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) map[string]any {
	env, err := defaultExpressionEvaluator.enrichWhenExprEnv(ctx, wrcs.Spec.Success.When, successWhenExprData(td, nil))
	if err != nil {
		log.FromContext(ctx).Info("failed to evaluate success.when.variables on skip path", "error", err.Error())
		return nil
	}
	return variablesFromEnv(env)
}

// emitTemplateData returns td with the outputs produced this reconcile and the new phase.
func emitTemplateData(ctx context.Context, td TemplateData, out requestOutcome, phase promoterv1alpha1.CommitStatusPhase) TemplateData {
	emitted := td
	if out.newTriggerData != nil {
		emitted.TriggerOutput = out.newTriggerData
	}
	if m := decodeOutput(ctx, "responseOutput", out.responseOutput); m != nil {
		emitted.ResponseOutput = m
	}
	if m := decodeOutput(ctx, "successOutput", out.successOutput); m != nil {
		emitted.SuccessOutput = m
	}
	emitted.Phase = string(phase)
	return emitted
}

// isPollingProposed reports whether the skip fast path may apply (polling mode, reportOn proposed).
func isPollingProposed(wrcs *promoterv1alpha1.WebRequestCommitStatus) bool {
	return wrcs.Spec.Mode.Polling != nil && wrcs.Spec.ReportOn == constants.CommitRefProposed
}

// ReconcileWebRequestCommitStatusPromotionStrategy reconciles a WRCS in promotionstrategy context: one
// shared decision/request for all applicable environments, optionally with per-branch phases.
func (r *Reconciler) ReconcileWebRequestCommitStatusPromotionStrategy(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy, namespaceMeta NamespaceMetadata) (commitStatuses []*promoterv1alpha1.CommitStatus, transitionedBranches []string, requeueAfterDuration time.Duration, err error) {
	envs := utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)
	if len(envs) == 0 {
		wrcs.Status.Environments = nil
		wrcs.Status.PromotionStrategyContext = nil
		return nil, nil, 0, nil
	}

	snapshot := wrcs.DeepCopy()
	shas, err := resolveCurrentShas(ps, envs, wrcs.Spec.ReportOn)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to resolve current SHAs (context=promotionstrategy): %w", err)
	}

	previousContext := wrcs.Status.PromotionStrategyContext.DeepCopy()
	prev := previousStateFromPromotionStrategyContext(ctx, previousContext)
	repoRefName := ps.Spec.RepositoryReference.Name
	requeue := requeueAfter(wrcs)

	baseTD := TemplateData{
		NamespaceMetadata:      namespaceMeta,
		PromotionStrategy:      ps,
		WebRequestCommitStatus: snapshot,
		TriggerOutput:          prev.triggerOutput,
		ResponseOutput:         prev.responseOutput,
		SuccessOutput:          prev.successOutput,
		Branch:                 "",
		Phase:                  string(prev.phase),
	}

	// Skip fast path: every applicable branch already succeeded on its current SHA.
	if isPollingProposed(wrcs) && previousContext != nil && len(previousContext.LastSuccessfulShas) > 0 {
		allSucceeded := true
		for _, env := range envs {
			if resolvePhaseForBranch(env.Branch, prev.phase, prev.phasePerBranch) != promoterv1alpha1.CommitPhaseSuccess ||
				prev.lastSuccessfulShas[env.Branch] != shas[env.Branch] {
				allSucceeded = false
				break
			}
		}
		if allSucceeded {
			td := baseTD
			td.Phase = string(promoterv1alpha1.CommitPhaseSuccess)
			td.SuccessVariables = successVariablesForSkip(ctx, wrcs, td)
			statuses := make([]*promoterv1alpha1.CommitStatus, 0, len(envs))
			for _, env := range envs {
				envTD := td
				envTD.Branch = env.Branch
				cs, err := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, env.Branch, shas[env.Branch], promoterv1alpha1.CommitPhaseSuccess, envTD)
				if err != nil {
					return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for skipped environment %q (context=promotionstrategy): %w", env.Branch, err)
				}
				statuses = append(statuses, cs)
			}
			wrcs.Status.Environments = nil
			wrcs.Status.PromotionStrategyContext = previousContext.DeepCopy()
			return statuses, nil, requeue, nil
		}
	}

	td := baseTD
	shouldFire, newTriggerData, err := decide(ctx, wrcs, &td, prev)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("trigger decision (context=promotionstrategy): %w", err)
	}
	out, err := r.run(ctx, wrcs, &td, prev, shouldFire, true)
	if err != nil {
		return nil, nil, 0, err
	}
	out.newTriggerData = newTriggerData

	lastSuccessfulShas := make(map[string]string, len(prev.lastSuccessfulShas)+len(envs))
	for b, sha := range prev.lastSuccessfulShas {
		lastSuccessfulShas[b] = sha
	}
	var transitioned []string
	for _, env := range envs {
		newPhase := resolvePhaseForBranch(env.Branch, out.phase, out.phasePerBranch)
		if newPhase == promoterv1alpha1.CommitPhaseSuccess {
			lastSuccessfulShas[env.Branch] = shas[env.Branch]
		}
		prevPhase := resolvePhaseForBranch(env.Branch, prev.phase, prev.phasePerBranch)
		if prevPhase != promoterv1alpha1.CommitPhaseSuccess && newPhase == promoterv1alpha1.CommitPhaseSuccess {
			transitioned = append(transitioned, env.Branch)
		}
	}

	triggerOutput, err := encodeOutput("trigger output", newTriggerData)
	if err != nil {
		return nil, nil, 0, err
	}

	phases := getPhasesByBranch(envs, out.phase, out.phasePerBranch)
	phasePerBranch := make([]promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem, 0, len(phases))
	for b, p := range phases {
		phasePerBranch = append(phasePerBranch, promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem{Branch: b, Phase: p})
	}
	slices.SortFunc(phasePerBranch, func(a, b promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem) int {
		return compareStrings(a.Branch, b.Branch)
	})

	var lssItems []promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem
	for b, sha := range lastSuccessfulShas {
		lssItems = append(lssItems, promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem{Branch: b, LastSuccessfulSha: sha})
	}
	slices.SortFunc(lssItems, func(a, b promoterv1alpha1.WebRequestCommitStatusLastSuccessfulShaItem) int {
		return compareStrings(a.Branch, b.Branch)
	})

	// Record the outcome before emitting so a failing emit still persists that the request was sent.
	wrcs.Status.Environments = nil
	wrcs.Status.PromotionStrategyContext = &promoterv1alpha1.WebRequestCommitStatusPromotionStrategyContextStatus{
		PhasePerBranch:         phasePerBranch,
		LastRequestTime:        out.lastRequestTime,
		LastResponseStatusCode: out.lastResponseStatusCode,
		TriggerOutput:          triggerOutput,
		ResponseOutput:         out.responseOutput,
		SuccessOutput:          out.successOutput,
		LastSuccessfulShas:     lssItems,
	}

	statuses := make([]*promoterv1alpha1.CommitStatus, 0, len(envs))
	for _, env := range envs {
		phase := phases[env.Branch]
		envTD := emitTemplateData(ctx, td, out, phase)
		envTD.Branch = env.Branch
		cs, err := r.commitEmitter.EmitCommitStatus(ctx, wrcs, repoRefName, env.Branch, shas[env.Branch], phase, envTD)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("failed to upsert CommitStatus for environment %q (context=promotionstrategy): %w", env.Branch, err)
		}
		statuses = append(statuses, cs)
	}
	return statuses, transitioned, requeue, nil
}

// compareStrings orders strings lexicographically.
func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
