package gitea

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"code.gitea.io/sdk/gitea"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	k8sV1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CommitStatus implements scms.CommitStatusProvider for Gitea.
type CommitStatus struct {
	giteaClient *gitea.Client
	k8sClient   k8sClient.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewGiteaCommitStatusProvider creates a Gitea commit status provider.
func NewGiteaCommitStatusProvider(k8sClient k8sClient.Client, scmProvider promoterv1alpha1.GenericScmProvider, secret k8sV1.Secret) (*CommitStatus, error) {
	client, err := GetClient(domainOf(scmProvider), secret)
	if err != nil {
		return nil, err
	}
	return &CommitStatus{giteaClient: client, k8sClient: k8sClient}, nil
}

// Set creates a commit status on Gitea.
func (cs CommitStatus) Set(ctx context.Context, csObj *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, k8sClient.ObjectKey{Namespace: csObj.Namespace, Name: csObj.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to get repo: %w", err)
	}

	state, err := commitPhaseToGiteaStatusState(csObj.Spec.Phase)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	status, resp, err := cs.giteaClient.CreateStatus(repo.Spec.Gitea.Owner, repo.Spec.Gitea.Name, csObj.Spec.Sha, gitea.CreateStatusOption{
		State:       state,
		TargetURL:   csObj.Spec.Url,
		Description: csObj.Spec.Description,
		Context:     csObj.Spec.Name,
	})
	if resp != nil && resp.Response != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to set commit status: %w", err)
	}
	logger.V(4).Info("created gitea commit status", "sha", csObj.Spec.Sha, "state", state)

	if status != nil {
		csObj.Status.Id = strconv.FormatInt(status.ID, 16)
	}
	csObj.Status.Phase = csObj.Spec.Phase
	csObj.Status.Sha = csObj.Spec.Sha
	return csObj, nil
}

// commitPhaseToGiteaStatusState maps a CommitStatus phase to a Gitea commit status state.
func commitPhaseToGiteaStatusState(commitPhase promoterv1alpha1.CommitStatusPhase) (gitea.StatusState, error) {
	switch commitPhase {
	case promoterv1alpha1.CommitPhaseFailure:
		return gitea.StatusFailure, nil
	case promoterv1alpha1.CommitPhasePending:
		return gitea.StatusPending, nil
	case promoterv1alpha1.CommitPhaseSuccess:
		return gitea.StatusSuccess, nil
	default:
		return "", fmt.Errorf("cannot map promoter commit phase '%s' to a gitea commit status", commitPhase)
	}
}
