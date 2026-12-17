package utils

import (
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// GetEnvironmentByBranch returns the index of, and a pointer to a copy of, the first environment of the
// PromotionStrategy whose branch matches, or (-1, nil) when there is none.
func GetEnvironmentByBranch(promotionStrategy *promoterv1alpha1.PromotionStrategy, branch string) (int, *promoterv1alpha1.Environment) {
	for i, environment := range promotionStrategy.Spec.Environments {
		if environment.Branch == branch {
			env := environment
			return i, &env
		}
	}
	return -1, nil
}

// GetApplicableEnvironments returns the environments to which the commit status key applies. reportOn "active"
// selects the active commit status selectors; any other value selects the proposed ones. A key found in the
// global selectors applies to every environment. The result is never nil.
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
	if containsSelectorKey(global, key) {
		return append(result, ps.Spec.Environments...)
	}
	for _, env := range ps.Spec.Environments {
		if containsSelectorKey(selectorsFor(env), key) {
			result = append(result, env)
		}
	}
	return result
}

// containsSelectorKey reports whether any selector has the given key.
func containsSelectorKey(selectors []promoterv1alpha1.CommitStatusSelector, key string) bool {
	for _, s := range selectors {
		if s.Key == key {
			return true
		}
	}
	return false
}
