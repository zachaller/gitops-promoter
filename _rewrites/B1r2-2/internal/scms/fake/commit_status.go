package fake

import (
	"context"
	"errors"

	v1 "k8s.io/api/core/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// CommitStatus is a fake implementation of scms.CommitStatusProvider. It holds no state.
type CommitStatus struct{}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewFakeCommitStatusProvider returns a fake commit status provider. It never fails.
func NewFakeCommitStatusProvider(secret v1.Secret) (*CommitStatus, error) {
	return &CommitStatus{}, nil
}

// Set validates the commit status and copies the phase and SHA from the spec into the status.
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
