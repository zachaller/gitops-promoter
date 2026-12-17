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
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	prlabels "github.com/argoproj-labs/gitops-promoter/internal/labels"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CTPEnqueueFunc enqueues a ChangeTransferPolicy reconcile request without modifying the object.
type CTPEnqueueFunc func(namespace, name string)

// Field-index names on ChangeTransferPolicy. They map a hydrated SHA recorded in status to the policies
// that recorded it, so CommitStatus changes and webhooks can wake the right policies.
const (
	ctpProposedHydratedShaIndex = ".status.proposed.hydrated.sha"
	ctpActiveHydratedShaIndex   = ".status.active.hydrated.sha"
)

// commitStatusShaIndex is the CommitStatus field index registered by the PromotionStrategy controller.
const commitStatusShaIndex = ".spec.sha"

// oursMergeRequeue is how soon a policy is reconciled again after it pushed an ours-merge commit.
const oursMergeRequeue = 100 * time.Millisecond

// ChangeTransferPolicyReconciler reconciles a ChangeTransferPolicy object
type ChangeTransferPolicyReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	// enqueueFunc is set by SetupWithManager.
	enqueueFunc CTPEnqueueFunc

	// EnqueuePR / EnqueueCTPH may be nil.
	EnqueuePR   PREnqueueFunc
	EnqueueCTPH CTPHEnqueueFunc

	// legacyPullRequestNameOnly: when non-nil and it returns true for a policy, the policy names its
	// PullRequest with the legacy (pre-0.52) name only.
	legacyPullRequestNameOnly func(*promoterv1alpha1.ChangeTransferPolicy) bool

	labelEvaluator prlabels.Evaluator
}

// GetEnqueueFunc returns a function that enqueues ChangeTransferPolicy reconcile requests. It is only
// usable after SetupWithManager has been called.
func (r *ChangeTransferPolicyReconciler) GetEnqueueFunc() CTPEnqueueFunc {
	return r.enqueueFunc
}

// eventf records an event on the policy. A reconciler built without a Recorder records nothing.
func (r *ChangeTransferPolicyReconciler) eventf(ctp *promoterv1alpha1.ChangeTransferPolicy, eventtype, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(ctp, nil, eventtype, reason, action, note, args...)
}

// revertGate is the restore state of a policy for one reconcile.
type revertGate struct {
	pendingRevert string // name of a RestoreActiveCommit whose restore is not recorded yet
	blockedDrySha string
	isRestoreTip  bool
	unblocked     bool
}

// TooManyMatchingShaError is returned when more than one CommitStatus matches a key and SHA.
type TooManyMatchingShaError struct {
	commitStatusKey string
	commitStatuses  []promoterv1alpha1.CommitStatus
}

// NewTooManyMatchingShaError returns a *TooManyMatchingShaError.
func NewTooManyMatchingShaError(commitStatusKey string, commitStatuses []promoterv1alpha1.CommitStatus) error {
	return &TooManyMatchingShaError{
		commitStatusKey: commitStatusKey,
		commitStatuses:  commitStatuses,
	}
}

// Error implements error.
func (e *TooManyMatchingShaError) Error() string {
	const shown = 2
	names := make([]string, 0, shown)
	for i, cs := range e.commitStatuses {
		if i >= shown {
			break
		}
		names = append(names, cs.Namespace+"/"+cs.Name)
	}
	msg := fmt.Sprintf("there are too many matching SHAs for the '%s' commit status: %s", e.commitStatusKey, strings.Join(names, ", "))
	if len(e.commitStatuses) > shown {
		msg += fmt.Sprintf(", and %d more...", len(e.commitStatuses)-shown)
	}
	return msg
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch;patch;create
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch;create;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile computes the promotion state of one environment and drives its PullRequest.
func (r *ChangeTransferPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ChangeTransferPolicy")
	startTime := time.Now()

	var ctp promoterv1alpha1.ChangeTransferPolicy
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &ctp, r.Client, r.Recorder, constants.ChangeTransferPolicyControllerFieldOwner, &result, &err, &previousReady)

	if err := r.Get(ctx, req.NamespacedName, &ctp); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ChangeTransferPolicy not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ChangeTransferPolicy: %w", err)
	}

	if deleted, err := r.handleFinalizer(ctx, &ctp); err != nil || deleted {
		return ctrl.Result{}, err
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&ctp)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	// Upsert the history object on every reconcile so a deleted one is recreated.
	if err := r.upsertChangeTransferPolicyHistory(ctx, &ctp); err != nil {
		return ctrl.Result{}, err
	}

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, &ctp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	gitOperations := git.NewEnvironmentOperations(gitRepo, gitAuthProvider, ctp.Namespace+"/"+ctp.Name)

	if err := gitOperations.CloneRepo(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clone repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	if err := gitOperations.SnapshotRemoteRefs(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch); err != nil {
		logger.V(4).Info("failed to snapshot remote refs, falling back to per-ref probes", "error", err)
	}
	if err := gitOperations.FetchNotes(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to fetch git notes: %w", err)
	}

	if err := r.handlePRFinalizerRemoval(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to handle PR finalizer removal: %w", err)
	}

	prev := *ctp.Status.DeepCopy()
	if err := r.calculateStatus(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to calculate ChangeTransferPolicy status: %w", err)
	}
	r.emitPromotionLifecycleEvents(&ctp, &prev)

	if err := r.deleteSupersededRestoreActiveCommits(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to delete superseded RestoreActiveCommits: %w", err)
	}
	if err := r.adoptRestoreTip(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to adopt restore tip as RestoreActiveCommit: %w", err)
	}
	gate, err := r.evaluateRevertGate(ctx, &ctp, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to evaluate revert gate: %w", err)
	}

	merged, err := r.mergeOnConflict(ctx, &ctp, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to git merge for conflict resolution: %w", err)
	}
	if merged {
		// The proposed branch moved; leave the PullRequest alone so it never carries a stale mergeSha.
		return ctrl.Result{RequeueAfter: oursMergeRequeue}, nil
	}

	pr, err := r.createOrUpdatePullRequest(ctx, &ctp, gitOperations, gate)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to set promotion state: %w", err)
	}
	if pr != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, pr)
	}

	mergedPR, err := r.mergePullRequests(ctx, &ctp, gate)
	if mergedPR != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, mergedPR)
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to merge pull requests: %w", err)
	}

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// ---------------------------------------------------------------------------------------------------
// Status computation
// ---------------------------------------------------------------------------------------------------

func (r *ChangeTransferPolicyReconciler) calculateStatus(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	proposedSha, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ProposedBranch, ctp.Status.Proposed.Hydrated.Sha)
	if err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return fmt.Errorf("failed to get SHAs for proposed branch %q: %w (this branch may not exist yet - check if your hydrator is running and has processed this branch)", ctp.Spec.ProposedBranch, err)
		}
		return fmt.Errorf("failed to get SHAs for proposed branch %q: %w", ctp.Spec.ProposedBranch, err)
	}
	activeSha, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ActiveBranch, ctp.Status.Active.Hydrated.Sha)
	if err != nil {
		return fmt.Errorf("failed to get SHAs for active branch %q: %w", ctp.Spec.ActiveBranch, err)
	}
	if err := gitOperations.LoadCommitAndMetadataBlobs(ctx, ctp.Spec.ActivePath, activeSha, proposedSha); err != nil {
		return fmt.Errorf("failed to prefetch commit metadata objects: %w", err)
	}

	if err := setCommitMetadata(ctx, ctp, gitOperations, activeSha, proposedSha); err != nil {
		return fmt.Errorf("failed to set commit metadata: %w", err)
	}

	if err := r.validateProposedDryMetadata(ctp); err != nil {
		return err
	}

	if err := r.setCommitStatusState(ctx, &ctp.Status.Active, ctp.Spec.ActiveCommitStatuses); err != nil {
		if tooMany, ok := errors.AsType[*TooManyMatchingShaError](err); ok && tooMany != nil {
			r.eventf(ctp, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaActiveMessage)
		}
		return fmt.Errorf("failed to set active commit status state: %w", err)
	}
	if err := r.setCommitStatusState(ctx, &ctp.Status.Proposed, ctp.Spec.ProposedCommitStatuses); err != nil {
		if tooMany, ok := errors.AsType[*TooManyMatchingShaError](err); ok && tooMany != nil {
			r.eventf(ctp, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaProposedMessage)
		}
		return fmt.Errorf("failed to set proposed commit status state: %w", err)
	}

	if err := r.setPullRequestState(ctx, ctp); err != nil {
		return fmt.Errorf("failed to set pull request status state: %w", err)
	}
	return nil
}

