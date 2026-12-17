package utils

import (
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ApplyPatch adapts an apply configuration to client.Patch for Server-Side Apply.
type ApplyPatch struct {
	// ApplyConfig is the apply configuration object (e.g. *acv1alpha1.ChangeTransferPolicyApplyConfiguration).
	ApplyConfig any
}

var _ client.Patch = ApplyPatch{}

// Type returns types.ApplyPatchType.
func (p ApplyPatch) Type() types.PatchType {
	return types.ApplyPatchType
}

// Data returns the JSON encoding of the apply configuration.
func (p ApplyPatch) Data(_ client.Object) ([]byte, error) {
	data, err := json.Marshal(p.ApplyConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal apply configuration: %w", err)
	}
	return data, nil
}

// ConditionsToApply converts conditions to condition apply configurations. Empty input yields nil.
func ConditionsToApply(conds []metav1.Condition) []*acmetav1.ConditionApplyConfiguration {
	if len(conds) == 0 {
		return nil
	}
	out := make([]*acmetav1.ConditionApplyConfiguration, 0, len(conds))
	for _, c := range conds {
		ac := acmetav1.Condition().
			WithType(c.Type).
			WithStatus(c.Status).
			WithObservedGeneration(c.ObservedGeneration).
			WithReason(c.Reason).
			WithMessage(c.Message)
		if !c.LastTransitionTime.IsZero() {
			ac = ac.WithLastTransitionTime(c.LastTransitionTime)
		}
		out = append(out, ac)
	}
	return out
}
