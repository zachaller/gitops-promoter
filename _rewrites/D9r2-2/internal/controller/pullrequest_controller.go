/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	prlabels "github.com/argoproj-labs/gitops-promoter/internal/labels"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/azuredevops"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_cloud"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_datacenter"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/fake"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/forgejo"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitea"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/github"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitlab"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// PREnqueueFunc enqueues a PullRequest reconcile request without modifying the object.
// The ChangeTransferPolicy controller receives it as its EnqueuePR field.
type PREnqueueFunc func(namespace, name string)

// PullRequestReconciler reconciles a PullRequest object.
type PullRequestReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// enqueueFunc is created by SetupWithManager and returned by GetEnqueueFunc.
	enqueueFunc PREnqueueFunc
}

// GetEnqueueFunc returns the enqueue function created by SetupWithManager (nil before it ran).
func (r *PullRequestReconciler) GetEnqueueFunc() PREnqueueFunc {
	return r.enqueueFunc
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch;delete;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch

// Reconcile syncs PullRequest state with SCM state.
func (r *PullRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling PullRequest")
	startTime := time.Now()

	var pr promoterv1alpha1.PullRequest
	// The deferred handler applies the status via Server-Side Apply. Never write status here.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &pr, r.Client, r.Recorder, constants.PullRequestControllerFieldOwner, &result, &err, &previousReady)

	if err := r.Get(ctx, req.NamespacedName, &pr); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.V(4).Info("PullRequest not found", "namespace", req.Namespace, "name", req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PullRequest: %w", err)
	}

	previousReady = utils.RemoveReadyCondition(&pr)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	if pullRequestIsTerminating(&pr) {
		return r.reconcileTerminating(ctx, &pr)
	}

	// Non-terminating lane.
	if err := r.ensureFinalizer(ctx, &pr); err != nil {
		return ctrl.Result{}, err
	}
	// The Update response may carry a stale persisted Ready condition; drop it again while keeping
	// the originally captured previousReady.
	_ = utils.RemoveReadyCondition(&pr)

	if pullRequestStatusIsTerminal(&pr) {
		logger.Info("PullRequest is terminal, deleting it", "specState", pr.Spec.State, "statusState", pr.Status.State)
		if err := r.Delete(ctx, &pr); err != nil && !k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to delete PullRequest: %w", err)
		}
		return ctrl.Result{}, nil
	}

	if shouldSkipSCMSync(&pr) {
		logger.V(4).Info("PullRequest is in sync with the SCM, skipping SCM calls")
		return r.periodicRequeueResult(ctx)
	}

	provider, err := r.getPullRequestProvider(ctx, pr)
	if err != nil {
		return ctrl.Result{}, err
	}

	found, err := provider.FindOpen(ctx, pr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to check for open PR: %w", err)
	}

	if !found.Found {
		if pr.Status.ID == "" {
			if err := r.createPullRequest(ctx, provider, &pr, previousReady); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to create pull request: %w", err)
			}
			return r.periodicRequeueResult(ctx)
		}

		logger.Info("Pull request no longer open on the SCM", "id", pr.Status.ID)
		r.Recorder.Eventf(&pr, nil, "Warning", constants.PullRequestExternallyMergedOrClosedReason, "SyncingPullRequestState",
			constants.PullRequestExternallyMergedOrClosedMessage, pr.Name, pr.Status.ID)
		pr.Status.State = promoterv1alpha1.PullRequestMergedOrClosed
		return r.periodicRequeueResult(ctx)
	}

	pr.Status.ID = found.ID
	pr.Status.State = promoterv1alpha1.PullRequestOpen
	pr.Status.PRCreationTime = metav1.NewTime(found.CreationTime)
	if found.LabelsReported {
		pr.Status.AppliedLabels = prlabels.ObservedManaged(pr.Spec.Labels, pr.Status.AppliedLabels, found.SCMLabels)
	}
	url, err := pullRequestURL(ctx, provider, pr)
	if err != nil {
		return ctrl.Result{}, err
	}
	pr.Status.Url = url

	if pr.Spec.State == promoterv1alpha1.PullRequestMerged {
		if err := r.mergePullRequest(ctx, provider, &pr, previousReady); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to merge pull request: %w", err)
		}
		return r.periodicRequeueResult(ctx)
	}

	if !pullRequestSCMRelevantSpecSynced(&pr) {
		if err := r.updatePullRequest(ctx, provider, &pr); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update pull request: %w", err)
		}
	}

	if !prlabels.SetsEqual(pr.Spec.Labels, pr.Status.AppliedLabels) {
		if err := r.syncPullRequestLabels(ctx, provider, &pr); err != nil {
			return ctrl.Result{}, err
		}
	}

	return r.periodicRequeueResult(ctx)
}