// setCommitMetadata fills the dry and hydrated metadata of both branches and the proposed hydrator note.
func setCommitMetadata(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, activeSha, proposedSha string) error {
	activeDry, err := gitOperations.GetShaMetadataFromFile(ctx, activeSha, ctp.Spec.ActivePath)
	if err != nil {
		return fmt.Errorf("failed to get active dry metadata for %q: %w", activeSha, err)
	}
	proposedDry, err := gitOperations.GetShaMetadataFromFile(ctx, proposedSha, ctp.Spec.ActivePath)
	if err != nil {
		return fmt.Errorf("failed to get proposed dry metadata for %q: %w", proposedSha, err)
	}
	activeHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, activeSha)
	if err != nil {
		return fmt.Errorf("failed to get active hydrated metadata for %q: %w", activeSha, err)
	}
	activeHydrated.Body = removeKnownTrailers(activeHydrated.Body)
	proposedHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, proposedSha)
	if err != nil {
		return fmt.Errorf("failed to get proposed hydrated metadata for %q: %w", proposedSha, err)
	}

	ctp.Status.Active.Dry = activeDry
	ctp.Status.Proposed.Dry = proposedDry
	ctp.Status.Active.Hydrated = activeHydrated
	ctp.Status.Proposed.Hydrated = proposedHydrated

	note, err := gitOperations.FindMatchingHydratorNote(ctx, proposedSha, proposedDry.Sha, git.MaxHydratorNoteFirstParentWalk)
	if err != nil {
		return fmt.Errorf("failed to read hydrator note for %q: %w", proposedSha, err)
	}
	if note != nil {
		ctp.Status.Proposed.Note = &promoterv1alpha1.HydratorMetadata{DrySha: note.DrySha}
	} else {
		// nil is the cleared state; an empty struct would fail SSA null validation.
		ctp.Status.Proposed.Note = nil
	}
	return nil
}

// validateProposedDryMetadata fails when the proposed branch has its own hydrated commit but no dry SHA
// could be read from hydrator.metadata on it.
func (r *ChangeTransferPolicyReconciler) validateProposedDryMetadata(ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	if ctp.Status.Proposed.Dry.Sha != "" || ctp.Status.Proposed.Hydrated.Sha == ctp.Status.Active.Hydrated.Sha {
		return nil
	}
	metadataPath := "hydrator.metadata"
	if ctp.Spec.ActivePath != "" {
		metadataPath = path.Join(ctp.Spec.ActivePath, "hydrator.metadata")
	}
	proposedHydratedSha := ctp.Status.Proposed.Hydrated.Sha
	msg := fmt.Sprintf("proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit", ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	if ctp.Spec.ActivePath != "" {
		msg += fmt.Sprintf("; ensure the hydrator writes hydrator.metadata under activePath %q", ctp.Spec.ActivePath)
	}
	if ctp.Status.Proposed.Note != nil && ctp.Status.Proposed.Note.DrySha != "" {
		msg += fmt.Sprintf(" (git note reports dry SHA %s, confirming hydration ran)", ctp.Status.Proposed.Note.DrySha)
	}
	r.eventf(ctp, "Warning", constants.MissingProposedHydratorMetadataReason, "EvaluatingPromotion",
		constants.MissingProposedHydratorMetadataMessage, ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	return errors.New(msg)
}

// setCommitStatusState replaces targetCommitBranchState.CommitStatuses with the phases of the
// CommitStatuses selected by commitStatuses on the branch's hydrated SHA.
func (r *ChangeTransferPolicyReconciler) setCommitStatusState(ctx context.Context, targetCommitBranchState *promoterv1alpha1.CommitBranchState, commitStatuses []promoterv1alpha1.CommitStatusSelector) error {
	sha := targetCommitBranchState.Hydrated.Sha
	phases := make([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(commitStatuses))
	var tooManyErr error

	for _, selector := range commitStatuses {
		var csList promoterv1alpha1.CommitStatusList
		if err := r.List(ctx, &csList,
			client.MatchingLabels{promoterv1alpha1.CommitStatusLabel: selector.Key},
			client.MatchingFields{commitStatusShaIndex: sha},
		); err != nil {
			return fmt.Errorf("failed to list CommitStatuses for key %q and SHA %q: %w", selector.Key, sha, err)
		}

		switch len(csList.Items) {
		case 0:
			phases = append(phases, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         selector.Key,
				Phase:       string(promoterv1alpha1.CommitPhasePending),
				Description: "Waiting for status to be reported",
			})
		case 1:
			cs := csList.Items[0]
			phase := string(cs.Spec.Phase)
			if phase == "" {
				phase = string(promoterv1alpha1.CommitPhasePending)
			}
			phases = append(phases, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         selector.Key,
				Phase:       phase,
				Url:         cs.Spec.Url,
				Description: cs.Spec.Description,
			})
		default:
			phases = append(phases, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:   selector.Key,
				Phase: string(promoterv1alpha1.CommitPhasePending),
			})
			if tooManyErr == nil {
				tooManyErr = NewTooManyMatchingShaError(selector.Key, csList.Items)
			}
		}
	}

	targetCommitBranchState.CommitStatuses = phases
	return tooManyErr
}

// setPullRequestState copies the observed state of the policy's PullRequest into status.pullRequest.
func (r *ChangeTransferPolicyReconciler) setPullRequestState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	var prList promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &prList, ctpPullRequestListOptions(ctp)); err != nil {
		return fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %q status update: %w", ctp.Name, err)
	}
	if len(prList.Items) == 0 {
		return nil
	}
	if len(prList.Items) > 1 {
		return tooManyPRsError(&prList)
	}

	pr := &prList.Items[0]
	if pr.Status.ID == "" && pr.Status.State == "" {
		// Not reconciled by the PullRequest controller yet; never store an all-empty struct.
		ctp.Status.PullRequest = nil
	} else {
		if ctp.Status.PullRequest == nil {
			ctp.Status.PullRequest = &promoterv1alpha1.PullRequestCommonStatus{}
		}
		ctp.Status.PullRequest.ID = pr.Status.ID
		ctp.Status.PullRequest.State = pr.Status.State
		ctp.Status.PullRequest.PRCreationTime = pr.Status.PRCreationTime
		ctp.Status.PullRequest.Url = pr.Status.Url
		ctp.Status.PullRequest.MergedTargetSha = pr.Status.MergedTargetSha
	}

	if !pr.DeletionTimestamp.IsZero() &&
		controllerutil.ContainsFinalizer(pr, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) &&
		pullRequestStatusIsFinalized(pr) &&
		r.enqueueFunc != nil {
		// Reconcile again once this status is persisted so the finalizer can be released.
		r.enqueueFunc(ctp.Namespace, ctp.Name)
	}
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Events
// ---------------------------------------------------------------------------------------------------

