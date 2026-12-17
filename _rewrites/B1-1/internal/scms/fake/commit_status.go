package fake

import (
	"context"
	"errors"

	v1 "k8s.io/api/core/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// CommitStatus implements the scms.CommitStatusProvider interface for the fake SCM provider. It has no state.
type CommitStatus struct{}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewFakeCommitStatusProvider creates a new fake commit status provider. It never fails.
func NewFakeCommitStatusProvider(secret v1.Secret) (*CommitStatus, error) {
	return &CommitStatus{}, nil
}

// Set validates the commit status and copies its phase and SHA from spec to status. It performs no I/O.
func (cs CommitStatus) Set(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error) {
	if commitStatus.Spec.Sha == "" {
		return nil, errors.New("sha is required")
	}
	if commitStatus.Spec.Phase == "" {
		return nil, errors.New("phase is required")
	}
	commitStatus.Status.Phase = commitStatus.Spec.Phase
	commitStatus.Status.Sha = commitStatus.Spec.Sha
	return commitStatus, nil
}