// reconcileTerminating handles a PullRequest whose deletion timestamp is set.
func (r *PullRequestReconciler) reconcileTerminating(ctx context.Context, pr *promoterv1alpha1.PullRequest) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(pr, promoterv1alpha1.PullRequestFinalizer) {
		// Released: another controller's finalizer keeps the object around; nothing to do.
		return ctrl.Result{}, nil
	}

	if pullRequestStatusIsFinalized(pr) {
		releaseErr := r.releaseFinalizer(ctx, pr)
		// The Update response may have restored a stale persisted Ready condition.
		_ = utils.RemoveReadyCondition(pr)
		return ctrl.Result{}, releaseErr
	}

	provider, err := r.getPullRequestProvider(ctx, *pr)
	if err != nil {
		return ctrl.Result{}, err
	}

	details, err := provider.Get(ctx, *pr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get pull request: %w", err)
	}

	if !details.Found {
		logger.Info("Pull request not found on the SCM during deletion", "id", pr.Status.ID)
		pr.Status.State = promoterv1alpha1.PullRequestUnknown
		return ctrl.Result{}, nil
	}

	switch details.State {
	case promoterv1alpha1.PullRequestClosed:
		if pr.Status.State == promoterv1alpha1.PullRequestMerged {
			return ctrl.Result{}, fmt.Errorf("pull request %q was merged, but the SCM reports it closed", pr.Status.ID)
		}
		pr.Status.State = promoterv1alpha1.PullRequestClosed
		return ctrl.Result{}, nil
	case promoterv1alpha1.PullRequestOpen:
		if pr.Status.State == promoterv1alpha1.PullRequestMerged {
			return ctrl.Result{}, fmt.Errorf("pull request %q was merged, but the SCM still reports it open, waiting for the SCM to complete the merge", pr.Status.ID)
		}
		if pr.Status.State == promoterv1alpha1.PullRequestMergedOrClosed {
			return ctrl.Result{}, fmt.Errorf("pull request %q is open on the SCM, but the open pull request lookup did not find it; "+
				"refusing to close it, since that would start a create/close loop. "+
				"This is a bug in the SCM provider or the promoter: please report it. "+
				"To clear it, close the pull request on the SCM", pr.Status.ID)
		}
		if err := r.closePullRequest(ctx, provider, pr); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to close pull request: %w", err)
		}
		return ctrl.Result{}, nil
	case promoterv1alpha1.PullRequestMerged:
		pr.Status.State = promoterv1alpha1.PullRequestMerged
		pr.Status.MergedTargetSha = details.MergedTargetSHA
		if details.MergedTargetSHA == "" {
			return ctrl.Result{}, fmt.Errorf("merged pull request %q missing mergedTargetSha after Get", pr.Status.ID)
		}
		return ctrl.Result{}, nil
	default:
		return ctrl.Result{}, fmt.Errorf("terminating Get returned unexpected pull request state %q for id %q", details.State, pr.Status.ID)
	}
}

// ensureFinalizer adds the promoter finalizer with a single Update when it is absent.
func (r *PullRequestReconciler) ensureFinalizer(ctx context.Context, pr *promoterv1alpha1.PullRequest) error {
	if controllerutil.ContainsFinalizer(pr, promoterv1alpha1.PullRequestFinalizer) {
		return nil
	}
	controllerutil.AddFinalizer(pr, promoterv1alpha1.PullRequestFinalizer)
	if err := r.Update(ctx, pr); err != nil {
		return fmt.Errorf("failed to add finalizer: %w", err)
	}
	return nil
}