func (r *ChangeTransferPolicyReconciler) emitPromotionLifecycleEvents(ctp *promoterv1alpha1.ChangeTransferPolicy, prev *promoterv1alpha1.ChangeTransferPolicyStatus) {
	cur := &ctp.Status
	pending := func(s *promoterv1alpha1.ChangeTransferPolicyStatus) bool {
		return s.Proposed.Dry.Sha != "" && s.Proposed.Dry.Sha != s.Active.Dry.Sha
	}
	pendingNow := pending(cur)
	pendingBefore := pending(prev)
	newAttempt := pendingNow && (!pendingBefore || prev.Proposed.Dry.Sha != cur.Proposed.Dry.Sha)

	if newAttempt {
		r.eventf(ctp, "Normal", constants.PromotionStartedReason, "Promoting", constants.PromotionStartedMessage,
			cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, cur.Active.Dry.Sha)
	}

	if pendingNow {
		prevPhases := make(map[string]string, len(prev.Proposed.CommitStatuses))
		for _, cs := range prev.Proposed.CommitStatuses {
			prevPhases[cs.Key] = cs.Phase
		}
		for _, cs := range cur.Proposed.CommitStatuses {
			if cs.Phase == string(promoterv1alpha1.CommitPhaseSuccess) {
				continue
			}
			prevPhase, ok := prevPhases[cs.Key]
			if !newAttempt && ok && prevPhase == cs.Phase {
				continue
			}
			eventType := "Normal"
			if cs.Phase == string(promoterv1alpha1.CommitPhaseFailure) {
				eventType = "Warning"
			}
			r.eventf(ctp, eventType, constants.PromotionBlockedReason, "Promoting", constants.PromotionBlockedMessage,
				cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, cs.Key, cs.Phase)
		}
	}

	if prev.Active.Dry.Sha != "" && cur.Active.Dry.Sha != "" && prev.Active.Dry.Sha != cur.Active.Dry.Sha {
		r.eventf(ctp, "Normal", constants.PromotionCompletedReason, "Promoting", constants.PromotionCompletedMessage,
			ctp.Spec.ActiveBranch, cur.Active.Dry.Sha, prev.Active.Dry.Sha)
	}
}

// ---------------------------------------------------------------------------------------------------
// PullRequest finalizer release and promotion history note
// ---------------------------------------------------------------------------------------------------

func (r *ChangeTransferPolicyReconciler) handlePRFinalizerRemoval(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)

	var prList promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &prList, ctpPullRequestListOptions(ctp)); err != nil {
		return fmt.Errorf("failed to list PullRequests for finalizer check: %w", err)
	}
	if len(prList.Items) == 0 {
		return nil
	}
	if len(prList.Items) > 1 {
		return tooManyPRsError(&prList)
	}

	var livePR promoterv1alpha1.PullRequest
	if err := r.Get(ctx, client.ObjectKeyFromObject(&prList.Items[0]), &livePR); err != nil {
		return fmt.Errorf("failed to get PullRequest for finalizer removal: %w", err)
	}

	if livePR.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
		return nil
	}

	if err := r.ensurePromotionHistoryNote(ctx, ctp, gitOperations, &livePR); err != nil {
		r.eventf(ctp, "Warning", constants.PromotionHistoryNoteFailedReason, "WritingPromotionHistoryNote",
			constants.PromotionHistoryNoteFailedMessage, livePR.Name, err)
		return fmt.Errorf("failed to write promotion history note for PullRequest %q: %w", livePR.Name, err)
	}

	status := ctp.Status.PullRequest
	if status == nil ||
		status.ID != livePR.Status.ID ||
		status.State != livePR.Status.State ||
		status.MergedTargetSha != livePR.Status.MergedTargetSha ||
		!pullRequestStatusIsFinalized(&livePR) {
		logger.V(4).Info("keeping ChangeTransferPolicy finalizer on PullRequest until its final state is recorded", "pullRequest", livePR.Name)
		return nil
	}

	logger.Info("Removing ChangeTransferPolicy finalizer from PullRequest", "pullRequest", livePR.Name)
	if err := r.applyPullRequest(ctx, pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false), &livePR); err != nil {
		return fmt.Errorf("failed to remove CTP finalizer from PullRequest: %w", err)
	}
	return nil
}

// ensurePromotionHistoryNote writes the promotion-history note on the merge commit of a merged PR once.
func (r *ChangeTransferPolicyReconciler) ensurePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	if livePR.Status.State != promoterv1alpha1.PullRequestMerged || livePR.Status.MergedTargetSha == "" {
		return nil
	}
	mergeSha := livePR.Status.MergedTargetSha

	existing, err := gitOperations.GetHistoryNote(ctx, mergeSha)
	if err != nil {
		return fmt.Errorf("failed to check for an existing history note on merge commit %q: %w", mergeSha, err)
	}
	if len(existing) > 0 {
		return nil
	}

	if _, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ActiveBranch, ctp.Status.Active.Hydrated.Sha); err != nil {
		return fmt.Errorf("failed to fetch active branch %q before writing promotion history note: %w", ctp.Spec.ActiveBranch, err)
	}

	if err := r.writePromotionHistoryNote(ctx, ctp, gitOperations, livePR); err != nil {
		return err
	}

	if r.EnqueueCTPH != nil {
		r.EnqueueCTPH(ctp.Namespace, utils.GetChangeTransferPolicyHistoryName(ctp.Name))
	}
	return nil
}

func (r *ChangeTransferPolicyReconciler) writePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	if livePR.Status.State != promoterv1alpha1.PullRequestMerged {
		return nil
	}

	noteTrailers, err := git.ParseTrailersFromMessage(ctx, livePR.Spec.Commit.Message)
	if err != nil {
		return fmt.Errorf("failed to parse trailers from PullRequest commit message: %w", err)
	}
	mergeSha := livePR.Status.MergedTargetSha
	if len(noteTrailers) == 0 || mergeSha == "" {
		return nil
	}

	if len(noteTrailers[constants.TrailerPullRequestMergeTime]) == 0 {
		mergeMeta, err := gitOperations.GetShaMetadataFromGit(ctx, mergeSha)
		if err != nil {
			return fmt.Errorf("failed to get commit time for merge commit %q: %w", mergeSha, err)
		}
		noteTrailers[constants.TrailerPullRequestMergeTime] = []string{mergeMeta.CommitTime.Format(time.RFC3339)}
	}

	mergedDry := ""
	mergedMeta, err := gitOperations.GetShaMetadataFromFile(ctx, mergeSha, ctp.Spec.ActivePath)
	if err != nil {
		if malformed, ok := errors.AsType[*git.MalformedHydratorMetadataError](err); ok && malformed != nil {
			logger.Info("hydrator metadata on merge commit is malformed, keeping the promotion snapshot", "mergeSha", mergeSha, "error", err)
		} else {
			return fmt.Errorf("failed to read dry sha from merge commit %q: %w", mergeSha, err)
		}
	} else {
		mergedDry = mergedMeta.Sha
	}

	snapshotDry := getFirstTrailerValue(noteTrailers, constants.TrailerShaDryProposed)
	if mergedDry != "" && mergedDry != snapshotDry {
		r.eventf(ctp, "Warning", constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason, "WritingPromotionHistoryNote",
			constants.PromotionHistoryNoteMergeCommitSnapshotMismatchMessage, livePR.Name, snapshotDry, mergedDry)
		noteTrailers[constants.TrailerShaDryProposed] = []string{mergedDry}
		parents, err := gitOperations.GetCommitParents(ctx, mergeSha)
		if err != nil {
			logger.Info("failed to read merge commit parents, keeping the hydrated proposed snapshot", "mergeSha", mergeSha, "error", err)
		} else if len(parents) >= 2 {
			noteTrailers[constants.TrailerShaHydratedProposed] = []string{parents[1]}
		}
		noteTrailers[constants.TrailerMergeCommitSnapshotMismatch] = []string{"true"}
	}

	if err := gitOperations.SetHistoryNote(ctx, mergeSha, noteTrailers); err != nil {
		return fmt.Errorf("failed to set history note on merge commit %q: %w", mergeSha, err)
	}
	return nil
}

