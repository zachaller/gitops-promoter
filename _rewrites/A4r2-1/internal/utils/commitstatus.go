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
	// Parent is the gate object that owns the CommitStatus.
	Parent client.Object
	// PublishTo is sent only when non-nil; an empty list is sent as [].
	PublishTo *[]promoterv1alpha1.CommitStatusPublishTo
	// RepoRefName is the GitRepository name.
	RepoRefName string
	// Branch is the environment branch the status is for.
	Branch string
	// Sha is the commit SHA the status is attached to.
	Sha string
	// Key is the commit status key.
	Key string
	// Description is the commit status description.
	Description string
	// Phase is the commit status phase.
	Phase promoterv1alpha1.CommitStatusPhase
	// FieldOwner is the Server-Side Apply field owner.
	FieldOwner string
}

// CommitStatusResourceName returns the name of the CommitStatus a gate parent owns for branch.
func CommitStatusResourceName(ctx context.Context, parent client.Object, branch string) string {
	name := KubeSafeUniqueName(parent.GetName() + "-" + branch + "-" + gateStem(parent))
	log.FromContext(ctx).V(5).Info("Computed CommitStatus resource name", "parent", parent.GetName(), "branch", branch, "name", name)
	return name
}

// UpsertCommitStatus creates or updates, via Server-Side Apply, the CommitStatus a gate parent owns for a branch,
// and returns the object as returned by the API server.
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
		publishTo := *p.PublishTo
		if publishTo == nil {
			publishTo = []promoterv1alpha1.CommitStatusPublishTo{}
		}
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

	cs := &promoterv1alpha1.CommitStatus{}
	cs.Name = name
	cs.Namespace = namespace
	if err := c.Patch(ctx, cs, ApplyPatch{ApplyConfig: applyConfig}, client.FieldOwner(p.FieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus: %w", err)
	}
	return cs, nil
}

// CleanupOrphanedCommitStatuses deletes the CommitStatuses controlled by owner (listed through the
// ControllerOwnerUIDField index and the owner's gate label) that are not in validCommitStatuses.
func CleanupOrphanedCommitStatuses(ctx context.Context, c client.Client, recorder events.EventRecorder, owner client.Object, validCommitStatuses []*promoterv1alpha1.CommitStatus) error {
	logger := log.FromContext(ctx)

	valid := make(map[string]bool, len(validCommitStatuses))
	for _, cs := range validCommitStatuses {
		if cs != nil {
			valid[cs.Name] = true
		}
	}

	var list promoterv1alpha1.CommitStatusList
	if err := c.List(ctx, &list,
		client.InNamespace(owner.GetNamespace()),
		client.MatchingFields{ControllerOwnerUIDField: string(owner.GetUID())},
		client.MatchingLabels{CommitStatusGateLabelKeyForParent(owner): KubeSafeLabel(owner.GetName())},
	); err != nil {
		return fmt.Errorf("failed to list CommitStatus resources: %w", err)
	}

	for i := range list.Items {
		cs := &list.Items[i]
		if valid[cs.Name] {
			continue
		}
		if !metav1.IsControlledBy(cs, owner) {
			continue
		}

		logger.Info("Deleting orphaned CommitStatus", "commitStatus", cs.Name, "owner", owner.GetName(), "namespace", owner.GetNamespace())
		if err := c.Delete(ctx, cs); err != nil {
			if k8serrors.IsNotFound(err) {
				logger.V(4).Info("Orphaned CommitStatus already deleted", "commitStatus", cs.Name)
				continue
			}
			return fmt.Errorf("failed to delete orphaned CommitStatus %q: %w", cs.Name, err)
		}

		if recorder != nil {
			recorder.Eventf(owner, nil, "Normal", constants.OrphanedCommitStatusDeletedReason, "CleaningOrphanedResources", constants.OrphanedCommitStatusDeletedMessage, cs.Name)
		}
	}

	return nil
}

// GateEnvironmentCommitStatusFromCommitStatus mirrors a child CommitStatus's report fields for gate status.
func GateEnvironmentCommitStatusFromCommitStatus(cs *promoterv1alpha1.CommitStatus) promoterv1alpha1.GateEnvironmentCommitStatus {
	return promoterv1alpha1.GateEnvironmentCommitStatus{
		Phase:       cs.Spec.Phase,
		Description: cs.Spec.Description,
		Url:         cs.Spec.Url,
		ReportedSha: cs.Spec.Sha,
	}
}

// GateEnvironmentCommitStatusDescription returns the description of a DependentsSuccessful-style gate status.
func GateEnvironmentCommitStatusDescription(branch string, phase promoterv1alpha1.CommitStatusPhase, pendingReason string) string {
	if phase == promoterv1alpha1.CommitPhasePending {
		if pendingReason != "" {
			return pendingReason
		}
		return branch + " - waiting for upstream environments"
	}
	return branch + " - all dependent environments promoted and successful"
}
