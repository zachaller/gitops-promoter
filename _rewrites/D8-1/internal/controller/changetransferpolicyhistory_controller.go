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

// ChangeTransferPolicyHistoryReconciler reconciles a ChangeTransferPolicyHistory object. It rebuilds
// status.history from the active branch's first-parent history and its promotion-history git notes.
type ChangeTransferPolicyHistoryReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	// enqueueFunc is set by SetupWithManager and returned by GetEnqueueFunc.
	enqueueFunc CTPHEnqueueFunc
}

// GetEnqueueFunc returns the function other controllers use to enqueue a ChangeTransferPolicyHistory
// reconcile. It is only set after SetupWithManager has run.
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

// Reconcile rebuilds the promotion history of a ChangeTransferPolicyHistory from git.
func (r *ChangeTransferPolicyHistoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ChangeTransferPolicyHistory")
	startTime := time.Now()

	var ctph promoterv1alpha1.ChangeTransferPolicyHistory
	// Status is written via Server-Side Apply by HandleReconciliationResult. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &ctph, r.Client, r.Recorder, constants.ChangeTransferPolicyHistoryControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &ctph, &client.GetOptions{}); err != nil {
		if k8s_errors.IsNotFound(err) {
			logger.Info("ChangeTransferPolicyHistory not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ChangeTransferPolicyHistory: %w", err)
	}

	previousReady = utils.RemoveReadyCondition(&ctph)

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}

	repoName := ctph.Spec.RepositoryReference.Name
	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctph.Spec.RepositoryReference, &ctph)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", repoName, err)
	}

	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctph.Namespace, Name: repoName})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: ctph.Namespace, Name: repoName})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	// A clone identity of its own, so this controller's git work never contends with the CTP's clone.
	gitOperations := git.NewEnvironmentOperations(gitRepo, gitAuthProvider, ctph.Namespace+"/"+ctph.Name)

	if err = gitOperations.CloneRepo(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clone repo %q: %w", repoName, err)
	}

	activeBranch := ctph.Spec.ActiveBranch
	if snapErr := gitOperations.SnapshotRemoteRefs(ctx, activeBranch); snapErr != nil {
		logger.V(4).Info("failed to snapshot remote refs, falling back to per-ref probes", "error", snapErr)
	}

	lastSeen := ""
	if len(ctph.Status.History) > 0 {
		lastSeen = ctph.Status.History[0].Active.Hydrated.Sha
	}
	activeSha, err := gitOperations.GetBranchSha(ctx, activeBranch, lastSeen)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get SHA for active branch %q: %w", activeBranch, err)
	}

	if shouldSkipHistoryRecalculation(ctph.Status.History, activeSha) {
		notesMatch, matchErr := gitOperations.PromotionHistoryNotesMatchSnapshot(ctx)
		if matchErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to compare promotion-history notes ref: %w", matchErr)
		}
		if notesMatch {
			logger.V(4).Info("Active branch and promotion-history notes unchanged, skipping history recalculation", "activeSha", activeSha)
			return ctrl.Result{RequeueAfter: requeueDuration}, nil
		}
	}

	history, err := calculateHistory(ctx, activeBranch, ctph.Spec.ActivePath, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to calculate history for active branch %q: %w", activeBranch, err)
	}
	ctph.Status.History = history

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// shouldSkipHistoryRecalculation reports whether the newest history entry already describes activeSha as a
// merged pull request, so the history can only have changed if the promotion-history notes moved.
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

// historyTrailers returns the promotion-history note of sha when it has at least one entry, otherwise the
// commit message trailers. A note read error is logged and falls back to the commit message.
func historyTrailers(ctx context.Context, sha string, gitOperations *git.EnvironmentOperations) (map[string][]string, error) {
	note, err := gitOperations.GetHistoryNote(ctx, sha)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to read promotion-history note, falling back to commit message trailers", "sha", sha)
	} else if len(note) > 0 {
		return note, nil
	}
	trailers, err := gitOperations.GetTrailers(ctx, sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get trailers for SHA %q: %w", sha, err)
	}
	return trailers, nil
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
		t, tErr := gitOperations.GetTrailers(ctx, sha)
		if tErr != nil {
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
		entry, entryErr := buildHistoryEntry(ctx, sha, activePath, snapshots[sha], gitOperations)
		if entryErr != nil {
			logger.Error(entryErr, "failed to build history entry, skipping", "sha", sha)
			continue
		}
		history = append(history, entry)
	}
	return history, nil
}