// ---------------------------------------------------------------------------------------------------
// PullRequest creation / update
// ---------------------------------------------------------------------------------------------------

func (r *ChangeTransferPolicyReconciler) createOrUpdatePullRequest(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)

	if ctp.Status.Proposed.Dry.Sha == ctp.Status.Active.Dry.Sha {
		r.enqueuePullRequestsForCTP(ctx, ctp)
		return nil, nil
	}

	skip, err := r.skipPullRequestAfterRevert(ctx, ctp, gate, gitOperations)
	if err != nil {
		return nil, err
	}
	if skip {
		logger.V(4).Info("not opening a pull request while a restore holds the environment")
		return nil, nil
	}

	var gitRepo promoterv1alpha1.GitRepository
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name}, &gitRepo); err != nil {
		return nil, fmt.Errorf("failed to get GitRepository %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	prName, err := r.pullRequestName(ctx, ctp, &gitRepo)
	if err != nil {
		return nil, err
	}

	ps, err := r.getPromotionStrategy(ctx, ctp)
	if err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy for template: %w", err)
	}
	prTemplate, err := r.SettingsMgr.GetPullRequestControllersTemplate(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get pull request template from settings: %w", err)
	}
	templateData := map[string]any{
		"ChangeTransferPolicy": ctp,
		"PromotionStrategy":    ps,
	}
	title, description, err := TemplatePullRequest(prTemplate, templateData)
	if err != nil {
		return nil, err
	}
	commitMessage, err := TemplateCommitMessage(prTemplate, templateData)
	if err != nil {
		return nil, err
	}
	commitMessage = strings.TrimRight(commitMessage, "\n")

	var existing promoterv1alpha1.PullRequest
	exists := true
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: prName}, &existing); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get existing PullRequest: %w", err)
		}
		exists = false
	}
	if exists {
		switch existing.Status.State {
		case promoterv1alpha1.PullRequestMerged, promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestMergedOrClosed:
			return &existing, nil
		default:
		}
		if !existing.DeletionTimestamp.IsZero() {
			return &existing, nil
		}

		t, err := pullRequestCommitTrailers(ctp, &existing)
		if err != nil {
			return nil, err
		}
		commitMessage = assembleCommitMessageWithTrailers(commitMessage, t)
	}

	state := promoterv1alpha1.PullRequestOpen
	if exists {
		state = existing.Spec.State
	}

	var prLabels []string
	if expression := pullRequestLabelsExpression(ctp); expression != "" {
		desired, err := r.evaluatePullRequestLabels(expression, ctp, ps)
		if err != nil {
			return nil, fmt.Errorf("failed to evaluate pull request labels: %w", err)
		}
		prLabels = desired
	} else if exists {
		prLabels = existing.Spec.Labels
	}

	isController := true
	blockOwnerDeletion := true
	desired := &promoterv1alpha1.PullRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      prName,
			Namespace: ctp.Namespace,
			Labels:    utils.StampInstanceIDLabel(ctpPullRequestLabels(ctp)),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         promoterv1alpha1.GroupVersion.String(),
				Kind:               reflect.TypeFor[promoterv1alpha1.ChangeTransferPolicy]().Name(),
				Name:               ctp.Name,
				UID:                ctp.UID,
				Controller:         &isController,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: ctp.Spec.RepositoryReference.Name},
			Title:               title,
			TargetBranch:        ctp.Spec.ActiveBranch,
			SourceBranch:        ctp.Spec.ProposedBranch,
			Description:         description,
			Commit:              promoterv1alpha1.CommitConfiguration{Message: commitMessage},
			MergeSha:            ctp.Status.Proposed.Hydrated.Sha,
			State:               state,
			Labels:              prLabels,
		},
	}

	applied := &promoterv1alpha1.PullRequest{}
	if err := r.applyPullRequest(ctx, pullRequestApplyOwnedByChangeTransferPolicy(desired, nil, true), applied); err != nil {
		return nil, fmt.Errorf("failed to apply PullRequest %q: %w", prName, err)
	}

	if !exists {
		r.eventf(ctp, "Normal", constants.PullRequestCreatedReason, "CreatingPullRequest", constants.PullRequestCreatedMessage, prName)
	}
	return applied, nil
}

// pullRequestCommitTrailers builds the trailers appended to an existing PullRequest's commit message.
func pullRequestCommitTrailers(ctp *promoterv1alpha1.ChangeTransferPolicy, existing *promoterv1alpha1.PullRequest) (trailers, error) {
	t := trailers{}
	t[constants.TrailerPullRequestID] = existing.Status.ID
	t[constants.TrailerPullRequestSourceBranch] = ctp.Spec.ProposedBranch
	t[constants.TrailerPullRequestTargetBranch] = ctp.Spec.ActiveBranch
	t[constants.TrailerPullRequestCreationTime] = existing.Status.PRCreationTime.Format(time.RFC3339)
	t[constants.TrailerPullRequestUrl] = existing.Status.Url

	add := func(prefix string, statuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) error {
		for _, cs := range statuses {
			t[prefix+cs.Key+"-phase"] = cs.Phase
			t[prefix+cs.Key+"-url"] = cs.Url
			if cs.Description != "" {
				encoded, err := encodeTrailerDescription(cs.Description)
				if err != nil {
					return err
				}
				t[prefix+cs.Key+"-description"] = encoded
			}
		}
		return nil
	}
	if err := add(constants.TrailerCommitStatusActivePrefix, ctp.Status.Active.CommitStatuses); err != nil {
		return nil, err
	}
	if err := add(constants.TrailerCommitStatusProposedPrefix, ctp.Status.Proposed.CommitStatuses); err != nil {
		return nil, err
	}

	t[constants.TrailerShaHydratedActive] = ctp.Status.Active.Hydrated.Sha
	t[constants.TrailerShaHydratedProposed] = ctp.Status.Proposed.Hydrated.Sha
	t[constants.TrailerShaDryActive] = ctp.Status.Active.Dry.Sha
	t[constants.TrailerShaDryProposed] = ctp.Status.Proposed.Dry.Sha
	return t, nil
}

// pullRequestLabelsExpression returns spec.pullRequest.labels.expression, or "".
func pullRequestLabelsExpression(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if ctp.Spec.PullRequest == nil || ctp.Spec.PullRequest.Labels == nil {
		return ""
	}
	return ctp.Spec.PullRequest.Labels.Expression
}

func (r *ChangeTransferPolicyReconciler) evaluatePullRequestLabels(expression string, ctp *promoterv1alpha1.ChangeTransferPolicy, ps *promoterv1alpha1.PromotionStrategy) ([]string, error) {
	desired, err := r.labelEvaluator.Evaluate(expression, prlabels.ExpressionContext{
		Status:            ctp.Status,
		Spec:              ctp.Spec,
		PromotionStrategy: ps,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate pull request labels expression: %w", err)
	}
	return desired, nil
}

// enqueuePullRequestsForCTP wakes the policy's open PullRequests so that an externally merged PR is
// noticed quickly when the promotion is already complete.
func (r *ChangeTransferPolicyReconciler) enqueuePullRequestsForCTP(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) {
	if r.EnqueuePR == nil || ctp.Status.PullRequest == nil ||
		ctp.Status.PullRequest.ID == "" || ctp.Status.PullRequest.State != promoterv1alpha1.PullRequestOpen {
		return
	}
	var prList promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &prList, ctpPullRequestListOptions(ctp)); err != nil {
		log.FromContext(ctx).Error(err, "failed to list PullRequests to enqueue")
		return
	}
	for i := range prList.Items {
		if !prList.Items[i].DeletionTimestamp.IsZero() {
			continue
		}
		r.EnqueuePR(prList.Items[i].Namespace, prList.Items[i].Name)
	}
}

