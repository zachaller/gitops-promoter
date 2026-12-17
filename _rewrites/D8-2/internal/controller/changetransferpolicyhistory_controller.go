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
	"fmt"
	"strings"
	"time"

	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CTPHEnqueueFunc enqueues a ChangeTransferPolicyHistory reconcile without modifying the object.
type CTPHEnqueueFunc func(namespace, name string)

// ChangeTransferPolicyHistoryReconciler rebuilds ChangeTransferPolicyHistory status.history from git.
type ChangeTransferPolicyHistoryReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	enqueueFunc CTPHEnqueueFunc // set by SetupWithManager
}

// GetEnqueueFunc returns the external enqueue function. Only valid after SetupWithManager.
func (r *ChangeTransferPolicyHistoryReconciler) GetEnqueueFunc() CTPHEnqueueFunc {
	return r.enqueueFunc
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile rebuilds the promotion history of the active branch from git notes and commit trailers.
func (r *ChangeTransferPolicyHistoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ChangeTransferPolicyHistory")
	start := time.Now()

	var ctph promoterv1alpha1.ChangeTransferPolicyHistory
	var previousReady *metav1.Condition
	// Status is written only by HandleReconciliationResult via Server-Side Apply.
	defer utils.HandleReconciliationResult(ctx, start, &ctph, r.Client, r.Recorder, constants.ChangeTransferPolicyHistoryControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &ctph); err != nil {
		if k8s_errors.IsNotFound(err) {
			logger.Info("ChangeTransferPolicyHistory not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ChangeTransferPolicyHistory: %w", err)
	}

	previousReady = utils.RemoveReadyCondition(&ctph)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	requeue, err := settings.GetRequeueDuration[promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}

	repoRef := ctph.Spec.RepositoryReference
	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, repoRef, &ctph)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", repoRef.Name, err)
	}

	repoKey := client.ObjectKey{Namespace: ctph.Namespace, Name: repoRef.Name}
	provider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, repoKey)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, repoKey)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	// A separate clone identity from the ChangeTransferPolicy's, so the two controllers never share a clone.
	gitOps := git.NewEnvironmentOperations(gitRepo, provider, ctph.Namespace+"/"+ctph.Name)
	if err := gitOps.CloneRepo(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clone repo %q: %w", repoRef.Name, err)
	}

	activeBranch := ctph.Spec.ActiveBranch
	if err := gitOps.SnapshotRemoteRefs(ctx, activeBranch); err != nil {
		logger.V(4).Info("failed to snapshot remote refs, falling back to per-ref probes", "error", err)
	}

	lastSeen := ""
	if len(ctph.Status.History) > 0 {
		lastSeen = ctph.Status.History[0].Active.Hydrated.Sha
	}
	activeSha, err := gitOps.GetBranchSha(ctx, activeBranch, lastSeen)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get SHA for active branch %q: %w", activeBranch, err)
	}

	if shouldSkipHistoryRecalculation(ctph.Status.History, activeSha) {
		match, err := gitOps.PromotionHistoryNotesMatchSnapshot(ctx)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to compare promotion-history notes ref: %w", err)
		}
		if match {
			logger.V(4).Info("active branch and promotion-history notes unchanged, skipping history rebuild", "activeSha", activeSha)
			return ctrl.Result{RequeueAfter: requeue}, nil
		}
	}

	history, err := calculateHistory(ctx, activeBranch, ctph.Spec.ActivePath, gitOps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to calculate history for active branch %q: %w", activeBranch, err)
	}
	ctph.Status.History = history

	return ctrl.Result{RequeueAfter: requeue}, nil
}

// shouldSkipHistoryRecalculation reports whether the newest history entry already describes activeSha.
func shouldSkipHistoryRecalculation(history []promoterv1alpha1.History, activeSha string) bool {
	if activeSha == "" || len(history) == 0 {
		return false
	}
	newest := history[0]
	if newest.PullRequest == nil || newest.PullRequest.ID == "" {
		return false
	}
	return newest.PullRequest.MergedTargetSha == activeSha && newest.Active.Hydrated.Sha == activeSha
}