// activeSnapshotsByHydratedSha indexes the active snapshots found in the history trailers of shas (newest
// first) by the commit each snapshot was taken against. The newest snapshot naming a commit wins. Restore notes
// are copies of an earlier snapshot and are ignored.
func activeSnapshotsByHydratedSha(ctx context.Context, shas []string, gitOperations *git.EnvironmentOperations) map[string]map[string][]string {
	logger := log.FromContext(ctx)
	index := make(map[string]map[string][]string, len(shas))
	for _, sha := range shas {
		t, err := historyTrailers(ctx, sha, gitOperations)
		if err != nil {
			logger.V(4).Info("failed to read history trailers for active snapshot, skipping", "sha", sha, "error", err)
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

// buildHistoryEntry builds the history entry of one active-branch commit.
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
		if parsed, parseErr := time.Parse(time.RFC3339, unblocked); parseErr == nil {
			entry.RestoreUnblockedAt = &metav1.Time{Time: parsed}
		}
	}

	// The promotion-history note lives on the merged target commit itself.
	entry.PullRequest.MergedTargetSha = sha

	return entry, nil
}

// populateActiveMetadata fills the active hydrated and dry metadata of the entry.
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
		logger.Error(err, "failed to get active dry commit metadata", "sha", sha, "activePath", activePath)
	}
	h.Active.Dry = dry
}

// populateProposedMetadata fills the proposed hydrated metadata of the entry from the commit its trailers name.
func populateProposedMetadata(ctx context.Context, h *promoterv1alpha1.History, t map[string][]string, gitOperations *git.EnvironmentOperations) {
	proposedSha := getFirstTrailerValue(t, constants.TrailerShaHydratedProposed)
	if proposedSha == "" {
		return
	}
	proposed, err := gitOperations.GetShaMetadataFromGit(ctx, proposedSha)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get proposed hydrated commit metadata", "sha", proposedSha)
	}
	h.Proposed.Hydrated = proposed
}

