package fake

import (
	"context"
	"errors"

	v1 "k8s.io/api/core/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// CommitStatus implements scms.CommitStatusProvider; it has no state.
type CommitStatus struct{}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewFakeCommitStatusProvider returns a fake commit status provider. It never fails.
func NewFakeCommitStatusProvider(secret v1.Secret) (*CommitStatus, error) {
	return &CommitStatus{}, nil
}

// Set records the requested phase and SHA on the commit status' status and returns the same object.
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