// historyTrailers returns the promotion-history note of sha when it has entries, otherwise the commit
// message trailers. A note read error is logged and falls back to the message.
func historyTrailers(ctx context.Context, sha string, gitOperations *git.EnvironmentOperations) (map[string][]string, error) {
	note, err := gitOperations.GetHistoryNote(ctx, sha)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to read promotion-history note, falling back to commit trailers", "sha", sha)
	} else if len(note) > 0 {
		return note, nil
	}
	t, err := gitOperations.GetTrailers(ctx, sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get trailers for SHA %q: %w", sha, err)
	}
	return t, nil
}

// activeSnapshotsByHydratedSha indexes the active snapshots in shas (newest first) by the sha they name.
// The newest snapshot of a sha wins; restore notes are copies and are ignored.
func activeSnapshotsByHydratedSha(ctx context.Context, shas []string, gitOperations *git.EnvironmentOperations) map[string]map[string][]string {
	logger := log.FromContext(ctx)
	index := make(map[string]map[string][]string, len(shas))
	for _, sha := range shas {
		t, err := historyTrailers(ctx, sha, gitOperations)
		if err != nil {
			logger.V(4).Info("skipping commit while indexing active snapshots", "sha", sha, "error", err)
			continue
		}
		if getFirstTrailerValue(t, constants.TrailerRestoredFrom) != "" {
			continue
		}
		named := getFirstTrailerValue(t, constants.TrailerShaHydratedActive)
		if named == "" {
			continue
		}
		if _, exists := index[named]; exists {
			continue
		}
		index[named] = t
	}
	return index
}

// calculateHistory rebuilds the newest-first promotion history of activeBranch from git.
func calculateHistory(ctx context.Context, activeBranch, activePath string, gitOperations *git.EnvironmentOperations) ([]promoterv1alpha1.History, error) {
	logger := log.FromContext(ctx)

	if err := gitOperations.FetchNotes(ctx); err != nil {
		return nil, fmt.Errorf("failed to fetch git notes: %w", err)
	}

	shas, err := gitOperations.GetRevListFirstParent(ctx, "origin/"+activeBranch, promoterv1alpha1.MaxPromotionHistory)
	if err != nil {
		return nil, fmt.Errorf("failed to get rev-list commit history for active branch %q: %w", activeBranch, err)
	}

	if err := gitOperations.LoadCommitAndMetadataBlobs(ctx, activePath, shas...); err != nil {
		return nil, fmt.Errorf("failed to prefetch history commit objects: %w", err)
	}
	if err := gitOperations.LoadHistoryNotes(ctx, shas...); err != nil {
		return nil, fmt.Errorf("failed to prefetch history notes: %w", err)
	}

	proposedShas := make([]string, 0, len(shas))
	for _, sha := range shas {
		t, err := gitOperations.GetTrailers(ctx, sha)
		if err != nil {
			continue
		}
		if proposed := getFirstTrailerValue(t, constants.TrailerShaHydratedProposed); proposed != "" {
			proposedShas = append(proposedShas, proposed)
		}
	}
	if len(proposedShas) > 0 {
		if err := gitOperations.LoadCommits(ctx, proposedShas...); err != nil {
			return nil, fmt.Errorf("failed to prefetch proposed history commit objects: %w", err)
		}
	}

	snapshots := activeSnapshotsByHydratedSha(ctx, shas, gitOperations)

	history := make([]promoterv1alpha1.History, 0, len(shas))
	for _, sha := range shas {
		entry, err := buildHistoryEntry(ctx, sha, activePath, snapshots[sha], gitOperations)
		if err != nil {
			logger.Error(err, "failed to build history entry, skipping", "sha", sha)
			continue
		}
		history = append(history, entry)
	}
	return history, nil
}