// populatePullRequestMetadata fills the pull request fields of the entry from its trailers.
func populatePullRequestMetadata(h *promoterv1alpha1.History, t map[string][]string) {
	h.PullRequest.ID = getFirstTrailerValue(t, constants.TrailerPullRequestID)

	if url := getFirstTrailerValue(t, constants.TrailerPullRequestUrl); isHTTPURL(url) {
		h.PullRequest.Url = url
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

// decodeTrailerDescription decodes a JSON-encoded commit status description trailer value. Empty or
// malformed values decode to "".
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

// getCommitStatusKeysFromTrailers returns the de-duplicated active and proposed commit status keys named by
// the trailers. Both results are non-nil.
func getCommitStatusKeysFromTrailers(ctx context.Context, trailers map[string][]string) (activeKeys []string, proposedKeys []string) {
	activeSeen := map[string]struct{}{}
	proposedSeen := map[string]struct{}{}
	activeKeys = []string{}
	proposedKeys = []string{}

	for trailerKey := range trailers {
		switch {
		case strings.HasPrefix(trailerKey, constants.TrailerCommitStatusActivePrefix):
			if key, ok := commitStatusKeyFromRemainder(strings.TrimPrefix(trailerKey, constants.TrailerCommitStatusActivePrefix)); ok {
				if _, dup := activeSeen[key]; !dup {
					activeSeen[key] = struct{}{}
					activeKeys = append(activeKeys, key)
				}
			}
		case strings.HasPrefix(trailerKey, constants.TrailerCommitStatusProposedPrefix):
			if key, ok := commitStatusKeyFromRemainder(strings.TrimPrefix(trailerKey, constants.TrailerCommitStatusProposedPrefix)); ok {
				if _, dup := proposedSeen[key]; !dup {
					proposedSeen[key] = struct{}{}
					proposedKeys = append(proposedKeys, key)
				}
			}
		}
	}

	log.FromContext(ctx).V(4).Info("Extracted commit status keys from trailers", "activeKeys", activeKeys, "proposedKeys", proposedKeys)
	return activeKeys, proposedKeys
}

// commitStatusKeyFromRemainder strips the last '-'-separated segment (phase, url, description) from a trailer
// key remainder. It reports false for an empty remainder or one without '-'.
func commitStatusKeyFromRemainder(remainder string) (string, bool) {
	if remainder == "" {
		return "", false
	}
	idx := strings.LastIndex(remainder, "-")
	if idx < 0 {
		return "", false
	}
	return remainder[:idx], true
}

// commitStatusPhaseFromTrailers builds one commit status phase from the <prefix><key>-phase, -url and
// -description trailers.
func commitStatusPhaseFromTrailers(ctx context.Context, trailers map[string][]string, prefix, key string) promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase {
	url := getFirstTrailerValue(trailers, prefix+key+"-url")
	if url != "" && !isHTTPURL(url) {
		log.FromContext(ctx).Error(fmt.Errorf("invalid commit status URL %q", url), "ignoring commit status URL that is not http(s)", "key", key)
		url = ""
	}
	return promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
		Key:         key,
		Phase:       getFirstTrailerValue(trailers, prefix+key+"-phase"),
		Url:         url,
		Description: decodeTrailerDescription(ctx, getFirstTrailerValue(trailers, prefix+key+"-description")),
	}
}

// populateProposedCommitStatuses sets the proposed commit statuses of h from the proposed status trailers.
func populateProposedCommitStatuses(ctx context.Context, h *promoterv1alpha1.History, activeTrailers map[string][]string) {
	_, proposedKeys := getCommitStatusKeysFromTrailers(ctx, activeTrailers)
	h.Proposed.CommitStatuses = make([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(proposedKeys))
	for _, key := range proposedKeys {
		h.Proposed.CommitStatuses = append(h.Proposed.CommitStatuses,
			commitStatusPhaseFromTrailers(ctx, activeTrailers, constants.TrailerCommitStatusProposedPrefix, key))
	}
}

// populateActiveCommitStatuses sets the active commit statuses of h from activeSnapshot, but only when the
// snapshot was taken against sha.
func populateActiveCommitStatuses(ctx context.Context, h *promoterv1alpha1.History, sha string, activeSnapshot map[string][]string) {
	h.Active.CommitStatuses = []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{}
	if getFirstTrailerValue(activeSnapshot, constants.TrailerShaHydratedActive) != sha {
		return
	}
	activeKeys, _ := getCommitStatusKeysFromTrailers(ctx, activeSnapshot)
	for _, key := range activeKeys {
		h.Active.CommitStatuses = append(h.Active.CommitStatuses,
			commitStatusPhaseFromTrailers(ctx, activeSnapshot, constants.TrailerCommitStatusActivePrefix, key))
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ChangeTransferPolicyHistoryReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The cache is not started during setup, so read configuration directly from the API server.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicyHistory rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicyHistory max concurrent reconciles: %w", err)
	}

	// External enqueue requests (e.g. from the ChangeTransferPolicy controller after it writes a
	// promotion-history note) arrive on this channel as bare objects carrying only namespace/name.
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

// mapCTPToChangeTransferPolicyHistories maps a ChangeTransferPolicy to the ChangeTransferPolicyHistory it owns.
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

// mapRestoreActiveCommitToChangeTransferPolicyHistories maps a RestoreActiveCommit to the
// ChangeTransferPolicyHistory of the ChangeTransferPolicy it selects. It reads no reconciler fields.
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

// restoreActiveCommitEnqueuesChangeTransferPolicyHistoryPredicate passes deletes and updates that change
// status.restoredFrom.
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

// ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate passes ChangeTransferPolicy updates that change the
// active hydrated sha or the pull request identity/state.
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

// pullRequestCommonStatusesEqual compares the pull request fields that affect history: ID, State and
// MergedTargetSha. Nil equals only nil.
func pullRequestCommonStatusesEqual(a, b *promoterv1alpha1.PullRequestCommonStatus) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID == b.ID && a.State == b.State && a.MergedTargetSha == b.MergedTargetSha
}
