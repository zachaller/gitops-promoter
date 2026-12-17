package simulate

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
)

// simulatedCommitEmitter implements webrequest.CommitStatusEmitter via renderCommitStatus (B6).
type simulatedCommitEmitter struct{}

// EmitCommitStatus renders the CommitStatus locally instead of upserting it.
func (simulatedCommitEmitter) EmitCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	return renderCommitStatus(ctx, wrcs, repositoryRefName, branch, sha, phase, td)
}

// renderCommitStatus builds the CommitStatus the controller would upsert (B6).
func renderCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	cs := &promoterv1alpha1.CommitStatus{
		TypeMeta: metav1.TypeMeta{
			APIVersion: promoterv1alpha1.GroupVersion.String(),
			Kind:       "CommitStatus",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      utils.CommitStatusResourceName(ctx, wrcs, branch),
			Namespace: wrcs.Namespace,
			Labels:    utils.CommitStatusStandardLabels(wrcs, branch, wrcs.Spec.Key),
		},
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: repositoryRefName},
			Name:                wrcs.Spec.Key + "/" + branch,
			Sha:                 sha,
			Phase:               phase,
		},
	}
	if wrcs.Spec.PublishTo != nil {
		publishTo := append([]promoterv1alpha1.CommitStatusPublishTo(nil), (*wrcs.Spec.PublishTo)...)
		cs.Spec.PublishTo = &publishTo
	}

	if wrcs.Spec.DescriptionTemplate != "" {
		description, err := utils.RenderStringTemplate(wrcs.Spec.DescriptionTemplate, td)
		if err != nil {
			return nil, fmt.Errorf("failed to render description template: %w", err)
		}
		cs.Spec.Description = description
	}

	if wrcs.Spec.UrlTemplate != "" {
		renderedURL, err := utils.RenderStringTemplate(wrcs.Spec.UrlTemplate, td)
		if err != nil {
			return nil, fmt.Errorf("failed to render URL template: %w", err)
		}
		cs.Spec.Url = renderedURL
	}

	return cs, nil
}
