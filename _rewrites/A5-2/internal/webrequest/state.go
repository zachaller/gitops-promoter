package webrequest

import (
	"context"
	"encoding/json"
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// previousState is the state persisted by the previous reconcile for one branch (environments context)
// or for the shared request (promotionstrategy context).
type previousState struct {
	Phase                  string
	PhasePerBranch         map[string]promoterv1alpha1.CommitStatusPhase
	LastRequestTime        *metav1.Time
	LastResponseStatusCode *int
	TriggerOutputJSON      *apiextensionsv1.JSON
	ResponseOutputJSON     *apiextensionsv1.JSON
	SuccessOutputJSON      *apiextensionsv1.JSON
	LastSuccessfulSha      string
	TriggerOutput          map[string]any
	ResponseOutput         map[string]any
	SuccessOutput          map[string]any
}

// decodeOutputs unmarshals the persisted JSON outputs into maps; failures are logged and leave the map nil.
func (p *previousState) decodeOutputs(ctx context.Context) {
	p.TriggerOutput = decodeOutput(ctx, "triggerOutput", p.TriggerOutputJSON)
	p.ResponseOutput = decodeOutput(ctx, "responseOutput", p.ResponseOutputJSON)
	p.SuccessOutput = decodeOutput(ctx, "successOutput", p.SuccessOutputJSON)
}

// decodeOutput unmarshals raw into a map; nil/empty input or an unmarshal error yields nil.
func decodeOutput(ctx context.Context, name string, raw *apiextensionsv1.JSON) map[string]any {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw.Raw, &m); err != nil {
		log.FromContext(ctx).Info("failed to unmarshal persisted output; ignoring it", "output", name, "error", err.Error())
		return nil
	}
	return m
}

// encodeOutput JSON-marshals m into an apiextensions JSON value; nil m yields nil.
func encodeOutput(m map[string]any) (*apiextensionsv1.JSON, error) {
	if m == nil {
		return nil, nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal output: %w", err)
	}
	return &apiextensionsv1.JSON{Raw: raw}, nil
}

// previousStateFromEnvironment builds the previous state from an environments-context status entry.
func previousStateFromEnvironment(ctx context.Context, env *promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus) previousState {
	if env == nil {
		return previousState{}
	}
	p := previousState{
		Phase:                  string(env.Phase),
		LastRequestTime:        env.LastRequestTime,
		LastResponseStatusCode: env.LastResponseStatusCode,
		TriggerOutputJSON:      env.TriggerOutput,
		ResponseOutputJSON:     env.ResponseOutput,
		SuccessOutputJSON:      env.SuccessOutput,
		LastSuccessfulSha:      env.LastSuccessfulSha,
	}
	p.decodeOutputs(ctx)
	return p
}

// previousStateFromPromotionStrategyContext builds the previous state from the promotionstrategy-context status.
func previousStateFromPromotionStrategyContext(ctx context.Context, psc *promoterv1alpha1.WebRequestCommitStatusPromotionStrategyContextStatus) previousState {
	if psc == nil {
		return previousState{}
	}
	perBranch := make(map[string]promoterv1alpha1.CommitStatusPhase, len(psc.PhasePerBranch))
	for _, item := range psc.PhasePerBranch {
		perBranch[item.Branch] = item.Phase
	}
	p := previousState{
		Phase:                  aggregatePhase(perBranch),
		PhasePerBranch:         perBranch,
		LastRequestTime:        psc.LastRequestTime,
		LastResponseStatusCode: psc.LastResponseStatusCode,
		TriggerOutputJSON:      psc.TriggerOutput,
		ResponseOutputJSON:     psc.ResponseOutput,
		SuccessOutputJSON:      psc.SuccessOutput,
	}
	p.decodeOutputs(ctx)
	return p
}

