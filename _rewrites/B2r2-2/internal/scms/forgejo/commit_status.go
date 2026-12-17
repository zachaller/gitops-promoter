package forgejo

import (
	"context"
	"fmt"
	"strconv"
	"time"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	k8sV1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CommitStatus implements scms.CommitStatusProvider for Forgejo.
type CommitStatus struct {
	foregejoClient *forgejo.Client
	k8sClient      k8sClient.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewForgejoCommitStatusProvider creates a Forgejo commit status provider.
func NewForgejoCommitStatusProvider(k8sClient k8sClient.Client, scmProvider promoterv1alpha1.GenericScmProvider, secret k8sV1.Secret) (*CommitStatus, error) {
	client, err := GetClient(scmProvider.GetSpec().Forgejo.Domain, secret)
	if err != nil {
		return nil, err
	}
	return &CommitStatus{
		foregejoClient: client,
		k8sClient:      k8sClient,
	}, nil
}

// Set creates a commit status on the Forgejo commit csObj.Spec.Sha.
func (cs CommitStatus) Set(ctx context.Context, csObj *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)
	logger.Info("Setting Forgejo commit status")

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, k8sClient.ObjectKey{
		Namespace: csObj.Namespace,
		Name:      csObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get repo: %w", err)
	}

	state, err := commitPhaseToForgejoStatusState(csObj.Spec.Phase)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	status, resp, err := cs.foregejoClient.CreateStatus(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, csObj.Spec.Sha, forgejo.CreateStatusOption{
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
	if status == nil {
		return nil, fmt.Errorf("failed to set commit status: %s", "received nil status from Forgejo API")
	}

	csObj.Status.Id = strconv.FormatInt(status.ID, 10)
	csObj.Status.Phase = csObj.Spec.Phase
	csObj.Status.Sha = csObj.Spec.Sha
	return csObj, nil
}

// commitPhaseToForgejoStatusState maps a promoter commit status phase to a Forgejo commit status state.
func commitPhaseToForgejoStatusState(commitPhase promoterv1alpha1.CommitStatusPhase) (forgejo.StatusState, error) {
	switch commitPhase {
	case promoterv1alpha1.CommitPhaseFailure:
		return forgejo.StatusFailure, nil
	case promoterv1alpha1.CommitPhasePending:
		return forgejo.StatusPending, nil
	case promoterv1alpha1.CommitPhaseSuccess:
		return forgejo.StatusSuccess, nil
	default:
		return "", fmt.Errorf("cannot map promoter commit phase '%s' to a forgejo commit status", commitPhase)
	}
}
