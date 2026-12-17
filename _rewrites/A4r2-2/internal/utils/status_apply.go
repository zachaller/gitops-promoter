package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
)

const (
	// readyConditionType is the Ready condition type as a string.
	readyConditionType = string(promoterConditions.Ready)
	// reconciliationSuccessMessage is the Ready message of a successful reconciliation.
	reconciliationSuccessMessage = "Reconciliation successful"
	// fallbackFieldOwnerSuffix is appended to the field owner for the conditions-only fallback apply.
	fallbackFieldOwnerSuffix = "-fallback"
	// reconcilingEventAction is the action of Ready transition events.
	reconcilingEventAction = "Reconciling"
)

// PromoterResource is implemented by every promoter CR reconciled through HandleReconciliationResult.
type PromoterResource interface {
	client.Object
	GetConditions() *[]metav1.Condition
	SetObservedGeneration(generation int64)
	SetStatusInstanceID(*string)
}

// RemoveReadyCondition removes the Ready condition from obj and returns a copy of it, or nil when absent.
func RemoveReadyCondition(obj PromoterResource) *metav1.Condition {
	conditions := obj.GetConditions()
	if conditions == nil {
		return nil
	}
	existing := meta.FindStatusCondition(*conditions, readyConditionType)
	if existing == nil {
		return nil
	}
	removed := existing.DeepCopy()
	meta.RemoveStatusCondition(conditions, readyConditionType)
	return removed
}

// HandleReconciliationResult is deferred by every Reconcile. It recovers panics, computes the Ready condition,
// writes the status with Server-Side Apply (falling back to a conditions-only apply) and emits an event when the
// Ready condition transitions.
func HandleReconciliationResult(
	ctx context.Context,
	startTime time.Time,
	obj PromoterResource,
	c client.Client,
	recorder events.EventRecorder,
	fieldOwner string,
	result *reconcile.Result,
	err *error,
	previousReady **metav1.Condition,
) {
	// recover() must be called directly by the deferred function to stop a panic.
	if r := recover(); r != nil {
		panicErr := fmt.Errorf("panic in reconciliation: %v", r)
		if err != nil {
			*err = panicErr
		} else {
			err = &panicErr
		}
		if result != nil {
			*result = reconcile.Result{}
		}
	}
	if err == nil {
		var noErr error
		err = &noErr
	}

	logger := log.FromContext(ctx)
	defer func() {
		logger.V(4).Info("Reconciliation finished", "duration", time.Since(startTime), "error", *err)
	}()

	if obj.GetName() == "" && obj.GetNamespace() == "" {
		// The reconciled object was not found; nothing to write.
		return
	}

	generation := obj.GetGeneration()
	conditions := obj.GetConditions()

	var readyCondition metav1.Condition
	if existing := meta.FindStatusCondition(*conditions, readyConditionType); existing != nil {
		readyCondition = *existing.DeepCopy()
	} else {
		readyCondition = metav1.Condition{
			Type:               readyConditionType,
			Status:             metav1.ConditionTrue,
			Reason:             string(promoterConditions.ReconciliationSuccess),
			Message:            reconciliationSuccessMessage,
			ObservedGeneration: generation,
			LastTransitionTime: metav1.Now(),
		}
	}
	if *err != nil {
		readyCondition = metav1.Condition{
			Type:               readyConditionType,
			Status:             metav1.ConditionFalse,
			Reason:             string(promoterConditions.ReconciliationError),
			Message:            "Reconciliation failed: " + (*err).Error(),
			ObservedGeneration: generation,
		}
	}
	readyCondition = preserveLastTransitionTime(readyCondition, dereferencePreviousReady(previousReady))
	setReadyCondition(obj, readyCondition)

	obj.SetStatusInstanceID(settings.ControllerInstanceID())
	obj.SetObservedGeneration(generation)

	statusConfig, buildErr := buildStatusApplyConfiguration(obj, false)
	if buildErr != nil {
		if *err == nil {
			*err = fmt.Errorf("failed to build status apply configuration: %w", buildErr)
		} else {
			*err = fmt.Errorf("failed to build status apply configuration with error %q: %w", (*err).Error(), buildErr)
		}
		clearResult(result)
		return
	}

	var persisted *metav1.Condition
	patchErr := c.Status().Patch(ctx, obj, ApplyPatch{ApplyConfig: statusConfig}, client.FieldOwner(fieldOwner), client.ForceOwnership)
	switch {
	case patchErr == nil:
		persisted = &readyCondition
	case k8serrors.IsNotFound(patchErr):
		logger.V(4).Info("Object not found while applying status; skipping")
		return
	default:
		logger.Error(patchErr, "failed to apply status; falling back to applying only the Ready condition")
		fallbackCondition, ok := applyReadyConditionOnly(ctx, obj, c, fieldOwner, err, previousReady, patchErr, generation)
		if !ok {
			clearResult(result)
			return
		}
		persisted = &fallbackCondition
		clearResult(result)
	}

	if persisted == nil || k8serrors.IsConflict(*err) {
		return
	}
	previous := dereferencePreviousReady(previousReady)
	if previous != nil && previous.Status == persisted.Status && previous.Reason == persisted.Reason {
		return
	}
	eventType := "Normal"
	if persisted.Status == metav1.ConditionFalse {
		eventType = "Warning"
	}
	recorder.Eventf(obj, nil, eventType, persisted.Reason, reconcilingEventAction, persisted.Message)
}