// getPromotionStrategy returns the controlling PromotionStrategy of the policy, or nil when there is none.
func (r *ChangeTransferPolicyReconciler) getPromotionStrategy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PromotionStrategy, error) {
	for _, ref := range ctp.OwnerReferences {
		if ref.Kind != "PromotionStrategy" || ref.Controller == nil || !*ref.Controller {
			continue
		}
		var ps promoterv1alpha1.PromotionStrategy
		if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ref.Name}, &ps); err != nil {
			return nil, fmt.Errorf("failed to get PromotionStrategy %q in namespace %q: %w", ref.Name, ctp.Namespace, err)
		}
		return &ps, nil
	}
	return nil, nil
}

// pullRequestName returns the PullRequest object name for the policy, keeping a legacy-named PR that
// this policy controls until it is gone.
func (r *ChangeTransferPolicyReconciler) pullRequestName(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitRepo *promoterv1alpha1.GitRepository) (string, error) {
	name, err := utils.PullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get PullRequest name: %w", err)
	}
	legacyName, err := utils.LegacyPullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get legacy PullRequest name: %w", err)
	}

	if r.legacyPullRequestNameOnly != nil && r.legacyPullRequestNameOnly(ctp) {
		return legacyName, nil
	}
	if legacyName == name {
		return name, nil
	}

	var current promoterv1alpha1.PullRequest
	err = r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: name}, &current)
	if err == nil {
		return name, nil
	}
	if !k8serrors.IsNotFound(err) {
		return "", fmt.Errorf("failed to get PullRequest %q: %w", name, err)
	}

	var legacy promoterv1alpha1.PullRequest
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: legacyName}, &legacy); err != nil {
		if k8serrors.IsNotFound(err) {
			return name, nil
		}
		return "", fmt.Errorf("failed to get PullRequest %q: %w", legacyName, err)
	}
	if !metav1.IsControlledBy(&legacy, ctp) {
		return name, nil
	}
	return legacyName, nil
}

// assembleCommitMessageWithTrailers appends the trailers as the final paragraph of base.
func assembleCommitMessageWithTrailers(base string, commitTrailers trailers) string {
	if len(commitTrailers) == 0 {
		return base
	}
	if base == "" {
		if target := commitTrailers[constants.TrailerPullRequestTargetBranch]; target != "" {
			base = "Promote to `" + target + "`"
		} else {
			base = "Promote"
		}
	}
	return base + "\n\n" + commitTrailers.String()
}

// encodeTrailerDescription JSON-encodes a commit status description so it fits on one trailer line.
func encodeTrailerDescription(description string) (string, error) {
	encoded, err := json.Marshal(description)
	if err != nil {
		return "", fmt.Errorf("encode commit status description: %w", err)
	}
	return string(encoded), nil
}

// getFirstTrailerValue returns the first value of key, or "".
func getFirstTrailerValue(trailers map[string][]string, key string) string {
	values, ok := trailers[key]
	if !ok || len(values) == 0 {
		return ""
	}
	return values[0]
}

// knownTrailerPrefixes are the trailer keys (or key prefixes) the promoter writes.
var knownTrailerPrefixes = []string{
	constants.TrailerPullRequestID,
	constants.TrailerPullRequestSourceBranch,
	constants.TrailerPullRequestTargetBranch,
	constants.TrailerPullRequestCreationTime,
	constants.TrailerPullRequestMergeTime,
	constants.TrailerPullRequestUrl,
	constants.TrailerCommitStatusActivePrefix,
	constants.TrailerCommitStatusProposedPrefix,
	constants.TrailerShaHydratedActive,
	constants.TrailerShaHydratedProposed,
	constants.TrailerShaDryActive,
	constants.TrailerShaDryProposed,
	constants.TrailerMergeCommitSnapshotMismatch,
	constants.TrailerRestoredFrom,
	constants.TrailerRestoreUnblockedAt,
}

// removeKnownTrailers drops every line that starts with a promoter trailer key.
func removeKnownTrailers(input string) string {
	lines := strings.Split(input, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		known := false
		for _, prefix := range knownTrailerPrefixes {
			if strings.HasPrefix(line, prefix) {
				known = true
				break
			}
		}
		if !known {
			kept = append(kept, line)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// tooManyPRsError reports more than one PullRequest for a policy.
func tooManyPRsError(pr *promoterv1alpha1.PullRequestList) error {
	const shown = 3
	names := make([]string, 0, shown)
	for i := range pr.Items {
		if i >= shown {
			break
		}
		names = append(names, pr.Items[i].Name)
	}
	msg := "found more than one open PullRequest: " + strings.Join(names, ", ")
	if len(pr.Items) > shown {
		msg += fmt.Sprintf(" and %d more", len(pr.Items)-shown)
	}
	return errors.New(msg)
}

// ctpPullRequestLabels returns the labels that identify the policy's PullRequests.
func ctpPullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy) map[string]string {
	return map[string]string{
		promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
		promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
		promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
	}
}

// ctpPullRequestListOptions selects the policy's PullRequests.
func ctpPullRequestListOptions(ctp *promoterv1alpha1.ChangeTransferPolicy) *client.ListOptions {
	return &client.ListOptions{
		Namespace:     ctp.Namespace,
		LabelSelector: k8slabels.SelectorFromSet(ctpPullRequestLabels(ctp)),
	}
}

// pullRequestApplyOwnedByChangeTransferPolicy builds the apply configuration the policy uses for its PullRequest.
func pullRequestApplyOwnedByChangeTransferPolicy(pr *promoterv1alpha1.PullRequest, specStateOverride *promoterv1alpha1.PullRequestState, includeCTPFinalizer bool) *acv1alpha1.PullRequestApplyConfiguration {
	state := pr.Spec.State
	if specStateOverride != nil {
		state = *specStateOverride
	}

	spec := acv1alpha1.PullRequestSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(pr.Spec.RepositoryReference.Name)).
		WithTitle(pr.Spec.Title).
		WithTargetBranch(pr.Spec.TargetBranch).
		WithSourceBranch(pr.Spec.SourceBranch).
		WithMergeSha(pr.Spec.MergeSha).
		WithState(state)
	if pr.Spec.Description != "" {
		spec = spec.WithDescription(pr.Spec.Description)
	}
	if pr.Spec.Commit.Message != "" {
		spec = spec.WithCommit(acv1alpha1.CommitConfiguration().WithMessage(pr.Spec.Commit.Message))
	}
	if len(pr.Spec.Labels) > 0 {
		spec = spec.WithLabels(pr.Spec.Labels...)
	} else if pr.Spec.Labels != nil {
		spec.Labels = []string{}
	}

	apply := acv1alpha1.PullRequest(pr.Name, pr.Namespace).
		WithLabels(pr.Labels).
		WithSpec(spec)
	for _, ref := range pr.OwnerReferences {
		controllerRef := ref.Controller != nil && *ref.Controller
		blockOwnerDeletion := ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion
		apply = apply.WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(ref.APIVersion).
			WithKind(ref.Kind).
			WithName(ref.Name).
			WithUID(ref.UID).
			WithController(controllerRef).
			WithBlockOwnerDeletion(blockOwnerDeletion))
	}
	if includeCTPFinalizer {
		apply = apply.WithFinalizers(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
	}
	return apply
}

// applyPullRequest server-side applies a PullRequest apply configuration under the policy's field owner
// and decodes the result into into.
func (r *ChangeTransferPolicyReconciler) applyPullRequest(ctx context.Context, apply *acv1alpha1.PullRequestApplyConfiguration, into *promoterv1alpha1.PullRequest) error {
	target := &promoterv1alpha1.PullRequest{}
	if apply.Name != nil {
		target.Name = *apply.Name
	}
	if apply.Namespace != nil {
		target.Namespace = *apply.Namespace
	}
	if err := r.Patch(ctx, target, utils.ApplyPatch{ApplyConfig: apply}, client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return err //nolint:wrapcheck // callers wrap
	}
	if into != nil {
		*into = *target
	}
	return nil
}

// ---------------------------------------------------------------------------------------------------
// History object and CTP deletion
// ---------------------------------------------------------------------------------------------------

func (r *ChangeTransferPolicyReconciler) upsertChangeTransferPolicyHistory(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	name := utils.GetChangeTransferPolicyHistoryName(ctp.Name)

	historyLabels := make(map[string]string, len(ctp.Labels)+2)
	for k, v := range ctp.Labels {
		historyLabels[k] = v
	}
	historyLabels[promoterv1alpha1.ChangeTransferPolicyLabel] = utils.KubeSafeLabel(ctp.Name)
	historyLabels = utils.StampInstanceIDLabel(historyLabels)

	kind := reflect.TypeFor[promoterv1alpha1.ChangeTransferPolicy]().Name()
	gvk := promoterv1alpha1.GroupVersion.WithKind(kind)

	spec := acv1alpha1.ChangeTransferPolicyHistorySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ctp.Spec.RepositoryReference.Name)).
		WithActiveBranch(ctp.Spec.ActiveBranch)
	if ctp.Spec.ActivePath != "" {
		spec = spec.WithActivePath(ctp.Spec.ActivePath)
	}

	apply := acv1alpha1.ChangeTransferPolicyHistory(name, ctp.Namespace).
		WithLabels(historyLabels).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(ctp.Name).
			WithUID(ctp.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	target := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	target.Name = name
	target.Namespace = ctp.Namespace
	if err := r.Patch(ctx, target, utils.ApplyPatch{ApplyConfig: apply}, client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply ChangeTransferPolicyHistory %q: %w", name, err)
	}
	return nil
}

