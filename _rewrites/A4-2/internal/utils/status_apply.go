package utils

import (
	"encoding/json"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
)

// buildStatusApplyConfiguration returns a Server-Side Apply configuration for obj's status. When
// conditionsOnly is true, the status contains only the conditions; otherwise the whole status is copied.
func buildStatusApplyConfiguration(obj client.Object, conditionsOnly bool) (any, error) {
	switch o := obj.(type) {
	case *promoterv1alpha1.ChangeTransferPolicy:
		status := acv1alpha1.ChangeTransferPolicyStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicy(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.PromotionStrategy:
		status := acv1alpha1.PromotionStrategyStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.PromotionStrategy(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ChangeTransferPolicyHistory:
		status := acv1alpha1.ChangeTransferPolicyHistoryStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicyHistory(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.CommitStatus:
		status := acv1alpha1.CommitStatusStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.CommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.WebRequestCommitStatus:
		status := acv1alpha1.WebRequestCommitStatusStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.WebRequestCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.TimedCommitStatus:
		status := acv1alpha1.TimedCommitStatusStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.TimedCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.DependentsSuccessfulCommitStatus:
		status := acv1alpha1.DependentsSuccessfulCommitStatusStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.DependentsSuccessfulCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.GitCommitStatus:
		status := acv1alpha1.GitCommitStatusStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.GitCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ArgoCDCommitStatus:
		status := acv1alpha1.ArgoCDCommitStatusStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.ArgoCDCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.PullRequest:
		status := acv1alpha1.PullRequestStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.PullRequest(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.GitRepository:
		status := acv1alpha1.GitRepositoryStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.GitRepository(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ScmProvider:
		status := acv1alpha1.ScmProviderStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.ScmProvider(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ClusterScmProvider:
		status := acv1alpha1.ScmProviderStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.ClusterScmProvider(o.Name).WithStatus(status), nil
	case *promoterv1alpha1.ScheduledCommitStatus:
		status := acv1alpha1.ScheduledCommitStatusStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.ScheduledCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ControllerConfiguration:
		status := acv1alpha1.ControllerConfigurationStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.ControllerConfiguration(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.RestoreActiveCommit:
		status := acv1alpha1.RestoreActiveCommitStatus()
		if conditionsOnly {
			status.WithConditions(ConditionsToApply(o.Status.Conditions)...)
		} else if err := fillStatusApplyConfiguration(o.Status, status); err != nil {
			return nil, err
		}
		return acv1alpha1.RestoreActiveCommit(o.Name, o.Namespace).WithStatus(status), nil
	default:
		return nil, fmt.Errorf("unsupported object type for status SSA: %T", obj)
	}
}

// fillStatusApplyConfiguration copies status into the apply configuration target through JSON.
func fillStatusApplyConfiguration(status any, target any) error {
	data, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("marshal status: %w", err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("unmarshal into apply configuration: %w", err)
	}
	return nil
}