// buildHistoryEntry builds the history entry of one active-branch commit. activeSnapshot is the trailers
// of a later commit that recorded the active statuses observed on sha, or nil.
func buildHistoryEntry(ctx context.Context, sha, activePath string, activeSnapshot map[string][]string, gitOperations *git.EnvironmentOperations) (promoterv1alpha1.History, error) {
	t, err := historyTrailers(ctx, sha, gitOperations)
	if err != nil {
		return promoterv1alpha1.History{}, err
	}

	entry := promoterv1alpha1.History{
		Proposed:    promoterv1alpha1.CommitBranchStateHistoryProposed{},
		Active:      promoterv1alpha1.CommitBranchState{},
		PullRequest: &promoterv1alpha1.PullRequestCommonStatus{},
	}

	populateActiveMetadata(ctx, &entry, sha, activePath, gitOperations)
	populateProposedMetadata(ctx, &entry, t, gitOperations)
	populatePullRequestMetadata(&entry, t)

	populateProposedCommitStatuses(ctx, &entry, t)
	populateActiveCommitStatuses(ctx, &entry, sha, activeSnapshot)

	entry.MergeCommitSnapshotMismatch = getFirstTrailerValue(t, constants.TrailerMergeCommitSnapshotMismatch) == "true"
	entry.RestoredFrom = getFirstTrailerValue(t, constants.TrailerRestoredFrom)
	if unblocked := getFirstTrailerValue(t, constants.TrailerRestoreUnblockedAt); unblocked != "" {
		if parsed, err := time.Parse(time.RFC3339, unblocked); err == nil {
			entry.RestoreUnblockedAt = &metav1.Time{Time: parsed}
		}
	}

	// The note lives on the merged target commit itself.
	entry.PullRequest.MergedTargetSha = sha
	return entry, nil
}

// populateActiveMetadata fills the hydrated and dry metadata of the active commit sha.
func populateActiveMetadata(ctx context.Context, h *promoterv1alpha1.History, sha, activePath string, gitOperations *git.EnvironmentOperations) {
	logger := log.FromContext(ctx)

	hydrated, err := gitOperations.GetShaMetadataFromGit(ctx, sha)
	if err != nil {
		logger.Error(err, "failed to get active hydrated commit metadata", "sha", sha)
	}
	hydrated.Body = removeKnownTrailers(hydrated.Body)
	h.Active.Hydrated = hydrated

	dry, err := gitOperations.GetShaMetadataFromFile(ctx, sha, activePath)
	if err != nil {
		logger.Error(err, "failed to get active dry commit metadata", "sha", sha)
	}
	h.Active.Dry = dry
}

// populateProposedMetadata fills the proposed hydrated metadata from TrailerShaHydratedProposed.
func populateProposedMetadata(ctx context.Context, h *promoterv1alpha1.History, t map[string][]string, gitOperations *git.EnvironmentOperations) {
	proposedSha := getFirstTrailerValue(t, constants.TrailerShaHydratedProposed)
	if proposedSha == "" {
		return
	}
	hydrated, err := gitOperations.GetShaMetadataFromGit(ctx, proposedSha)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get proposed hydrated commit metadata", "sha", proposedSha)
	}
	h.Proposed.Hydrated = hydrated
}

// populatePullRequestMetadata fills the pull request fields from trailers.
func populatePullRequestMetadata(h *promoterv1alpha1.History, t map[string][]string) {
	h.PullRequest.ID = getFirstTrailerValue(t, constants.TrailerPullRequestID)
	if prURL := getFirstTrailerValue(t, constants.TrailerPullRequestUrl); isHTTPURL(prURL) {
		h.PullRequest.Url = prURL
	}
	if created := getFirstTrailerValue(t, constants.TrailerPullRequestCreationTime); created != "" {
		if parsed, err := time.Parse(time.RFC3339, created); err == nil {
			h.PullRequest.PRCreationTime = metav1.Time{Time: parsed}
		}
	}
	if merged := getFirstTrailerValue(t, constants.TrailerPullRequestMergeTime); merged != "" {
		if parsed, err := time.Parse(time.RFC3339, merged); err == nil {
			h.PullRequest.PRMergeTime = metav1.Time{Time: parsed}
		}
	}
}

