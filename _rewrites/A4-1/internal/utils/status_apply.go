package utils

import (
	"encoding/json"
	"fmt"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
)

// jsonInto copies src into dst through a JSON round trip.
func jsonInto(src, dst any) error {
	data, err := json.Marshal(src)
	if err != nil {
		return fmt.Errorf("marshal status: %w", err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("unmarshal into apply configuration: %w", err)
	}
	return nil
}

// buildStatusApplyConfiguration builds the status apply configuration for obj. With conditionsOnly the
// status contains only status.conditions; otherwise it mirrors obj.Status in full.
//
//nolint:gocyclo,cyclop,funlen // one case per kind
func buildStatusApplyConfiguration(obj PromoterResource, conditionsOnly bool) (any, error) {
	name := obj.GetName()
	namespace := obj.GetNamespace()

	switch o := obj.(type) {
	case *promoterv1alpha1.ChangeTransferPolicy:
		s := acv1alpha1.ChangeTransferPolicyStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicy(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.PromotionStrategy:
		s := acv1alpha1.PromotionStrategyStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.PromotionStrategy(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.ChangeTransferPolicyHistory:
		s := acv1alpha1.ChangeTransferPolicyHistoryStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicyHistory(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.CommitStatus:
		s := acv1alpha1.CommitStatusStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.CommitStatus(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.WebRequestCommitStatus:
		s := acv1alpha1.WebRequestCommitStatusStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.WebRequestCommitStatus(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.TimedCommitStatus:
		s := acv1alpha1.TimedCommitStatusStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.TimedCommitStatus(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.DependentsSuccessfulCommitStatus:
		s := acv1alpha1.DependentsSuccessfulCommitStatusStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.DependentsSuccessfulCommitStatus(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.GitCommitStatus:
		s := acv1alpha1.GitCommitStatusStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.GitCommitStatus(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.ArgoCDCommitStatus:
		s := acv1alpha1.ArgoCDCommitStatusStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.ArgoCDCommitStatus(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.PullRequest:
		s := acv1alpha1.PullRequestStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.PullRequest(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.GitRepository:
		s := acv1alpha1.GitRepositoryStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.GitRepository(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.ScmProvider:
		s := acv1alpha1.ScmProviderStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.ScmProvider(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.ClusterScmProvider:
		s := acv1alpha1.ScmProviderStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.ClusterScmProvider(name).WithStatus(s), nil
	case *promoterv1alpha1.ScheduledCommitStatus:
		s := acv1alpha1.ScheduledCommitStatusStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.ScheduledCommitStatus(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.ControllerConfiguration:
		s := acv1alpha1.ControllerConfigurationStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.ControllerConfiguration(name, namespace).WithStatus(s), nil
	case *promoterv1alpha1.RestoreActiveCommit:
		s := acv1alpha1.RestoreActiveCommitStatus()
		if conditionsOnly {
			s.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := jsonInto(o.Status, s); err != nil {
			return nil, err
		}
		return acv1alpha1.RestoreActiveCommit(name, namespace).WithStatus(s), nil
	default:
		return nil, fmt.Errorf("unsupported object type for status SSA: %T", obj)
	}
}