// releaseFinalizer removes PullRequestFinalizer with one Update (no-op when absent).
// It never touches the PullRequest status.
func (r *PullRequestReconciler) releaseFinalizer(ctx context.Context, pr *promoterv1alpha1.PullRequest) error {
	if !controllerutil.ContainsFinalizer(pr, promoterv1alpha1.PullRequestFinalizer) {
		return nil
	}
	controllerutil.RemoveFinalizer(pr, promoterv1alpha1.PullRequestFinalizer)
	if err := r.Update(ctx, pr); err != nil {
		return fmt.Errorf("failed to remove finalizer: %w", err)
	}
	log.FromContext(ctx).Info("Released PullRequest finalizer", "statusState", pr.Status.State)
	return nil
}

// createPullRequest opens the pull request on the SCM and records the outcome in pr.Status.
// Provider errors are returned unwrapped; the caller adds the single wrap.
func (r *PullRequestReconciler) createPullRequest(ctx context.Context, provider scms.PullRequestProvider, pr *promoterv1alpha1.PullRequest, previousReady *metav1.Condition) error {
	id, err := provider.Create(ctx, pr.Spec.Title, pr.Spec.SourceBranch, pr.Spec.TargetBranch, pr.Spec.Description, *pr)
	if err != nil {
		if pullRequestWasHealthy(previousReady) {
			r.Recorder.Eventf(pr, nil, "Warning", constants.PullRequestCreateFailedReason, "CreatingPullRequest",
				constants.PullRequestCreateFailedMessage, pr.Name, err)
		}
		return err //nolint:wrapcheck // wrapped once by the caller
	}

	pr.Status.State = promoterv1alpha1.PullRequestOpen
	pr.Status.PRCreationTime = metav1.Now()
	pr.Status.ID = id

	url, err := pullRequestURL(ctx, provider, *pr)
	if err != nil {
		return err
	}
	pr.Status.Url = url
	pr.Status.SCMSyncedSpecDigest = pullRequestImmediatelySyncedSpecDigest(pr)

	log.FromContext(ctx).Info("Created pull request", "id", id, "url", url)
	return nil
}

// mergePullRequest merges the pull request on the SCM and records the outcome in pr.Status.
// Provider errors are returned unwrapped; the caller adds the single wrap.
func (r *PullRequestReconciler) mergePullRequest(ctx context.Context, provider scms.PullRequestProvider, pr *promoterv1alpha1.PullRequest, previousReady *metav1.Condition) error {
	message, err := git.AddTrailerToCommitMessage(ctx, pr.Spec.Commit.Message, constants.TrailerPullRequestMergeTime, time.Now().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("failed to add trailer to commit message: %w", err)
	}
	pr.Spec.Commit.Message = message

	mergeResult, err := provider.Merge(ctx, *pr)
	if err != nil {
		if pullRequestWasHealthy(previousReady) {
			r.Recorder.Eventf(pr, nil, "Warning", constants.PullRequestMergeFailedReason, "MergingPullRequest",
				constants.PullRequestMergeFailedMessage, pr.Name, err)
		}
		return err //nolint:wrapcheck // wrapped once by the caller
	}

	pr.Status.State = promoterv1alpha1.PullRequestMerged
	pr.Status.MergedTargetSha = mergeResult.CommitSHA

	log.FromContext(ctx).Info("Merged pull request", "id", pr.Status.ID, "mergedTargetSha", mergeResult.CommitSHA)
	return nil
}

