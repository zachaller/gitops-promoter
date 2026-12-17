package webrequest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// previousState is the persisted result of the previous reconcile for one branch (environments context)
// or for the whole strategy (promotionstrategy context).
type previousState struct {
	exists                 bool
	phase                  promoterv1alpha1.CommitStatusPhase
	phasePerBranch         map[string]promoterv1alpha1.CommitStatusPhase
	lastRequestTime        *metav1.Time
	lastResponseStatusCode *int
	responseOutputJSON     *apiextensionsv1.JSON
	successOutputJSON      *apiextensionsv1.JSON
	triggerOutput          map[string]any
	responseOutput         map[string]any
	successOutput          map[string]any
	lastSuccessfulSha      string
	lastSuccessfulShas     map[string]string
}

// decodeOutput unmarshals a persisted output into a map; failures are logged and yield nil.
func decodeOutput(ctx context.Context, name string, raw *apiextensionsv1.JSON) map[string]any {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw.Raw, &m); err != nil {
		log.FromContext(ctx).Info("failed to unmarshal persisted output, ignoring it", "output", name, "error", err.Error())
		return nil
	}
	return m
}

// encodeOutput marshals m into an apiextensionsv1.JSON; nil maps yield nil.
func encodeOutput(name string, m map[string]any) (*apiextensionsv1.JSON, error) {
	if m == nil {
		return nil, nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal %s: %w", name, err)
	}
	return &apiextensionsv1.JSON{Raw: raw}, nil
}

// previousStateFromEnvironment builds the previous state from an environments-context status entry.
func previousStateFromEnvironment(ctx context.Context, entry *promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus) previousState {
	if entry == nil {
		return previousState{}
	}
	return previousState{
		exists:                 true,
		phase:                  entry.Phase,
		lastRequestTime:        entry.LastRequestTime.DeepCopy(),
		lastResponseStatusCode: copyIntPtr(entry.LastResponseStatusCode),
		responseOutputJSON:     entry.ResponseOutput.DeepCopy(),
		successOutputJSON:      entry.SuccessOutput.DeepCopy(),
		triggerOutput:          decodeOutput(ctx, "triggerOutput", entry.TriggerOutput),
		responseOutput:         decodeOutput(ctx, "responseOutput", entry.ResponseOutput),
		successOutput:          decodeOutput(ctx, "successOutput", entry.SuccessOutput),
		lastSuccessfulSha:      entry.LastSuccessfulSha,
	}
}

// previousStateFromPromotionStrategyContext builds the previous state from a promotionstrategy-context status.
// The previous phase is the aggregate of the per-branch phases (pending when there is no previous context).
func previousStateFromPromotionStrategyContext(ctx context.Context, psc *promoterv1alpha1.WebRequestCommitStatusPromotionStrategyContextStatus) previousState {
	if psc == nil {
		return previousState{phase: promoterv1alpha1.CommitStatusPhase(aggregatePhase(nil))}
	}
	phasePerBranch := make(map[string]promoterv1alpha1.CommitStatusPhase, len(psc.PhasePerBranch))
	for _, item := range psc.PhasePerBranch {
		phasePerBranch[item.Branch] = item.Phase
	}
	lastSuccessfulShas := make(map[string]string, len(psc.LastSuccessfulShas))
	for _, item := range psc.LastSuccessfulShas {
		lastSuccessfulShas[item.Branch] = item.LastSuccessfulSha
	}
	return previousState{
		exists:                 true,
		phase:                  promoterv1alpha1.CommitStatusPhase(aggregatePhase(phasePerBranch)),
		phasePerBranch:         phasePerBranch,
		lastRequestTime:        psc.LastRequestTime.DeepCopy(),
		lastResponseStatusCode: copyIntPtr(psc.LastResponseStatusCode),
		responseOutputJSON:     psc.ResponseOutput.DeepCopy(),
		successOutputJSON:      psc.SuccessOutput.DeepCopy(),
		triggerOutput:          decodeOutput(ctx, "triggerOutput", psc.TriggerOutput),
		responseOutput:         decodeOutput(ctx, "responseOutput", psc.ResponseOutput),
		successOutput:          decodeOutput(ctx, "successOutput", psc.SuccessOutput),
		lastSuccessfulShas:     lastSuccessfulShas,
	}
}

// copyIntPtr returns a copy of p.
func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// reportedSha returns the SHA the WRCS reports on for env status entry st.
func reportedSha(st *promoterv1alpha1.EnvironmentStatus, reportOn string) string {
	if reportOn == constants.CommitRefActive {
		return st.Active.Hydrated.Sha
	}
	return st.Proposed.Hydrated.Sha
}

// resolveCurrentShas returns the reported SHA for every applicable environment branch.
func resolveCurrentShas(ps *promoterv1alpha1.PromotionStrategy, envs []promoterv1alpha1.Environment, reportOn string) (map[string]string, error) {
	shas := make(map[string]string, len(envs))
	for _, env := range envs {
		idx := slices.IndexFunc(ps.Status.Environments, func(st promoterv1alpha1.EnvironmentStatus) bool {
			return st.Branch == env.Branch
		})
		if idx < 0 {
			return nil, fmt.Errorf("environment %q not found in PromotionStrategy status", env.Branch)
		}
		sha := reportedSha(&ps.Status.Environments[idx], reportOn)
		if sha == "" {
			return nil, fmt.Errorf("no SHA available for environment %q (reportOn: %q)", env.Branch, reportOn)
		}
		shas[env.Branch] = sha
	}
	return shas, nil
}