// isHTTPURL reports whether s starts with http:// or https://.
func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// decodeTrailerDescription decodes a JSON-encoded commit status description trailer value.
func decodeTrailerDescription(ctx context.Context, encoded string) string {
	if encoded == "" {
		return ""
	}
	var decoded string
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		log.FromContext(ctx).Error(err, "failed to decode commit status description trailer", "value", encoded)
		return ""
	}
	return decoded
}

// statusKeysWithPrefix extracts de-duplicated commit status keys from trailer keys that start with prefix.
func statusKeysWithPrefix(trailers map[string][]string, prefix string) []string {
	keys := []string{}
	seen := map[string]struct{}{}
	for trailerKey := range trailers {
		if !strings.HasPrefix(trailerKey, prefix) {
			continue
		}
		remainder := strings.TrimPrefix(trailerKey, prefix)
		idx := strings.LastIndex(remainder, "-")
		if remainder == "" || idx < 0 {
			continue
		}
		key := remainder[:idx]
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// getCommitStatusKeysFromTrailers returns the active and proposed commit status keys named in trailers.
func getCommitStatusKeysFromTrailers(_ context.Context, trailers map[string][]string) (activeKeys []string, proposedKeys []string) {
	activeKeys = statusKeysWithPrefix(trailers, constants.TrailerCommitStatusActivePrefix)
	proposedKeys = statusKeysWithPrefix(trailers, constants.TrailerCommitStatusProposedPrefix)
	return activeKeys, proposedKeys
}

// commitStatusesFromTrailers builds commit status phases for keys from <prefix><key>-phase/-url/-description.
func commitStatusesFromTrailers(ctx context.Context, trailers map[string][]string, prefix string, keys []string) []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase {
	statuses := make([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(keys))
	for _, key := range keys {
		statusURL := getFirstTrailerValue(trailers, prefix+key+"-url")
		if statusURL != "" && !isHTTPURL(statusURL) {
			log.FromContext(ctx).Error(fmt.Errorf("invalid commit status URL %q", statusURL), "ignoring commit status URL that is not http(s)", "key", key)
			statusURL = ""
		}
		statuses = append(statuses, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
			Key:         key,
			Phase:       getFirstTrailerValue(trailers, prefix+key+"-phase"),
			Url:         statusURL,
			Description: decodeTrailerDescription(ctx, getFirstTrailerValue(trailers, prefix+key+"-description")),
		})
	}
	return statuses
}

// populateProposedCommitStatuses sets h.Proposed.CommitStatuses from the proposed commit status trailers.
func populateProposedCommitStatuses(ctx context.Context, h *promoterv1alpha1.History, activeTrailers map[string][]string) {
	_, proposedKeys := getCommitStatusKeysFromTrailers(ctx, activeTrailers)
	h.Proposed.CommitStatuses = commitStatusesFromTrailers(ctx, activeTrailers, constants.TrailerCommitStatusProposedPrefix, proposedKeys)
}

// populateActiveCommitStatuses sets h.Active.CommitStatuses from activeSnapshot, but only when the snapshot
// was taken against sha.
func populateActiveCommitStatuses(ctx context.Context, h *promoterv1alpha1.History, sha string, activeSnapshot map[string][]string) {
	h.Active.CommitStatuses = []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{}
	if getFirstTrailerValue(activeSnapshot, constants.TrailerShaHydratedActive) != sha {
		return
	}
	activeKeys, _ := getCommitStatusKeysFromTrailers(ctx, activeSnapshot)
	h.Active.CommitStatuses = commitStatusesFromTrailers(ctx, activeSnapshot, constants.TrailerCommitStatusActivePrefix, activeKeys)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ChangeTransferPolicyHistoryReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicyHistory rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicyHistory max concurrent reconciles: %w", err)
	}

	// External enqueue channel: lets the ChangeTransferPolicy controller wake this controller without
	// patching the object. Sends block when the buffer is full.
	externalEnqueueChan := make(chan event.GenericEvent, 1024)
	r.enqueueFunc = func(namespace, name string) {
		ctph := &promoterv1alpha1.ChangeTransferPolicyHistory{}
		ctph.SetNamespace(namespace)
		ctph.SetName(name)

		select {
		case externalEnqueueChan <- event.GenericEvent{Object: ctph}:
		default:
			log.FromContext(ctx).Info("ChangeTransferPolicyHistory enqueue channel is full, blocking until space is available",
				"namespace", namespace, "name", name)
			externalEnqueueChan <- event.GenericEvent{Object: ctph}
		}
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ChangeTransferPolicyHistory{},
			builder.WithPredicates(predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.AnnotationChangedPredicate{},
			))).
		Watches(&promoterv1alpha1.ChangeTransferPolicy{},
			handler.EnqueueRequestsFromMapFunc(mapCTPToChangeTransferPolicyHistories),
			builder.WithPredicates(ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate())).
		Watches(&promoterv1alpha1.RestoreActiveCommit{},
			handler.EnqueueRequestsFromMapFunc(r.mapRestoreActiveCommitToChangeTransferPolicyHistories),
			builder.WithPredicates(restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate())).
		WatchesRawSource(source.Channel(externalEnqueueChan, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// mapCTPToChangeTransferPolicyHistories maps a ChangeTransferPolicy to its ChangeTransferPolicyHistory.
func mapCTPToChangeTransferPolicyHistories(_ context.Context, obj client.Object) []reconcile.Request {
	ctp, ok := obj.(*promoterv1alpha1.ChangeTransferPolicy)
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{
		Namespace: ctp.Namespace,
		Name:      utils.GetChangeTransferPolicyHistoryName(ctp.Name),
	}}}
}

// mapRestoreActiveCommitToChangeTransferPolicyHistories maps a RestoreActiveCommit to the history of the
// ChangeTransferPolicy it selects.
func (r *ChangeTransferPolicyHistoryReconciler) mapRestoreActiveCommitToChangeTransferPolicyHistories(_ context.Context, obj client.Object) []reconcile.Request {
	rc, ok := obj.(*promoterv1alpha1.RestoreActiveCommit)
	if !ok {
		return nil
	}
	ctpName := changeTransferPolicyNameForRevert(rc)
	if ctpName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{
		Namespace: rc.Namespace,
		Name:      utils.GetChangeTransferPolicyHistoryName(ctpName),
	}}}
}

// restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate passes deletes and restore-result changes.
func restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRC, okOld := e.ObjectOld.(*promoterv1alpha1.RestoreActiveCommit)
			newRC, okNew := e.ObjectNew.(*promoterv1alpha1.RestoreActiveCommit)
			if !okOld || !okNew {
				return false
			}
			return oldRC.Status.RestoredFrom != newRC.Status.RestoredFrom
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate passes CTP updates that move the active hydrated
// sha or change the pull request.
func ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCTP, okOld := e.ObjectOld.(*promoterv1alpha1.ChangeTransferPolicy)
			newCTP, okNew := e.ObjectNew.(*promoterv1alpha1.ChangeTransferPolicy)
			if !okOld || !okNew {
				return false
			}
			if oldCTP.Status.Active.Hydrated.Sha != newCTP.Status.Active.Hydrated.Sha {
				return true
			}
			return !pullRequestCommonStatusesEqual(oldCTP.Status.PullRequest, newCTP.Status.PullRequest)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// pullRequestCommonStatusesEqual compares the pull request fields that matter for history.
func pullRequestCommonStatusesEqual(a, b *promoterv1alpha1.PullRequestCommonStatus) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID == b.ID && a.State == b.State && a.MergedTargetSha == b.MergedTargetSha
}