// updatePullRequest pushes title and description to the SCM.
// Provider errors are returned unwrapped; the caller adds the single wrap.
func (r *PullRequestReconciler) updatePullRequest(ctx context.Context, provider scms.PullRequestProvider, pr *promoterv1alpha1.PullRequest) error {
	if err := provider.Update(ctx, pr.Spec.Title, pr.Spec.Description, *pr); err != nil {
		return err //nolint:wrapcheck // wrapped once by the caller
	}
	pr.Status.SCMSyncedSpecDigest = pullRequestImmediatelySyncedSpecDigest(pr)
	r.Recorder.Eventf(pr, nil, "Normal", constants.PullRequestUpdatedReason, "UpdatingPullRequest", "Pull Request %s updated", pr.Name)
	return nil
}

// closePullRequest closes the pull request on the SCM and records the outcome in pr.Status.
// Provider errors are returned unwrapped; the caller adds the single wrap.
func (r *PullRequestReconciler) closePullRequest(ctx context.Context, provider scms.PullRequestProvider, pr *promoterv1alpha1.PullRequest) error {
	if err := provider.Close(ctx, *pr); err != nil {
		return err //nolint:wrapcheck // wrapped once by the caller
	}
	pr.Status.State = promoterv1alpha1.PullRequestClosed
	r.Recorder.Eventf(pr, nil, "Normal", constants.PullRequestClosedReason, "ClosingPullRequest", constants.PullRequestClosedMessage, pr.Name)
	log.FromContext(ctx).Info("Closed pull request", "id", pr.Status.ID)
	return nil
}

// syncPullRequestLabels makes the managed SCM labels match spec.labels.
func (r *PullRequestReconciler) syncPullRequestLabels(ctx context.Context, provider scms.PullRequestProvider, pr *promoterv1alpha1.PullRequest) error {
	toAdd, toRemove := prlabels.Diff(pr.Spec.Labels, pr.Status.AppliedLabels)
	if len(toRemove) > 0 {
		if err := provider.RemoveLabels(ctx, *pr, toRemove); err != nil {
			return fmt.Errorf("failed to remove pull request labels: %w", err)
		}
	}
	if len(toAdd) > 0 {
		if err := provider.AddLabels(ctx, *pr, toAdd); err != nil {
			return fmt.Errorf("failed to add pull request labels: %w", err)
		}
	}
	pr.Status.AppliedLabels = slices.Clone(pr.Spec.Labels)
	return nil
}

// periodicRequeueResult returns the configured periodic requeue for PullRequests.
func (r *PullRequestReconciler) periodicRequeueResult(ctx context.Context) (ctrl.Result, error) {
	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.PullRequestConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get pull request requeue duration: %w", err)
	}
	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// pullRequestURL fetches the pull request URL from the SCM.
func pullRequestURL(ctx context.Context, prProvider scms.PullRequestProvider, pr promoterv1alpha1.PullRequest) (string, error) {
	url, err := prProvider.GetUrl(ctx, pr)
	if err != nil {
		return "", fmt.Errorf("failed to get pull request URL: %w", err)
	}
	return url, nil
}

