package utils

import (
	"slices"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// GetEnvironmentByBranch returns the index of the first environment whose branch matches and a pointer to a
// copy of it, or (-1, nil) when no environment matches.
func GetEnvironmentByBranch(promotionStrategy *promoterv1alpha1.PromotionStrategy, branch string) (int, *promoterv1alpha1.Environment) {
	for i, environment := range promotionStrategy.Spec.Environments {
		if environment.Branch == branch {
			env := environment
			return i, &env
		}
	}
	return -1, nil
}

// GetApplicableEnvironments returns the environments that a commit status key applies to. reportOn "active"
// selects the active commit status selectors; any other value selects the proposed ones. A global selector
// with the key applies to every environment.
func GetApplicableEnvironments(ps *promoterv1alpha1.PromotionStrategy, key string, reportOn string) []promoterv1alpha1.Environment {
	active := reportOn == constants.CommitRefActive

	selectorsHaveKey := func(selectors []promoterv1alpha1.CommitStatusSelector) bool {
		return slices.ContainsFunc(selectors, func(s promoterv1alpha1.CommitStatusSelector) bool {
			return s.Key == key
		})
	}

	globalSelectors := ps.Spec.ProposedCommitStatuses
	if active {
		globalSelectors = ps.Spec.ActiveCommitStatuses
	}

	environments := []promoterv1alpha1.Environment{}
	if selectorsHaveKey(globalSelectors) {
		return append(environments, ps.Spec.Environments...)
	}

	for _, env := range ps.Spec.Environments {
		envSelectors := env.ProposedCommitStatuses
		if active {
			envSelectors = env.ActiveCommitStatuses
		}
		if selectorsHaveKey(envSelectors) {
			environments = append(environments, env)
		}
	}
	return environments
}