// handleFinalizer keeps the cleanup finalizer on the policy and, on deletion, releases the policy's
// hold on its PullRequests before letting the policy go. It reports true when the policy is being deleted.
func (r *ChangeTransferPolicyReconciler) handleFinalizer(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (bool, error) {
	finalizer := promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer

	if ctp.DeletionTimestamp.IsZero() {
		if !controllerutil.AddFinalizer(ctp, finalizer) {
			return false, nil
		}
		if err := r.Update(ctx, ctp); err != nil {
			return false, fmt.Errorf("failed to add finalizer: %w", err)
		}
		return false, nil
	}

	if !controllerutil.ContainsFinalizer(ctp, finalizer) {
		return true, nil
	}

	if err := r.cleanupOnDelete(ctx, ctp); err != nil {
		return false, fmt.Errorf("failed to clean up PullRequest finalizers for deleted ChangeTransferPolicy: %w", err)
	}

	controllerutil.RemoveFinalizer(ctp, finalizer)
	if err := r.Update(ctx, ctp); err != nil {
		return true, fmt.Errorf("failed to remove finalizer: %w", err)
	}
	return true, nil
}

// cleanupOnDelete deletes the history object and releases the CTP finalizer on every PullRequest of the policy.
func (r *ChangeTransferPolicyReconciler) cleanupOnDelete(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	historyName := utils.GetChangeTransferPolicyHistoryName(ctp.Name)
	history := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	history.Name = historyName
	history.Namespace = ctp.Namespace
	if err := r.Delete(ctx, history); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ChangeTransferPolicyHistory %q: %w", historyName, err)
	}

	var prList promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &prList, ctpPullRequestListOptions(ctp)); err != nil {
		return fmt.Errorf("failed to list PullRequests: %w", err)
	}
	for i := range prList.Items {
		var livePR promoterv1alpha1.PullRequest
		if err := r.Get(ctx, client.ObjectKeyFromObject(&prList.Items[i]), &livePR); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get PullRequest %q: %w", prList.Items[i].Name, err)
		}
		if !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
			continue
		}
		if err := r.applyPullRequest(ctx, pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false), nil); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove CTP finalizer from PullRequest %q: %w", livePR.Name, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Restore gate (RestoreActiveCommit)
// ---------------------------------------------------------------------------------------------------

// changeTransferPolicyNameForRevert returns the name of the policy a RestoreActiveCommit targets.
func changeTransferPolicyNameForRevert(rc *promoterv1alpha1.RestoreActiveCommit) string {
	if rc.Spec.PromotionStrategyRef.Name == "" || rc.Spec.Branch == "" {
		return ""
	}
	return utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)
}

// restoreActiveCommitsForPolicy lists the RestoreActiveCommits of the policy that are not being deleted.
func (r *ChangeTransferPolicyReconciler) restoreActiveCommitsForPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) ([]promoterv1alpha1.RestoreActiveCommit, error) {
	var list promoterv1alpha1.RestoreActiveCommitList
	if err := r.List(ctx, &list, client.InNamespace(ctp.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list RestoreActiveCommits for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}
	out := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(list.Items))
	for i := range list.Items {
		rc := &list.Items[i]
		if !rc.DeletionTimestamp.IsZero() {
			continue
		}
		if changeTransferPolicyNameForRevert(rc) != ctp.Name {
			continue
		}
		out = append(out, *rc)
	}
	return out, nil
}

func (r *ChangeTransferPolicyReconciler) evaluateRevertGate(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (revertGate, error) {
	rcs, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return revertGate{}, err
	}
	for i := range rcs {
		if rcs[i].Status.RestoredFrom != rcs[i].Spec.Sha {
			return revertGate{pendingRevert: rcs[i].Name}, nil
		}
	}

	state, err := readRestoreBlockState(ctx, ctp, gitOperations)
	if err != nil {
		return revertGate{}, err
	}
	return revertGate{
		isRestoreTip:  state.IsRestore,
		unblocked:     state.Unblocked,
		blockedDrySha: state.BlockedDrySha,
	}, nil
}

// readRestoreBlockState reads the restore state of the active tip from git.
func readRestoreBlockState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (git.RestoreBlock, error) {
	tip := ctp.Status.Active.Hydrated.Sha
	if err := gitOperations.LoadHistoryNotes(ctx, tip); err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to prefetch history note for active tip %q: %w", tip, err)
	}
	state, err := gitOperations.RestoreBlockState(ctx, tip, ctp.Spec.ActivePath)
	if err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to read restore gate for active tip %q: %w", tip, err)
	}
	return state, nil
}

func (r *ChangeTransferPolicyReconciler) skipPullRequestAfterRevert(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, gitOperations *git.EnvironmentOperations) (bool, error) {
	if gate.pendingRevert != "" {
		return true, nil
	}
	if gate.isRestoreTip && !gate.unblocked && gate.blockedDrySha != "" && gate.blockedDrySha == ctp.Status.Proposed.Dry.Sha {
		return true, nil
	}
	if !gate.isRestoreTip {
		return false, nil
	}
	contained, err := gitOperations.CommitIsAncestor(ctx, ctp.Status.Proposed.Hydrated.Sha, ctp.Status.Active.Hydrated.Sha)
	if err != nil {
		return false, fmt.Errorf("failed to check whether proposed commit is contained in active branch %q: %w", ctp.Spec.ActiveBranch, err)
	}
	return contained, nil
}

// restoreActiveCommitSuperseded reports whether a restore at activeSha is behind tip.
func restoreActiveCommitSuperseded(activeSha, tip string, isAncestor bool) bool {
	if activeSha == "" || tip == "" || activeSha == tip {
		return false
	}
	return isAncestor
}