// getPullRequestProvider builds the SCM provider for pr.
func (r *PullRequestReconciler) getPullRequestProvider(ctx context.Context, pr promoterv1alpha1.PullRequest) (scms.PullRequestProvider, error) {
	scmProvider, secret, gitRepository, err := utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr, pr.Spec.RepositoryReference, &pr)
	if err != nil {
		if pullRequestIsTerminating(&pr) && k8serrors.IsNotFound(err) {
			return nil, pullRequestDeletionBlockedByMissingDependency(err)
		}
		return nil, fmt.Errorf("failed to get PullRequest provider: %w", err)
	}

	spec := scmProvider.GetSpec()
	switch {
	case spec.GitHub != nil:
		owner := ""
		if gitRepository.Spec.GitHub != nil {
			owner = gitRepository.Spec.GitHub.Owner
		}
		return github.NewGithubPullRequestProvider(ctx, r.Client, scmProvider, *secret, owner) //nolint:wrapcheck // factory errors are returned as-is
	case spec.GitLab != nil:
		return gitlab.NewGitlabPullRequestProvider(r.Client, *secret, spec.GitLab.Domain) //nolint:wrapcheck // factory errors are returned as-is
	case spec.BitbucketCloud != nil:
		return bitbucket_cloud.NewBitbucketCloudPullRequestProvider(r.Client, *secret, spec.BitbucketCloud.Domain) //nolint:wrapcheck // factory errors are returned as-is
	case spec.BitbucketDataCenter != nil:
		return bitbucket_datacenter.NewBitbucketDataCenterPullRequestProvider(r.Client, scmProvider, *secret) //nolint:wrapcheck // factory errors are returned as-is
	case spec.Forgejo != nil:
		return forgejo.NewForgejoPullRequestProvider(r.Client, *secret, spec.Forgejo.Domain) //nolint:wrapcheck // factory errors are returned as-is
	case spec.Gitea != nil:
		return gitea.NewGiteaPullRequestProvider(r.Client, *secret, spec.Gitea.Domain) //nolint:wrapcheck // factory errors are returned as-is
	case spec.AzureDevOps != nil:
		return azuredevops.NewAzdoPullRequestProvider(r.Client, r.SettingsMgr, *secret, scmProvider, spec.AzureDevOps.Organization) //nolint:wrapcheck // factory errors are returned as-is
	case spec.Fake != nil:
		return fake.NewFakePullRequestProvider(r.Client), nil
	default:
		return nil, fmt.Errorf("unsupported SCM provider: %s", scmProvider.GetName())
	}
}

// pullRequestIsTerminating reports whether the deletion timestamp is set.
func pullRequestIsTerminating(pr *promoterv1alpha1.PullRequest) bool {
	return !pr.DeletionTimestamp.IsZero()
}

// pullRequestStatusIsTerminal reports whether the PullRequest no longer needs an open SCM pull request:
// spec.state is closed, or status.state is merged, closed or merged-or-closed.
func pullRequestStatusIsTerminal(pr *promoterv1alpha1.PullRequest) bool {
	if pr.Spec.State == promoterv1alpha1.PullRequestClosed {
		return true
	}
	switch pr.Status.State {
	case promoterv1alpha1.PullRequestMerged, promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestMergedOrClosed:
		return true
	default:
		return false
	}
}

// pullRequestStatusIsFinalized reports whether the status records a final SCM outcome (or no SCM pull
// request at all), so the promoter finalizer may be released. It does not check the deletion timestamp.
func pullRequestStatusIsFinalized(pr *promoterv1alpha1.PullRequest) bool {
	if pr.Status.ID == "" {
		return true
	}
	switch pr.Status.State {
	case promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestUnknown:
		return true
	case promoterv1alpha1.PullRequestMerged:
		return pr.Status.MergedTargetSha != ""
	default:
		return false
	}
}

// pullRequestImmediatelySyncedSpecDigest returns the hex SHA-256 of spec.title + "\x00" + spec.description.
func pullRequestImmediatelySyncedSpecDigest(pr *promoterv1alpha1.PullRequest) string {
	sum := sha256.Sum256([]byte(pr.Spec.Title + "\x00" + pr.Spec.Description))
	return hex.EncodeToString(sum[:])
}

// pullRequestSCMRelevantSpecSynced reports whether the stored SCM-synced digest is set and matches the spec.
func pullRequestSCMRelevantSpecSynced(pr *promoterv1alpha1.PullRequest) bool {
	return pr.Status.SCMSyncedSpecDigest != "" && pr.Status.SCMSyncedSpecDigest == pullRequestImmediatelySyncedSpecDigest(pr)
}

// shouldSkipSCMSync reports whether a reconcile can skip every SCM call: the PR is open and known, the
// generation moved since the last persisted status, and title/description and labels are already synced.
func shouldSkipSCMSync(pr *promoterv1alpha1.PullRequest) bool {
	return pr.Spec.State == promoterv1alpha1.PullRequestOpen &&
		pr.Status.ID != "" &&
		pr.Generation > pr.Status.ObservedGeneration &&
		pullRequestSCMRelevantSpecSynced(pr) &&
		prlabels.SetsEqual(pr.Spec.Labels, pr.Status.AppliedLabels)
}