// applyReadyConditionOnly is the conditions-only fallback of HandleReconciliationResult. It returns the persisted
// fallback Ready condition and true when the fallback apply succeeded. It sets *err in every case it handles,
// except when the object no longer exists.
func applyReadyConditionOnly(
	ctx context.Context,
	obj PromoterResource,
	c client.Client,
	fieldOwner string,
	err *error,
	previousReady **metav1.Condition,
	patchErr error,
	generation int64,
) (metav1.Condition, bool) {
	fallbackOwner := fieldOwner + fallbackFieldOwnerSuffix
	originalErr := *err

	fallbackCondition := metav1.Condition{
		Type:               readyConditionType,
		Status:             metav1.ConditionFalse,
		Reason:             string(promoterConditions.ReconciliationError),
		ObservedGeneration: generation,
	}
	if originalErr != nil {
		fallbackCondition.Message = "Reconciliation failed: " + originalErr.Error()
	} else {
		fallbackCondition.Message = "Reconciliation succeeded but failed to apply status: " + patchErr.Error()
	}
	fallbackCondition = preserveLastTransitionTime(fallbackCondition, dereferencePreviousReady(previousReady))
	setReadyCondition(obj, fallbackCondition)

	conditionsConfig, buildErr := buildStatusApplyConfiguration(obj, true)
	if buildErr != nil {
		if originalErr == nil {
			*err = fmt.Errorf("failed to apply status (%w), and building conditions-only apply configuration also failed: %w", patchErr, buildErr)
		} else {
			*err = fmt.Errorf("failed to apply status with error condition regarding error %q (%w), and building conditions-only apply configuration also failed: %w", originalErr.Error(), patchErr, buildErr)
		}
		return metav1.Condition{}, false
	}

	objCopy, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		objCopy = obj
	}
	fallbackErr := c.Status().Patch(ctx, objCopy, ApplyPatch{ApplyConfig: conditionsConfig}, client.FieldOwner(fallbackOwner), client.ForceOwnership)
	if fallbackErr != nil {
		if k8serrors.IsNotFound(fallbackErr) {
			return metav1.Condition{}, false
		}
		if originalErr == nil {
			*err = fmt.Errorf("failed to apply status (original error: %w), and applying only the Ready condition also failed: %w", patchErr, fallbackErr)
		} else {
			*err = fmt.Errorf("failed to apply status with error condition regarding error %q (original status apply error: %w), and applying only the Ready condition also failed: %w", originalErr.Error(), patchErr, fallbackErr)
		}
		return metav1.Condition{}, false
	}

	if originalErr == nil {
		*err = fmt.Errorf("failed to apply full status (but applying only the Ready condition succeeded): %w", patchErr)
	} else {
		*err = fmt.Errorf("failed to apply status with error condition regarding error %q (but applying only the Ready condition succeeded): %w", originalErr.Error(), patchErr)
	}
	return fallbackCondition, true
}

// dereferencePreviousReady returns *previousReady, or nil when the pointer is nil.
func dereferencePreviousReady(previousReady **metav1.Condition) *metav1.Condition {
	if previousReady == nil {
		return nil
	}
	return *previousReady
}

// preserveLastTransitionTime returns a copy of cond that keeps prev's lastTransitionTime when the status did not change.
func preserveLastTransitionTime(cond metav1.Condition, prev *metav1.Condition) metav1.Condition {
	out := *cond.DeepCopy()
	if prev != nil && prev.Status == out.Status && !prev.LastTransitionTime.IsZero() {
		out.LastTransitionTime = prev.LastTransitionTime
	}
	return out
}

// setReadyCondition replaces obj's Ready condition with cond, exactly as given (a zero lastTransitionTime
// becomes the current time).
func setReadyCondition(obj PromoterResource, cond metav1.Condition) {
	conditions := obj.GetConditions()
	meta.RemoveStatusCondition(conditions, readyConditionType)
	meta.SetStatusCondition(conditions, cond)
}

// clearResult resets the reconcile result when present.
func clearResult(result *reconcile.Result) {
	if result != nil {
		*result = reconcile.Result{}
	}
}