// commitNotInClone reports whether err means a commit is not present in the clone.
func commitNotInClone(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Not a valid object name") ||
		strings.Contains(msg, "Not a valid commit name") ||
		strings.Contains(msg, "not our ref")
}

func (r *ChangeTransferPolicyReconciler) deleteSupersededRestoreActiveCommits(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return nil
	}
	rcs, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return err
	}
	for i := range rcs {
		rc := &rcs[i]
		activeSha := rc.Status.ActiveSha
		if activeSha == "" {
			continue
		}
		isAncestor, err := gitOperations.CommitIsAncestor(ctx, activeSha, tip)
		if err != nil {
			if commitNotInClone(err) {
				log.FromContext(ctx).V(4).Info("restore commit not in clone, keeping RestoreActiveCommit", "name", rc.Name, "activeSha", activeSha)
				continue
			}
			return fmt.Errorf("failed to check whether RestoreActiveCommit %q restore %q is behind active tip %q: %w", rc.Name, activeSha, tip, err)
		}
		if !restoreActiveCommitSuperseded(activeSha, tip, isAncestor) {
			continue
		}
		r.eventf(ctp, "Normal", constants.RestoreSupersededReason, "Deleting", constants.RestoreSupersededMessage, rc.Name, activeSha, tip)
		if err := r.Delete(ctx, rc); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete superseded RestoreActiveCommit %q: %w", rc.Name, err)
		}
	}
	return nil
}

// adoptRestoreTip creates a RestoreActiveCommit for a blocked restore commit on the active tip that has
// none (for example a restore written by hand), so it holds the environment like any other restore.
func (r *ChangeTransferPolicyReconciler) adoptRestoreTip(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return nil
	}
	rcs, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return err
	}
	if len(rcs) > 0 {
		return nil
	}

	state, err := readRestoreBlockState(ctx, ctp, gitOperations)
	if err != nil {
		return err
	}
	if !state.IsRestore || state.Unblocked || state.RestoredFrom == "" {
		return nil
	}

	ps, err := r.getPromotionStrategy(ctx, ctp)
	if err != nil {
		return err
	}
	if ps == nil {
		return nil
	}

	name := utils.KubeSafeUniqueName(ctp.Name + "-restore-" + state.RestoredFrom)
	rc := &promoterv1alpha1.RestoreActiveCommit{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ctp.Namespace,
			Labels: utils.StampInstanceIDLabel(map[string]string{
				promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ps.Name),
				promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
			}),
		},
		Spec: promoterv1alpha1.RestoreActiveCommitSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: ps.Name},
			Branch:               ctp.Spec.ActiveBranch,
			Sha:                  state.RestoredFrom,
		},
	}
	if err := r.Create(ctx, rc); err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create RestoreActiveCommit %q for restore tip %q: %w", name, tip, err)
	}
	r.eventf(ctp, "Normal", constants.RestoreAdoptedReason, "Adopting", constants.RestoreAdoptedMessage, name, state.RestoredFrom, tip)
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Auto-merge and conflicts
// ---------------------------------------------------------------------------------------------------

func (r *ChangeTransferPolicyReconciler) mergePullRequests(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)

	for _, cs := range ctp.Status.Proposed.CommitStatuses {
		if cs.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			return nil, nil
		}
	}
	// The CRD defaults autoMerge to true.
	if ctp.Spec.AutoMerge != nil && !*ctp.Spec.AutoMerge {
		return nil, nil
	}
	if gate.pendingRevert != "" {
		return nil, nil
	}
	if gate.isRestoreTip && !gate.unblocked {
		return nil, nil
	}

	var prList promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &prList, ctpPullRequestListOptions(ctp)); err != nil {
		return nil, fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %s and Environment %s: %w", ctp.Name, ctp.Spec.ActiveBranch, err)
	}
	if len(prList.Items) > 1 {
		return nil, tooManyPRsError(&prList)
	}
	if len(prList.Items) != 1 {
		return nil, nil
	}

	pr := &prList.Items[0]
	if pr.Status.State != promoterv1alpha1.PullRequestOpen || pr.Spec.State != promoterv1alpha1.PullRequestOpen {
		return pr, nil
	}
	if pr.Spec.MergeSha != ctp.Status.Proposed.Hydrated.Sha {
		logger.Info("not merging PullRequest whose mergeSha is not the current proposed hydrated SHA",
			"pullRequest", pr.Name, "mergeSha", pr.Spec.MergeSha, "proposedHydratedSha", ctp.Status.Proposed.Hydrated.Sha)
		return pr, nil
	}
	if pr.Status.ID == "" {
		ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
		if ready != nil && ready.Status == metav1.ConditionFalse {
			return pr, fmt.Errorf("cannot merge PullRequest without an ID: PullRequest not ready: %s: %s", ready.Reason, ready.Message)
		}
		return pr, fmt.Errorf("cannot merge PullRequest %q without an ID", pr.Name)
	}

	merged := promoterv1alpha1.PullRequestMerged
	applied := &promoterv1alpha1.PullRequest{}
	if err := r.applyPullRequest(ctx, pullRequestApplyOwnedByChangeTransferPolicy(pr, &merged, true), applied); err != nil {
		return pr, fmt.Errorf("failed to apply PR %q state to merged: %w", pr.Name, err)
	}
	r.eventf(ctp, "Normal", constants.PullRequestMergedReason, "MergingPullRequest", constants.PullRequestMergedMessage, pr.Name)
	return applied, nil
}