// pullRequestWasHealthy reports whether the previous Ready condition was absent or True.
func pullRequestWasHealthy(previousReady *metav1.Condition) bool {
	return previousReady == nil || previousReady.Status == metav1.ConditionTrue
}

// pullRequestDeletionBlockedByMissingDependency explains why a terminating PullRequest cannot close its
// SCM pull request when a resource it needs is missing.
func pullRequestDeletionBlockedByMissingDependency(err error) error {
	var statusErr *k8serrors.StatusError
	if errors.As(err, &statusErr) {
		details := statusErr.Status().Details
		if details != nil && details.Kind != "" && details.Name != "" {
			typeRef := details.Kind
			if details.Group != "" {
				typeRef = details.Group + "/" + details.Kind
			}
			return fmt.Errorf("this PullRequest cannot close its SCM pull request because %s %q is missing - "+
				"either restore that resource or remove the %s finalizer from this PullRequest and manually close "+
				"the SCM pull request if it is not already closed", typeRef, details.Name, promoterv1alpha1.PullRequestFinalizer)
		}
	}
	return fmt.Errorf("this PullRequest cannot close its SCM pull request because a required dependency was not found - "+
		"either restore the missing resource or remove the %s finalizer from this PullRequest and manually close "+
		"the SCM pull request if it is not already closed", promoterv1alpha1.PullRequestFinalizer)
}

// pullRequestStatusTransitionPredicate passes Update events that move a PullRequest into Terminating,
// into Terminal, or (while Terminating) into Finalized.
func pullRequestStatusTransitionPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPR, okOld := e.ObjectOld.(*promoterv1alpha1.PullRequest)
			newPR, okNew := e.ObjectNew.(*promoterv1alpha1.PullRequest)
			if !okOld || !okNew {
				return false
			}
			if !pullRequestIsTerminating(oldPR) && pullRequestIsTerminating(newPR) {
				return true
			}
			if !pullRequestStatusIsTerminal(oldPR) && pullRequestStatusIsTerminal(newPR) {
				return true
			}
			if pullRequestIsTerminating(newPR) && !pullRequestStatusIsFinalized(oldPR) && pullRequestStatusIsFinalized(newPR) {
				return true
			}
			return false
		},
	}
}

// pullRequestDeletionFinalizerLengthChangedPredicate passes Update events of a terminating object whose
// finalizer count changed (e.g. another controller released its finalizer).
func pullRequestDeletionFinalizerLengthChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if e.ObjectNew.GetDeletionTimestamp().IsZero() {
				return false
			}
			return len(e.ObjectOld.GetFinalizers()) != len(e.ObjectNew.GetFinalizers())
		},
	}
}

// SetupWithManager registers the controller and creates the enqueue function.
func (r *PullRequestReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The cache is not started yet, so read configuration directly from the API server.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.PullRequestConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get PullRequest rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.PullRequestConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get PullRequest max concurrent reconciles: %w", err)
	}

	enqueueChan := make(chan event.GenericEvent, 1024)
	r.enqueueFunc = func(namespace, name string) {
		pr := &promoterv1alpha1.PullRequest{}
		pr.SetNamespace(namespace)
		pr.SetName(name)

		select {
		case enqueueChan <- event.GenericEvent{Object: pr}:
		default:
			log.FromContext(ctx).Info("PullRequest enqueue channel is full, blocking until space is available",
				"namespace", namespace, "name", name)
			enqueueChan <- event.GenericEvent{Object: pr}
		}
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.PullRequest{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			pullRequestDeletionFinalizerLengthChangedPredicate(),
			pullRequestStatusTransitionPredicate(),
		))).
		WatchesRawSource(source.Channel(enqueueChan, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// trailers is a set of git commit trailers (key -> value).
type trailers map[string]string

// String renders one "<key>: <value>\n" line per entry, keys sorted ascending.
func (t trailers) String() string {
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(t[k])
		b.WriteString("\n")
	}
	return b.String()
}
