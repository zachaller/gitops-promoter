package simulate

import (
	"context"
	"fmt"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
)

// simulatedCommitEmitter implements webrequest.CommitStatusEmitter by rendering CommitStatus objects locally.
type simulatedCommitEmitter struct{}

var _ webrequest.CommitStatusEmitter = simulatedCommitEmitter{}

// EmitCommitStatus renders the CommitStatus the controller would upsert.
func (simulatedCommitEmitter) EmitCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	return renderCommitStatus(ctx, wrcs, repositoryRefName, branch, sha, phase, td)
}

// renderCommitStatus builds the CommitStatus the controller would upsert (without owner references or status).
func renderCommitStatus(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, repositoryRefName, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, td webrequest.TemplateData) (*promoterv1alpha1.CommitStatus, error) {
	cs := &promoterv1alpha1.CommitStatus{}
	cs.APIVersion = promoterv1alpha1.GroupVersion.String()
	cs.Kind = "CommitStatus"
	cs.Name = utils.CommitStatusResourceName(ctx, wrcs, branch)
	cs.Namespace = wrcs.Namespace
	cs.Labels = utils.CommitStatusStandardLabels(wrcs, branch, wrcs.Spec.Key)
	cs.Spec = promoterv1alpha1.CommitStatusSpec{
		RepositoryReference: promoterv1alpha1.ObjectReference{Name: repositoryRefName},
		Name:                wrcs.Spec.Key + "/" + branch,
		Sha:                 sha,
		Phase:               phase,
	}
	if wrcs.Spec.PublishTo != nil {
		publishTo := *wrcs.Spec.PublishTo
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