// mergeOnConflict merges the active branch into the proposed branch with the 'ours' strategy when they
// conflict. It reports whether it pushed a merge.
func (r *ChangeTransferPolicyReconciler) mergeOnConflict(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (bool, error) {
	proposed := ctp.Status.Proposed.Hydrated.Sha
	if proposed != "" && proposed == ctp.Status.Active.Hydrated.Sha {
		return false, nil
	}

	conflict, err := gitOperations.HasConflict(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return false, fmt.Errorf("failed to check for conflicts between branches %q and %q: %w", ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch, err)
	}
	if !conflict {
		return false, nil
	}

	if ctp.Spec.ActivePath != "" {
		err = gitOperations.MergeWithOursStrategyForPath(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath)
	} else {
		err = gitOperations.MergeWithOursStrategy(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	}
	if err != nil {
		return false, fmt.Errorf("failed to merge branches %q and %q with 'ours' strategy: %w", ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch, err)
	}

	r.eventf(ctp, "Normal", constants.ResolvedConflictReason, "ResolvingConflict", constants.ResolvedConflictMessage,
		ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	return true, nil
}

// ---------------------------------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------------------------------

// TemplatePullRequest renders the pull request title and description templates.
func TemplatePullRequest(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, string, error) {
	title, err := utils.RenderStringTemplate(prt.Title, data)
	if err != nil {
		return "", "", fmt.Errorf("failed to render pull request title template: %w", err)
	}
	description, err := utils.RenderStringTemplate(prt.Description, data)
	if err != nil {
		return "", "", fmt.Errorf("failed to render pull request description template: %w", err)
	}
	return title, description, nil
}

// TemplateCommitMessage renders the pull request commit message template, or returns "" when there is none.
func TemplateCommitMessage(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, error) {
	if prt.CommitMessage == "" {
		return "", nil
	}
	message, err := utils.RenderStringTemplate(prt.CommitMessage, data)
	if err != nil {
		return "", fmt.Errorf("failed to render pull request commit message template: %w", err)
	}
	return message, nil
}

// ---------------------------------------------------------------------------------------------------
// Watches
// ---------------------------------------------------------------------------------------------------

// SetupWithManager sets up the controller with the Manager.
func (r *ChangeTransferPolicyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpProposedHydratedShaIndex, func(rawObj client.Object) []string {
		ctp, ok := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		if !ok {
			return nil
		}
		return []string{ctp.Status.Proposed.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .status.proposed.hydrated.sha: %w", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpActiveHydratedShaIndex, func(rawObj client.Object) []string {
		ctp, ok := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		if !ok {
			return nil
		}
		return []string{ctp.Status.Active.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .status.active.hydrated.sha: %w", err)
	}

	// Use Direct methods to read configuration from the API server without cache during setup.
	// The cache is not started during SetupWithManager, so we must use the non-cached API reader.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy rate limiter: %w", err)
	}
	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy max concurrent reconciles: %w", err)
	}

	externalEnqueueChan := make(chan event.GenericEvent, 1024)
	r.enqueueFunc = func(namespace, name string) {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{}
		ctp.SetNamespace(namespace)
		ctp.SetName(name)

		select {
		case externalEnqueueChan <- event.GenericEvent{Object: ctp}:
		default:
			log.FromContext(ctx).Info("ChangeTransferPolicy enqueue channel is full, blocking until space is available",
				"namespace", namespace, "name", name)
			externalEnqueueChan <- event.GenericEvent{Object: ctp}
		}
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ChangeTransferPolicy{}, builder.WithPredicates(changeTransferPolicyPredicate())).
		Watches(&promoterv1alpha1.CommitStatus{},
			enqueueChangeTransferPoliciesForCommitStatus(mgr.GetClient()),
			builder.WithPredicates(commitStatusPhaseChangedPredicate())).
		Owns(&promoterv1alpha1.PullRequest{}, builder.WithPredicates(pullRequestUpdateEnqueuesChangeTransferPolicyPredicate())).
		Owns(&promoterv1alpha1.ChangeTransferPolicyHistory{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Watches(&promoterv1alpha1.RestoreActiveCommit{},
			handler.EnqueueRequestsFromMapFunc(mapRestoreActiveCommitToChangeTransferPolicy),
			builder.WithPredicates(restoreActiveCommitEnqueuesChangeTransferPolicyPredicate())).
		WatchesRawSource(source.Channel(externalEnqueueChan, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// changeTransferPolicyPredicate wakes the policy on spec changes and on annotation bumps (webhooks).
func changeTransferPolicyPredicate() predicate.Predicate {
	return predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
}

// mapRestoreActiveCommitToChangeTransferPolicy maps a RestoreActiveCommit to the policy it targets.
func mapRestoreActiveCommitToChangeTransferPolicy(_ context.Context, obj client.Object) []reconcile.Request {
	rc, ok := obj.(*promoterv1alpha1.RestoreActiveCommit)
	if !ok {
		return nil
	}
	name := changeTransferPolicyNameForRevert(rc)
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: rc.Namespace, Name: name}}}
}

// restoreActiveCommitEnqueuesChangeTransferPolicyPredicate passes creates, deletes, and updates that
// record a restore or change the blocked dry SHA.
func restoreActiveCommitEnqueuesChangeTransferPolicyPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRC, okOld := e.ObjectOld.(*promoterv1alpha1.RestoreActiveCommit)
			newRC, okNew := e.ObjectNew.(*promoterv1alpha1.RestoreActiveCommit)
			if !okOld || !okNew {
				return false
			}
			return oldRC.Status.RestoredFrom != newRC.Status.RestoredFrom ||
				oldRC.Status.BlockedDrySha != newRC.Status.BlockedDrySha
		},
	}
}

// readyConditionStatus returns the status of pr's Ready condition, or "" when it has none.
func readyConditionStatus(pr *promoterv1alpha1.PullRequest) metav1.ConditionStatus {
	cond := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
	if cond == nil {
		return ""
	}
	return cond.Status
}

// readyConditionCurrent reports whether pr's Ready condition was computed for its current generation.
func readyConditionCurrent(pr *promoterv1alpha1.PullRequest) bool {
	cond := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
	return cond != nil && cond.ObservedGeneration == pr.Generation
}

// pullRequestUpdateEnqueuesChangeTransferPolicyPredicate passes PullRequest updates the owning policy
// must react to, and filters the rest to avoid a policy/PullRequest feedback loop.
func pullRequestUpdateEnqueuesChangeTransferPolicyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPR, okOld := e.ObjectOld.(*promoterv1alpha1.PullRequest)
			newPR, okNew := e.ObjectNew.(*promoterv1alpha1.PullRequest)
			if !okOld || !okNew {
				return false
			}
			if oldPR.Generation != newPR.Generation {
				return true
			}
			if controllerutil.ContainsFinalizer(oldPR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) !=
				controllerutil.ContainsFinalizer(newPR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
				return true
			}
			if oldPR.Status.State != newPR.Status.State {
				return true
			}
			if oldPR.Status.MergedTargetSha != newPR.Status.MergedTargetSha {
				return true
			}
			if oldPR.Status.ID == "" && newPR.Status.ID != "" {
				return true
			}
			if readyConditionStatus(oldPR) != readyConditionStatus(newPR) {
				return true
			}
			if !readyConditionCurrent(oldPR) && readyConditionCurrent(newPR) {
				return true
			}
			return false
		},
	}
}

// commitStatusPhaseChangedPredicate passes CommitStatus events that can change what a policy reads.
func commitStatusPhaseChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return !e.IsInInitialList
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCS, okOld := e.ObjectOld.(*promoterv1alpha1.CommitStatus)
			newCS, okNew := e.ObjectNew.(*promoterv1alpha1.CommitStatus)
			if !okOld || !okNew {
				return false
			}
			success := promoterv1alpha1.CommitPhaseSuccess
			if (oldCS.Spec.Phase == success) != (newCS.Spec.Phase == success) {
				return true
			}
			if oldCS.Spec.Sha != newCS.Spec.Sha {
				return true
			}
			return oldCS.Labels[promoterv1alpha1.CommitStatusLabel] != newCS.Labels[promoterv1alpha1.CommitStatusLabel]
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// enqueueChangeTransferPoliciesForCommitStatus enqueues the policies that recorded a CommitStatus's SHA.
func enqueueChangeTransferPoliciesForCommitStatus(c client.Client) handler.Funcs {
	enqueue := func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], shas ...string) {
		for _, key := range changeTransferPoliciesForShas(ctx, c, shas...) {
			q.Add(reconcile.Request{NamespacedName: key})
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			cs, ok := e.Object.(*promoterv1alpha1.CommitStatus)
			if !ok {
				return
			}
			enqueue(ctx, q, cs.Spec.Sha)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldCS, okOld := e.ObjectOld.(*promoterv1alpha1.CommitStatus)
			newCS, okNew := e.ObjectNew.(*promoterv1alpha1.CommitStatus)
			if !okOld || !okNew {
				return
			}
			enqueue(ctx, q, oldCS.Spec.Sha, newCS.Spec.Sha)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			cs, ok := e.Object.(*promoterv1alpha1.CommitStatus)
			if !ok {
				return
			}
			enqueue(ctx, q, cs.Spec.Sha)
		},
	}
}

// changeTransferPoliciesForShas returns the policies whose active or proposed hydrated SHA is one of shas.
func changeTransferPoliciesForShas(ctx context.Context, c client.Client, shas ...string) []types.NamespacedName {
	logger := log.FromContext(ctx)
	seen := make(map[types.NamespacedName]struct{})
	var out []types.NamespacedName
	for _, sha := range shas {
		if sha == "" {
			continue
		}
		for _, index := range []string{ctpActiveHydratedShaIndex, ctpProposedHydratedShaIndex} {
			var list promoterv1alpha1.ChangeTransferPolicyList
			if err := c.List(ctx, &list, client.MatchingFields{index: sha}, client.UnsafeDisableDeepCopy); err != nil {
				logger.Error(err, "failed to list ChangeTransferPolicies for CommitStatus SHA", "index", index, "sha", sha)
				continue
			}
			for i := range list.Items {
				key := types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, key)
			}
		}
	}
	return out
}
