package utils

import (
	"context"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// UpsertCommitStatusParams holds the parameters for UpsertCommitStatus.
type UpsertCommitStatusParams struct {
	Parent      client.Object
	PublishTo   *[]promoterv1alpha1.CommitStatusPublishTo
	RepoRefName string
	Branch      string
	Sha         string
	Key         string
	Description string
	Phase       promoterv1alpha1.CommitStatusPhase
	FieldOwner  string
}

// CommitStatusResourceName returns the name of the CommitStatus a gate parent owns for an environment branch.
func CommitStatusResourceName(ctx context.Context, parent client.Object, branch string) string {
	_ = ctx
	return KubeSafeUniqueName(parent.GetName() + "-" + branch + "-" + gateKebabStem(parent))
}

// UpsertCommitStatus creates or updates, via Server-Side Apply, the CommitStatus a gate parent owns for a branch.
func UpsertCommitStatus(ctx context.Context, c client.Client, p UpsertCommitStatusParams) (*promoterv1alpha1.CommitStatus, error) {
	name := CommitStatusResourceName(ctx, p.Parent, p.Branch)
	namespace := p.Parent.GetNamespace()

	spec := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(p.RepoRefName)).
		WithName(p.Key + "/" + p.Branch).
		WithDescription(p.Description).
		WithPhase(p.Phase).
		WithSha(p.Sha)
	if p.PublishTo != nil {
		publishTo := append([]promoterv1alpha1.CommitStatusPublishTo{}, (*p.PublishTo)...)
		spec = spec.WithPublishTo(publishTo)
	}

	applyConfig := acv1alpha1.CommitStatus(name, namespace).
		WithLabels(CommitStatusStandardLabels(p.Parent, p.Branch, p.Key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind(gateKind(p.Parent)).
			WithName(p.Parent.GetName()).
			WithUID(p.Parent.GetUID()).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	cs := &promoterv1alpha1.CommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}
	if err := c.Patch(ctx, cs, ApplyPatch{ApplyConfig: applyConfig}, client.FieldOwner(p.FieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus: %w", err)
	}
	return cs, nil
}

// CleanupOrphanedCommitStatuses deletes the CommitStatuses controlled by owner (and carrying owner's gate label)
// that are not in validCommitStatuses. c must have ControllerOwnerUIDField indexed for CommitStatus.
func CleanupOrphanedCommitStatuses(ctx context.Context, c client.Client, recorder events.EventRecorder, owner client.Object, validCommitStatuses []*promoterv1alpha1.CommitStatus) error {
	logger := log.FromContext(ctx)

	var list promoterv1alpha1.CommitStatusList
	if err := c.List(ctx, &list,
		client.InNamespace(owner.GetNamespace()),
		client.MatchingFields{ControllerOwnerUIDField: string(owner.GetUID())},
		client.MatchingLabels{CommitStatusGateLabelKeyForParent(owner): KubeSafeLabel(owner.GetName())},
	); err != nil {
		return fmt.Errorf("failed to list CommitStatus resources: %w", err)
	}

	valid := make(map[string]struct{}, len(validCommitStatuses))
	for _, cs := range validCommitStatuses {
		if cs != nil {
			valid[cs.Name] = struct{}{}
		}
	}

	for i := range list.Items {
		cs := &list.Items[i]
		if _, ok := valid[cs.Name]; ok {
			continue
		}
		if !metav1.IsControlledBy(cs, owner) {
			continue
		}

		logger.Info("Deleting orphaned CommitStatus", "commitStatus", cs.Name, "namespace", cs.Namespace)
		if err := c.Delete(ctx, cs); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to delete orphaned CommitStatus %q: %w", cs.Name, err)
		}
		recorder.Eventf(owner, nil, "Normal", constants.OrphanedCommitStatusDeletedReason, "CleaningOrphanedResources", constants.OrphanedCommitStatusDeletedMessage, cs.Name)
	}
	return nil
}

// GateEnvironmentCommitStatusFromCommitStatus mirrors a child CommitStatus into a gate environment status entry.
func GateEnvironmentCommitStatusFromCommitStatus(cs *promoterv1alpha1.CommitStatus) promoterv1alpha1.GateEnvironmentCommitStatus {
	return promoterv1alpha1.GateEnvironmentCommitStatus{
		Phase:       cs.Spec.Phase,
		Description: cs.Spec.Description,
		Url:         cs.Spec.Url,
		ReportedSha: cs.Spec.Sha,
	}
}

// GateEnvironmentCommitStatusDescription returns the description of a gate CommitStatus for a branch.
func GateEnvironmentCommitStatusDescription(branch string, phase promoterv1alpha1.CommitStatusPhase, pendingReason string) string {
	if phase == promoterv1alpha1.CommitPhasePending {
		if pendingReason != "" {
			return pendingReason
		}
		return branch + " - waiting for upstream environments"
	}
	return branch + " - all dependent environments promoted and successful"
}
