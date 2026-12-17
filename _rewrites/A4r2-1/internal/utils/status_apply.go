package utils

import (
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
)

// conditionsSetter is implemented by every generated status apply configuration.
type conditionsSetter[T any] interface {
	WithConditions(values ...*acmetav1.ConditionApplyConfiguration) T
}

// fillStatus fills a status apply configuration either from the whole status (JSON round trip) or, when
// conditionsOnly is set, with the conditions alone.
func fillStatus[T any](statusAC conditionsSetter[T], status any, conditions []metav1.Condition, conditionsOnly bool) error {
	if conditionsOnly {
		statusAC.WithConditions(ConditionsToApply(conditions)...)
		return nil
	}
	data, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("marshal status: %w", err)
	}
	if err := json.Unmarshal(data, statusAC); err != nil {
		return fmt.Errorf("unmarshal into apply configuration: %w", err)
	}
	return nil
}

// buildStatusApplyConfiguration returns the status apply configuration for obj: the full status, or only
// status.conditions when conditionsOnly is set.
func buildStatusApplyConfiguration(obj PromoterResource, conditionsOnly bool) (any, error) {
	switch o := obj.(type) {
	case *promoterv1alpha1.ChangeTransferPolicy:
		status := acv1alpha1.ChangeTransferPolicyStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicy(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.PromotionStrategy:
		status := acv1alpha1.PromotionStrategyStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.PromotionStrategy(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ChangeTransferPolicyHistory:
		status := acv1alpha1.ChangeTransferPolicyHistoryStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicyHistory(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.CommitStatus:
		status := acv1alpha1.CommitStatusStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.CommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.WebRequestCommitStatus:
		status := acv1alpha1.WebRequestCommitStatusStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.WebRequestCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.TimedCommitStatus:
		status := acv1alpha1.TimedCommitStatusStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.TimedCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.DependentsSuccessfulCommitStatus:
		status := acv1alpha1.DependentsSuccessfulCommitStatusStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.DependentsSuccessfulCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.GitCommitStatus:
		status := acv1alpha1.GitCommitStatusStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.GitCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ArgoCDCommitStatus:
		status := acv1alpha1.ArgoCDCommitStatusStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.ArgoCDCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.PullRequest:
		status := acv1alpha1.PullRequestStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.PullRequest(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.GitRepository:
		status := acv1alpha1.GitRepositoryStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.GitRepository(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ScmProvider:
		status := acv1alpha1.ScmProviderStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.ScmProvider(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ScheduledCommitStatus:
		status := acv1alpha1.ScheduledCommitStatusStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.ScheduledCommitStatus(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ControllerConfiguration:
		status := acv1alpha1.ControllerConfigurationStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.ControllerConfiguration(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.RestoreActiveCommit:
		status := acv1alpha1.RestoreActiveCommitStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.RestoreActiveCommit(o.Name, o.Namespace).WithStatus(status), nil
	case *promoterv1alpha1.ClusterScmProvider:
		status := acv1alpha1.ScmProviderStatus()
		if err := fillStatus(status, o.Status, o.Status.Conditions, conditionsOnly); err != nil {
			return nil, err
		}
		return acv1alpha1.ClusterScmProvider(o.Name).WithStatus(status), nil
	default:
		return nil, fmt.Errorf("unsupported object type for status SSA: %T", obj)
	}
}
