package utils

import (
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// GetApplicableEnvironments returns the environments of ps to which the commit status key applies, for the
// given reportOn ("active" selects active commit statuses; anything else selects proposed ones). A key in the
// global selectors applies to every environment.
func GetApplicableEnvironments(ps *promoterv1alpha1.PromotionStrategy, key string, reportOn string) []promoterv1alpha1.Environment {
	active := reportOn == constants.CommitRefActive

	selectorsFor := func(env promoterv1alpha1.Environment) []promoterv1alpha1.CommitStatusSelector {
		if active {
			return env.ActiveCommitStatuses
		}
		return env.ProposedCommitStatuses
	}

	global := ps.Spec.ProposedCommitStatuses
	if active {
		global = ps.Spec.ActiveCommitStatuses
	}

	result := []promoterv1alpha1.Environment{}
	if containsKey(global, key) {
		return append(result, ps.Spec.Environments...)
	}
	for _, env := range ps.Spec.Environments {
		if containsKey(selectorsFor(env), key) {
			result = append(result, env)
		}
	}
	return result
}

func containsKey(selectors []promoterv1alpha1.CommitStatusSelector, key string) bool {
	for _, selector := range selectors {
		if selector.Key == key {
			return true
		}
	}
	return false
}