// InheritNotReadyConditionFromObjects copies the first not-ready child (sorted by name) into the parent's Ready
// condition. The parent is left unchanged when every child is Ready and up to date.
func InheritNotReadyConditionFromObjects[T PromoterResource](parent PromoterResource, notReadyReason promoterConditions.CommonReason, childObjs ...T) {
	children := slices.Clone(childObjs)
	slices.SortFunc(children, func(a, b T) int {
		return strings.Compare(a.GetName(), b.GetName())
	})

	for _, child := range children {
		kind := child.GetObjectKind().GroupVersionKind().Kind
		var childConditions []metav1.Condition
		if conds := child.GetConditions(); conds != nil {
			childConditions = *conds
		}
		childReady := meta.FindStatusCondition(childConditions, readyConditionType)

		var status metav1.ConditionStatus
		var message string
		switch {
		case childReady == nil:
			status = metav1.ConditionUnknown
			message = fmt.Sprintf("%s %q Ready condition is missing", kind, child.GetName())
		case childReady.ObservedGeneration != child.GetGeneration():
			status = metav1.ConditionUnknown
			message = fmt.Sprintf("%s %q Ready condition is not up to date", kind, child.GetName())
		case childReady.Status != metav1.ConditionTrue:
			status = childReady.Status
			message = fmt.Sprintf("%s %q is not Ready because %q: %s", kind, child.GetName(), childReady.Reason, childReady.Message)
		default:
			continue
		}

		meta.SetStatusCondition(parent.GetConditions(), metav1.Condition{
			Type:               readyConditionType,
			Status:             status,
			Reason:             string(notReadyReason),
			Message:            message,
			ObservedGeneration: parent.GetGeneration(),
			LastTransitionTime: metav1.Now(),
		})
		return
	}
}

// buildStatusApplyConfiguration returns the status apply configuration for obj. When conditionsOnly is true the
// status contains only the conditions; otherwise it mirrors the whole status.
func buildStatusApplyConfiguration(obj client.Object, conditionsOnly bool) (any, error) {
	switch o := obj.(type) {
	case *promoterv1alpha1.ChangeTransferPolicy:
		st := acv1alpha1.ChangeTransferPolicyStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicy(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.PromotionStrategy:
		st := acv1alpha1.PromotionStrategyStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.PromotionStrategy(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.ChangeTransferPolicyHistory:
		st := acv1alpha1.ChangeTransferPolicyHistoryStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.ChangeTransferPolicyHistory(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.CommitStatus:
		st := acv1alpha1.CommitStatusStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.CommitStatus(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.WebRequestCommitStatus:
		st := acv1alpha1.WebRequestCommitStatusStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.WebRequestCommitStatus(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.TimedCommitStatus:
		st := acv1alpha1.TimedCommitStatusStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.TimedCommitStatus(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.DependentsSuccessfulCommitStatus:
		st := acv1alpha1.DependentsSuccessfulCommitStatusStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.DependentsSuccessfulCommitStatus(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.GitCommitStatus:
		st := acv1alpha1.GitCommitStatusStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.GitCommitStatus(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.ArgoCDCommitStatus:
		st := acv1alpha1.ArgoCDCommitStatusStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.ArgoCDCommitStatus(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.PullRequest:
		st := acv1alpha1.PullRequestStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.PullRequest(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.GitRepository:
		st := acv1alpha1.GitRepositoryStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.GitRepository(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.ScmProvider:
		st := acv1alpha1.ScmProviderStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.ScmProvider(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.ClusterScmProvider:
		st := acv1alpha1.ScmProviderStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.ClusterScmProvider(o.Name).WithStatus(st), nil
	case *promoterv1alpha1.ScheduledCommitStatus:
		st := acv1alpha1.ScheduledCommitStatusStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.ScheduledCommitStatus(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.ControllerConfiguration:
		st := acv1alpha1.ControllerConfigurationStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.ControllerConfiguration(o.Name, o.Namespace).WithStatus(st), nil
	case *promoterv1alpha1.RestoreActiveCommit:
		st := acv1alpha1.RestoreActiveCommitStatus()
		if err := fillStatus(st, o.Status, conditionsOnly, func() { st.WithConditions(ConditionsToApply(o.Status.Conditions)...) }); err != nil {
			return nil, err
		}
		return acv1alpha1.RestoreActiveCommit(o.Name, o.Namespace).WithStatus(st), nil
	default:
		return nil, fmt.Errorf("unsupported object type for status SSA: %T", obj)
	}
}

// fillStatus fills statusConfig either with the conditions only (via setConditions) or with the whole status,
// round-tripped through JSON.
func fillStatus(statusConfig any, status any, conditionsOnly bool, setConditions func()) error {
	if conditionsOnly {
		setConditions()
		return nil
	}
	data, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("marshal status: %w", err)
	}
	if err := json.Unmarshal(data, statusConfig); err != nil {
		return fmt.Errorf("unmarshal into apply configuration: %w", err)
	}
	return nil
}
