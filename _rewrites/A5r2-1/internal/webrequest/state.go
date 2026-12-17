package webrequest

import (
	"context"
	"encoding/json"
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// previousState is the state persisted by the previous reconcile, for one branch (environments
// context) or for the shared request (promotionstrategy context).
type previousState struct {
	Phase                  promoterv1alpha1.CommitStatusPhase
	PhasePerBranch         map[string]promoterv1alpha1.CommitStatusPhase
	LastRequestTime        *metav1.Time
	LastResponseStatusCode *int
	LastRequestURL         string
	LastRequestMethod      string
	ResponseOutput         *apiextensionsv1.JSON
	SuccessOutput          *apiextensionsv1.JSON
	LastSuccessfulSha      string
	TriggerOutputMap       map[string]any
	ResponseOutputMap      map[string]any
	SuccessOutputMap       map[string]any
}

// lastRequest returns the persisted lastRequest block.
func (p previousState) lastRequest() promoterv1alpha1.WebRequestCommitStatusLastRequest {
	return promoterv1alpha1.WebRequestCommitStatusLastRequest{
		Method:             p.LastRequestMethod,
		URL:                p.LastRequestURL,
		Time:               p.LastRequestTime,
		ResponseStatusCode: p.LastResponseStatusCode,
	}
}

// previousStateFromEnvironment builds the previous state of one environment status entry.
func previousStateFromEnvironment(ctx context.Context, env *promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus) previousState {
	if env == nil {
		return previousState{}
	}
	return previousState{
		Phase:                  env.Phase,
		LastRequestTime:        env.LastRequest.Time,
		LastResponseStatusCode: env.LastRequest.ResponseStatusCode,
		LastRequestURL:         env.LastRequest.URL,
		LastRequestMethod:      env.LastRequest.Method,
		ResponseOutput:         env.ResponseOutput,
		SuccessOutput:          env.SuccessOutput,
		LastSuccessfulSha:      env.LastSuccessfulSha,
		TriggerOutputMap:       unmarshalOutput(ctx, "triggerOutput", env.Branch, env.TriggerOutput),
		ResponseOutputMap:      unmarshalOutput(ctx, "responseOutput", env.Branch, env.ResponseOutput),
		SuccessOutputMap:       unmarshalOutput(ctx, "successOutput", env.Branch, env.SuccessOutput),
	}
}

// previousStateFromPromotionStrategyContext builds the previous state of the shared promotionstrategy context.
func previousStateFromPromotionStrategyContext(ctx context.Context, psc *promoterv1alpha1.WebRequestCommitStatusPromotionStrategyContextStatus) previousState {
	if psc == nil {
		return previousState{}
	}
	var perBranch map[string]promoterv1alpha1.CommitStatusPhase
	if len(psc.PhasePerBranch) > 0 {
		perBranch = make(map[string]promoterv1alpha1.CommitStatusPhase, len(psc.PhasePerBranch))
		for _, item := range psc.PhasePerBranch {
			perBranch[item.Branch] = item.Phase
		}
	}
	return previousState{
		Phase:                  promoterv1alpha1.CommitStatusPhase(aggregatePhase(perBranch)),
		PhasePerBranch:         perBranch,
		LastRequestTime:        psc.LastRequest.Time,
		LastResponseStatusCode: psc.LastRequest.ResponseStatusCode,
		LastRequestURL:         psc.LastRequest.URL,
		LastRequestMethod:      psc.LastRequest.Method,
		ResponseOutput:         psc.ResponseOutput,
		SuccessOutput:          psc.SuccessOutput,
		TriggerOutputMap:       unmarshalOutput(ctx, "triggerOutput", "", psc.TriggerOutput),
		ResponseOutputMap:      unmarshalOutput(ctx, "responseOutput", "", psc.ResponseOutput),
		SuccessOutputMap:       unmarshalOutput(ctx, "successOutput", "", psc.SuccessOutput),
	}
}

// unmarshalOutput decodes a persisted output into a map. Errors are logged and yield nil.
func unmarshalOutput(ctx context.Context, field, branch string, raw *apiextensionsv1.JSON) map[string]any {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw.Raw, &m); err != nil {
		log.FromContext(ctx).Error(err, "failed to unmarshal persisted output", "field", field, "branch", branch)
		return nil
	}
	return m
}

