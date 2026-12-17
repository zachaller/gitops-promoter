package utils

import (
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// GetEnvironmentByBranch returns the index of the first environment whose branch matches and a pointer to a
// copy of it, or (-1, nil) when there is none.
func GetEnvironmentByBranch(promotionStrategy promoterv1alpha1.PromotionStrategy, branch string) (int, *promoterv1alpha1.Environment) {
	for i, env := range promotionStrategy.Spec.Environments {
		if env.Branch == branch {
			envCopy := env
			return i, &envCopy
		}
	}
	return -1, nil
}

// GetApplicableEnvironments returns the environments of ps that a commit status gate keyed by key applies to.
// reportOn "active" uses the active commit status selectors; any other value uses the proposed ones. If a
// global selector matches key, every environment is returned. The result is never nil.
func GetApplicableEnvironments(ps *promoterv1alpha1.PromotionStrategy, key string, reportOn string) []promoterv1alpha1.Environment {
	result := []promoterv1alpha1.Environment{}
	if ps == nil {
		return result
	}

	active := reportOn == constants.CommitRefActive
	globalSelectors := ps.Spec.ProposedCommitStatuses
	if active {
		globalSelectors = ps.Spec.ActiveCommitStatuses
	}

	if selectorsContainKey(globalSelectors, key) {
		return append(result, ps.Spec.Environments...)
	}

	for _, env := range ps.Spec.Environments {
		envSelectors := env.ProposedCommitStatuses
		if active {
			envSelectors = env.ActiveCommitStatuses
		}
		if selectorsContainKey(envSelectors, key) {
			result = append(result, env)
		}
	}
	return result
}

func selectorsContainKey(selectors []promoterv1alpha1.CommitStatusSelector, key string) bool {
	for _, s := range selectors {
		if s.Key == key {
			return true
		}
	}
	return false
}
