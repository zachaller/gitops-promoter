package webrequest

import (
	"context"
	"encoding/json"
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// previousState is what the previous reconcile persisted for one branch (environments context) or for
// the shared request (promotionstrategy context). The zero value means "first reconcile" (B42.1, B51.1).
type previousState struct {
	// Phase is the previous phase (aggregate phase in promotionstrategy context), "" when none.
	Phase string
	// PhasePerBranch is the previous per-branch phase map (promotionstrategy context only).
	PhasePerBranch map[string]promoterv1alpha1.CommitStatusPhase
	// LastRequest is the previous lastRequest block (method, url, time, responseStatusCode).
	LastRequest promoterv1alpha1.WebRequestCommitStatusLastRequest
	// ResponseOutputRaw is the persisted response output, carried forward when no request is sent.
	ResponseOutputRaw *apiextensionsv1.JSON
	// LastSuccessfulSha is the previous last successful SHA (environments context only).
	LastSuccessfulSha string

	TriggerOutput  map[string]any
	ResponseOutput map[string]any
	SuccessOutput  map[string]any
}

// previousStateFromEnvironment builds the previous state from an environments-context status entry (B42).
func previousStateFromEnvironment(ctx context.Context, entry *promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus) previousState {
	if entry == nil {
		return previousState{}
	}
	return previousState{
		Phase:             string(entry.Phase),
		LastRequest:       *entry.LastRequest.DeepCopy(),
		ResponseOutputRaw: entry.ResponseOutput.DeepCopy(),
		LastSuccessfulSha: entry.LastSuccessfulSha,
		TriggerOutput:     decodeOutput(ctx, entry.TriggerOutput, "triggerOutput", entry.Branch),
		ResponseOutput:    decodeOutput(ctx, entry.ResponseOutput, "responseOutput", entry.Branch),
		SuccessOutput:     decodeOutput(ctx, entry.SuccessOutput, "successOutput", entry.Branch),
	}
}

// previousStateFromPromotionStrategyContext builds the previous state from the promotionstrategy-context
// status block (B51, B51.1).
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
		Phase:             aggregatePhase(perBranch),
		PhasePerBranch:    perBranch,
		LastRequest:       *psc.LastRequest.DeepCopy(),
		ResponseOutputRaw: psc.ResponseOutput.DeepCopy(),
		TriggerOutput:     decodeOutput(ctx, psc.TriggerOutput, "triggerOutput", ""),
		ResponseOutput:    decodeOutput(ctx, psc.ResponseOutput, "responseOutput", ""),
		SuccessOutput:     decodeOutput(ctx, psc.SuccessOutput, "successOutput", ""),
	}
}

// decodeOutput unmarshals a persisted output into a map. Errors are logged and yield nil.
func decodeOutput(ctx context.Context, raw *apiextensionsv1.JSON, field, branch string) map[string]any {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw.Raw, &m); err != nil {
		log.FromContext(ctx).Info("Failed to unmarshal persisted output; ignoring it", "field", field, "branch", branch, "error", err.Error())
		return nil
	}
	return m
}

// encodeOutput marshals an output map for status; nil map → nil.
func encodeOutput(m map[string]any) (*apiextensionsv1.JSON, error) {
	if m == nil {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal output: %w", err)
	}
	return &apiextensionsv1.JSON{Raw: b}, nil
}

// decodeNewOutput decodes a freshly computed output for CommitStatus template data (B47).
func decodeNewOutput(raw *apiextensionsv1.JSON) map[string]any {
	if raw == nil || len(raw.Raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw.Raw, &m); err != nil {
		return nil
	}
	return m
}