// marshalOutput encodes an output map for status; nil map → nil.
func marshalOutput(m map[string]any) (*apiextensionsv1.JSON, error) {
	if m == nil {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal output: %w", err)
	}
	return &apiextensionsv1.JSON{Raw: b}, nil
}

// outputMap decodes a freshly produced output for template data; nil when absent or not a map.
func outputMap(raw *apiextensionsv1.JSON) map[string]any {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw.Raw, &m); err != nil {
		return nil
	}
	return m
}

// resolveCurrentSHAs returns the reported SHA for each applicable environment branch.
func resolveCurrentSHAs(ps *promoterv1alpha1.PromotionStrategy, envs []promoterv1alpha1.Environment, reportOn string) (map[string]string, error) {
	shas := make(map[string]string, len(envs))
	for _, env := range envs {
		var status *promoterv1alpha1.EnvironmentStatus
		for i := range ps.Status.Environments {
			if ps.Status.Environments[i].Branch == env.Branch {
				status = &ps.Status.Environments[i]
				break
			}
		}
		if status == nil {
			return nil, fmt.Errorf("environment %q not found in PromotionStrategy status", env.Branch)
		}
		sha := status.Proposed.Hydrated.Sha
		if reportOn == constants.CommitRefActive {
			sha = status.Active.Hydrated.Sha
		}
		if sha == "" {
			return nil, fmt.Errorf("no SHA available for environment %q (reportOn: %q)", env.Branch, reportOn)
		}
		shas[env.Branch] = sha
	}
	return shas, nil
}

// applicableEnvironments returns the PromotionStrategy environments this WRCS reports on.
func applicableEnvironments(wrcs *promoterv1alpha1.WebRequestCommitStatus, ps *promoterv1alpha1.PromotionStrategy) []promoterv1alpha1.Environment {
	return utils.GetApplicableEnvironments(ps, wrcs.Spec.Key, wrcs.Spec.ReportOn)
}

// aggregatePhase folds per-branch phases: empty → pending; any failure → failure; all success → success;
// otherwise pending.
func aggregatePhase(phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) string {
	if len(phasePerBranch) == 0 {
		return string(promoterv1alpha1.CommitPhasePending)
	}
	allSuccess := true
	for _, p := range phasePerBranch {
		if p == promoterv1alpha1.CommitPhaseFailure {
			return string(promoterv1alpha1.CommitPhaseFailure)
		}
		if p != promoterv1alpha1.CommitPhaseSuccess {
			allSuccess = false
		}
	}
	if allSuccess {
		return string(promoterv1alpha1.CommitPhaseSuccess)
	}
	return string(promoterv1alpha1.CommitPhasePending)
}

// resolvePhaseForBranch returns phasePerBranch[branch] when present, else defaultPhase.
func resolvePhaseForBranch(branch string, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) promoterv1alpha1.CommitStatusPhase {
	if phasePerBranch != nil {
		if p, ok := phasePerBranch[branch]; ok {
			return p
		}
	}
	return defaultPhase
}

// getPhasesByBranch returns the resolved phase of every environment branch.
func getPhasesByBranch(envs []promoterv1alpha1.Environment, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) map[string]promoterv1alpha1.CommitStatusPhase {
	out := make(map[string]promoterv1alpha1.CommitStatusPhase, len(envs))
	for _, env := range envs {
		out[env.Branch] = resolvePhaseForBranch(env.Branch, defaultPhase, phasePerBranch)
	}
	return out
}