// parseEnvironmentsPhaseObject parses a { phase } object returned by success.when in environments context.
func parseEnvironmentsPhaseObject(obj map[string]any) (promoterv1alpha1.CommitStatusPhase, error) {
	for _, k := range []string{"defaultPhase", "environments"} {
		if _, ok := obj[k]; ok {
			return promoterv1alpha1.CommitPhasePending, fmt.Errorf("validation expression object must be { phase } in environments context, got key %q, which is only supported with mode.context: promotionstrategy", k)
		}
	}
	s, err := stringField(obj, "phase")
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, err
	}
	return parsePhaseString(s, promoterv1alpha1.CommitPhasePending)
}

// parsePromotionStrategyPhaseObject parses a { defaultPhase?, environments? } object returned by
// success.when in promotionstrategy context.
func parsePromotionStrategyPhaseObject(obj map[string]any) (promoterv1alpha1.CommitStatusPhase, map[string]promoterv1alpha1.CommitStatusPhase, error) {
	defStr, err := stringField(obj, "defaultPhase")
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression defaultPhase: %w", err)
	}
	defaultPhase, err := parsePhaseString(defStr, promoterv1alpha1.CommitPhasePending)
	if err != nil {
		return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression defaultPhase: %w", err)
	}

	rawEnvs, ok := obj["environments"]
	if !ok || rawEnvs == nil {
		return defaultPhase, nil, nil
	}
	envs, ok := rawEnvs.([]any)
	if !ok {
		return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression environments must be an array, got %T", rawEnvs)
	}
	if len(envs) == 0 {
		return defaultPhase, nil, nil
	}

	perBranch := make(map[string]promoterv1alpha1.CommitStatusPhase, len(envs))
	for i, rawItem := range envs {
		item, ok := rawItem.(map[string]any)
		if !ok {
			return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression environments[%d] must be object with branch and phase, got %T", i, rawItem)
		}
		branch, err := stringField(item, "branch")
		if err != nil {
			return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression environments[%d]: %w", i, err)
		}
		if branch == "" {
			return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression environments[%d]: branch is required", i)
		}
		phaseStr, err := stringField(item, "phase")
		if err != nil {
			return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression environments[%d]: %w", i, err)
		}
		phase, err := parsePhaseString(phaseStr, defaultPhase)
		if err != nil {
			return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression environments[%d]: %w", i, err)
		}
		if _, dup := perBranch[branch]; dup {
			return promoterv1alpha1.CommitPhasePending, nil, fmt.Errorf("validation expression environments[%d]: duplicate branch %q", i, branch)
		}
		perBranch[branch] = phase
	}
	return defaultPhase, perBranch, nil
}

// stringField reads key from obj as a string; a missing or nil key reads as "".
func stringField(obj map[string]any, key string) (string, error) {
	v, ok := obj[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("field %q must be a string, got %T", key, v)
	}
	return s, nil
}

// parsePhaseString maps s to a CommitStatusPhase; "" yields def.
func parsePhaseString(s string, def promoterv1alpha1.CommitStatusPhase) (promoterv1alpha1.CommitStatusPhase, error) {
	switch s {
	case "":
		return def, nil
	case string(promoterv1alpha1.CommitPhaseSuccess):
		return promoterv1alpha1.CommitPhaseSuccess, nil
	case string(promoterv1alpha1.CommitPhasePending):
		return promoterv1alpha1.CommitPhasePending, nil
	case string(promoterv1alpha1.CommitPhaseFailure):
		return promoterv1alpha1.CommitPhaseFailure, nil
	default:
		return def, fmt.Errorf("unrecognized phase %q, must be one of: success, pending, failure", s)
	}
}

// aggregatePhase summarizes per-branch phases: failure wins, all success is success, otherwise pending.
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

// getPhasesByBranch resolves the phase of every environment branch.
func getPhasesByBranch(envs []promoterv1alpha1.Environment, defaultPhase promoterv1alpha1.CommitStatusPhase, phasePerBranch map[string]promoterv1alpha1.CommitStatusPhase) map[string]promoterv1alpha1.CommitStatusPhase {
	out := make(map[string]promoterv1alpha1.CommitStatusPhase, len(envs))
	for _, env := range envs {
		out[env.Branch] = resolvePhaseForBranch(env.Branch, defaultPhase, phasePerBranch)
	}
	return out
}
