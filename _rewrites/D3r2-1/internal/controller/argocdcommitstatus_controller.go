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
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mccontroller "sigs.k8s.io/multicluster-runtime/pkg/controller"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
	"sigs.k8s.io/multicluster-runtime/providers/kubeconfig"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// lastTransitionTimeThreshold: an aggregate is not reported healthy until this long after the most recent
// Application health transition. Used by promotionstrategy_controller_test.go.
const lastTransitionTimeThreshold = 5 * time.Second

// ArgoCDCommitStatusReconciler reconciles an ArgoCDCommitStatus object.
// Callers set Manager, Recorder, SettingsMgr, KubeConfigProvider; the unexported fields are set in SetupWithManager.
type ArgoCDCommitStatusReconciler struct {
	Manager                mcmanager.Manager
	Recorder               events.EventRecorder
	SettingsMgr            *settings.Manager
	KubeConfigProvider     *kubeconfig.Provider
	localClient            client.Client
	watchLocalApplications bool
}

// URLTemplateData is the data passed to spec.url.template.
type URLTemplateData struct {
	ArgoCDCommitStatus promoterv1alpha1.ArgoCDCommitStatus
	Environment        string
}

// ApplicationsInEnvironment is the list of Applications found on one cluster.
type ApplicationsInEnvironment struct {
	ClusterName string
	argocd.ApplicationList
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=argocdcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=argocdcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=argocdcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=argoproj.io,resources=applications,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch

// appGroup collects the Applications deploying one environment branch.
type appGroup struct {
	apps []argocd.Application
}

// Reconcile selects the Argo CD Applications matched by the ArgoCDCommitStatus, aggregates their health per
// environment branch, and upserts one child CommitStatus per branch. The ACS status is applied by the deferred
// HandleReconciliationResult; it is never written here directly.
func (r *ArgoCDCommitStatusReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ArgoCDCommitStatus")
	startTime := time.Now()

	var acs promoterv1alpha1.ArgoCDCommitStatus
	var previousReady *metav1.Condition
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	defer func() {
		utils.HandleReconciliationResult(ctx, startTime, &acs, r.localClient, r.Recorder, constants.ArgoCDCommitStatusControllerFieldOwner, &result, &err, &previousReady)
	}()

	err = r.localClient.Get(ctx, req.NamespacedName, &acs)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ArgoCDCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ArgoCDCommitStatus %q: %w", req.Name, err)
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&acs)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	selector, err := metav1.LabelSelectorAsSelector(acs.Spec.ApplicationSelector)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to parse application selector: %w", err)
	}

	appsByCluster, err := r.listApplications(ctx, selector)
	if err != nil {
		return ctrl.Result{}, err
	}

	total := 0
	for _, a := range appsByCluster {
		total += len(a.Items)
	}
	if total == 0 {
		return ctrl.Result{}, fmt.Errorf("no Argo CD Applications found matching selector %v - check that the clusters successfully engaged", selector)
	}

	var ps promoterv1alpha1.PromotionStrategy
	err = r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: acs.Spec.PromotionStrategyRef.Name}, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy object %q: %w", acs.Spec.PromotionStrategyRef.Name, err)
	}

	groups, err := groupApplications(&acs, &ps, appsByCluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get Application: %w", err)
	}

	branches := make([]string, 0, len(groups))
	for branch := range groups {
		branches = append(branches, branch)
	}
	slices.Sort(branches)

	headShas, err := r.getHeadShas(ctx, &acs, branches)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get head shas for target branches: %w", err)
	}

	key := acs.Spec.CommitStatusKey() //nolint:staticcheck // key defaulting lives on the spec

	var requeueCandidate time.Duration
	applied := make([]*promoterv1alpha1.CommitStatus, 0, len(groups))
	for branch, group := range groups {
		resolvedSha, ok := headShas[branch]
		if !ok {
			return ctrl.Result{}, fmt.Errorf("failed to resolve target branch %q", branch)
		}

		phase, description := aggregateApplicationPhase(group.apps, resolvedSha)

		if mostRecent := mostRecentLastTransitionTime(group.apps); mostRecent != nil {
			since := time.Since(mostRecent.Add(time.Second - time.Nanosecond))
			if since < lastTransitionTimeThreshold {
				phase = promoterv1alpha1.CommitPhasePending
				requeueCandidate = max(requeueCandidate, lastTransitionTimeThreshold-since)
			}
		}

		cs, err := r.upsertCommitStatus(ctx, &acs, &ps, branch, key, resolvedSha, description, phase)
		if err != nil {
			return ctrl.Result{}, err
		}
		applied = append(applied, cs)
	}

	if err := r.cleanupLegacyCommitStatuses(ctx, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clean up legacy CommitStatus resources: %w", err)
	}

	if err := utils.CleanupOrphanedCommitStatuses(ctx, r.localClient, r.Recorder, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&acs, promoterConditions.CommitStatusesNotReady, applied...)

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ArgoCDCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration: %w", err)
	}
	if requeueCandidate > 0 && requeueCandidate < requeueDuration {
		requeueDuration = requeueCandidate
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// listApplications lists the Applications matching selector on every searched cluster: the provider clusters, then
// the local cluster when local Applications are watched.
func (r *ArgoCDCommitStatusReconciler) listApplications(ctx context.Context, selector labels.Selector) ([]ApplicationsInEnvironment, error) {
	clusterNames := []multicluster.ClusterName{}
	if r.KubeConfigProvider != nil {
		clusterNames = append(clusterNames, r.KubeConfigProvider.ListClusters()...)
	}
	if r.watchLocalApplications {
		clusterNames = append(clusterNames, mcmanager.LocalCluster)
	}

	result := make([]ApplicationsInEnvironment, 0, len(clusterNames))
	for _, clusterName := range clusterNames {
		cl, err := r.Manager.GetCluster(ctx, clusterName)
		if err != nil {
			return nil, fmt.Errorf("failed to get cluster %q: %w", clusterName, err)
		}

		var apps argocd.ApplicationList
		if err := cl.GetClient().List(ctx, &apps, client.MatchingLabelsSelector{Selector: selector}); err != nil {
			if clusterName == mcmanager.LocalCluster {
				return nil, fmt.Errorf("failed to list Argo CD Applications on the local cluster: %w", err)
			}
			return nil, fmt.Errorf("failed to list Argo CD Applications on cluster %s: %w", clusterName, err)
		}

		result = append(result, ApplicationsInEnvironment{
			ClusterName:     string(clusterName),
			ApplicationList: apps,
		})
	}
	return result, nil
}

// groupApplications groups the Applications by environment branch and rebuilds status.applicationsSelected.
func groupApplications(acs *promoterv1alpha1.ArgoCDCommitStatus, ps *promoterv1alpha1.PromotionStrategy, appsByCluster []ApplicationsInEnvironment) (map[string]*appGroup, error) {
	groups := map[string]*appGroup{}
	acs.Status.ApplicationsSelected = []promoterv1alpha1.ApplicationsSelected{}

	repo := ""
	first := true
	for _, clusterApps := range appsByCluster {
		for i := range clusterApps.Items {
			app := clusterApps.Items[i]

			repoURL := app.GetRepoURL()
			if repoURL == "" {
				return nil, fmt.Errorf("application %s/%s must have either spec.sourceHydrator.drySource.repoURL or spec.source.repoURL configured", app.Namespace, app.Name)
			}
			if first {
				repo = repoURL
				first = false
			} else if repoURL != repo {
				return nil, errors.New("all applications must have the same repo configured")
			}

			environment := app.GetEnvironment()
			if environment == "" {
				return nil, fmt.Errorf("application %s/%s must have either spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision configured", app.Namespace, app.Name)
			}

			sha := ""
			if app.Status.Sync.Status == argocd.SyncStatusCodeSynced {
				sha = app.Status.Sync.Revision
			}

			acs.Status.ApplicationsSelected = append(acs.Status.ApplicationsSelected, promoterv1alpha1.ApplicationsSelected{
				Namespace:          app.Namespace,
				Name:               app.Name,
				Phase:              calculateApplicationPhase(&app),
				Sha:                sha,
				LastTransitionTime: app.Status.Health.LastTransitionTime,
				Environment:        environment,
				ClusterName:        clusterApps.ClusterName,
			})

			group, ok := groups[environment]
			if !ok {
				group = &appGroup{}
				groups[environment] = group
			}
			group.apps = append(group.apps, app)
		}
	}

	slices.SortStableFunc(acs.Status.ApplicationsSelected, func(a, b promoterv1alpha1.ApplicationsSelected) int {
		ai, _ := utils.GetEnvironmentByBranch(ps, a.Environment)
		bi, _ := utils.GetEnvironmentByBranch(ps, b.Environment)
		if c := cmp.Compare(ai, bi); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})

	return groups, nil
}

// calculateApplicationPhase maps an Application's health and sync status to a commit status phase.
func calculateApplicationPhase(app *argocd.Application) promoterv1alpha1.CommitStatusPhase {
	if app.Status.Health.Status == argocd.HealthStatusHealthy && app.Status.Sync.Status == argocd.SyncStatusCodeSynced {
		return promoterv1alpha1.CommitPhaseSuccess
	}
	if app.Status.Health.Status == argocd.HealthStatusDegraded {
		return promoterv1alpha1.CommitPhaseFailure
	}
	return promoterv1alpha1.CommitPhasePending
}

// aggregateApplicationPhase computes the aggregate phase and description of the Applications of one branch.
func aggregateApplicationPhase(apps []argocd.Application, resolvedSha string) (promoterv1alpha1.CommitStatusPhase, string) {
	var healthy, degraded, pending int
	for i := range apps {
		app := &apps[i]
		if app.Status.Sync.Revision != resolvedSha {
			pending++
			continue
		}
		switch calculateApplicationPhase(app) {
		case promoterv1alpha1.CommitPhaseSuccess:
			healthy++
		case promoterv1alpha1.CommitPhaseFailure:
			degraded++
		default:
			pending++
		}
	}

	total := len(apps)
	switch {
	case healthy == total:
		return promoterv1alpha1.CommitPhaseSuccess, fmt.Sprintf("%d/%d apps are healthy", healthy, total)
	case degraded == total:
		return promoterv1alpha1.CommitPhaseFailure, fmt.Sprintf("%d/%d apps are degraded", degraded, total)
	default:
		return promoterv1alpha1.CommitPhasePending, fmt.Sprintf("Waiting for apps to be healthy (%d healthy, %d degraded, %d pending)", healthy, degraded, pending)
	}
}

// mostRecentLastTransitionTime returns the most recent non-nil health lastTransitionTime of the Applications.
func mostRecentLastTransitionTime(apps []argocd.Application) *time.Time {
	var mostRecent *time.Time
	for i := range apps {
		ltt := apps[i].Status.Health.LastTransitionTime
		if ltt == nil {
			continue
		}
		t := ltt.Time
		if mostRecent == nil || t.After(*mostRecent) {
			mostRecent = &t
		}
	}
	return mostRecent
}

// getHeadShas resolves the head SHA of every branch with git ls-remote.
func (r *ArgoCDCommitStatusReconciler) getHeadShas(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus, branches []string) (map[string]string, error) {
	provider, ps, err := r.getGitAuthProvider(ctx, acs)
	if err != nil {
		return nil, fmt.Errorf("failed to get git auth provider: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.localClient, client.ObjectKey{Namespace: acs.Namespace, Name: ps.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	shas, err := git.LsRemote(ctx, provider, gitRepo, branches...)
	if err != nil {
		return nil, fmt.Errorf("failed to ls-remote sha: %w", err)
	}
	return shas, nil
}

// getGitAuthProvider builds the git operations provider for the PromotionStrategy's repository.
func (r *ArgoCDCommitStatusReconciler) getGitAuthProvider(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus) (scms.GitOperationsProvider, *promoterv1alpha1.PromotionStrategy, error) {
	var ps promoterv1alpha1.PromotionStrategy
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: acs.Spec.PromotionStrategyRef.Name}, &ps); err != nil {
		return nil, nil, fmt.Errorf("failed to get PromotionStrategy object %q: %w", acs.Spec.PromotionStrategyRef.Name, err)
	}

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.localClient, r.SettingsMgr, ps.Spec.RepositoryReference, &ps)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get ScmProvider and secret: %w", err)
	}

	provider, err := gitauth.CreateGitOperationsProvider(ctx, r.localClient, scmProvider, secret, client.ObjectKey{Namespace: acs.Namespace, Name: ps.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create git operations provider: %w", err)
	}
	return provider, &ps, nil
}

// upsertCommitStatus applies the child CommitStatus for one branch and emits a phase-change event.
func (r *ArgoCDCommitStatusReconciler) upsertCommitStatus(
	ctx context.Context,
	acs *promoterv1alpha1.ArgoCDCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	branch, key, sha, description string,
	phase promoterv1alpha1.CommitStatusPhase,
) (*promoterv1alpha1.CommitStatus, error) {
	commitStatusName := utils.CommitStatusResourceName(ctx, acs, branch)

	var renderedURL string
	if acs.Spec.URL.Template != "" {
		var err error
		renderedURL, err = utils.RenderStringTemplate(acs.Spec.URL.Template, URLTemplateData{ArgoCDCommitStatus: *acs, Environment: branch}, acs.Spec.URL.Options...)
		if err != nil {
			return nil, fmt.Errorf("failed to render URL template: %w", err)
		}
		parsedURL, err := url.Parse(renderedURL)
		if err != nil {
			return nil, fmt.Errorf("failed to parse URL: %w", err)
		}
		if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
			return nil, fmt.Errorf("URL scheme is not http or https: %s", parsedURL.Scheme)
		}
	}

	// Read the existing child to find the previous phase so the phase-change event stays transition-only.
	previousPhase := ""
	var existing promoterv1alpha1.CommitStatus
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: commitStatusName}, &existing); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get CommitStatus %q: %w", commitStatusName, err)
		}
	} else {
		previousPhase = string(existing.Spec.Phase)
	}

	commitStatusSpec := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithSha(sha).
		WithName(key + "/" + branch).
		WithDescription(description).
		WithPhase(phase)
	if acs.Spec.PublishTo != nil {
		commitStatusSpec = commitStatusSpec.WithPublishTo(*acs.Spec.PublishTo)
	}
	if renderedURL != "" {
		commitStatusSpec = commitStatusSpec.WithUrl(renderedURL)
	}

	commitStatusApply := acv1alpha1.CommitStatus(commitStatusName, acs.Namespace).
		WithLabels(utils.CommitStatusStandardLabels(acs, branch, key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind("ArgoCDCommitStatus").
			WithName(acs.Name).
			WithUID(acs.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(commitStatusSpec)

	commitStatus := &promoterv1alpha1.CommitStatus{}
	commitStatus.Name = commitStatusName
	commitStatus.Namespace = acs.Namespace
	if err := r.localClient.Patch(ctx, commitStatus, utils.ApplyPatch{ApplyConfig: commitStatusApply},
		client.FieldOwner(constants.ArgoCDCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus %q: %w", commitStatusName, err)
	}

	emitCommitStatusPhaseChangedEvent(r.Recorder, acs, key, branch, previousPhase, string(phase))

	return commitStatus, nil
}

// cleanupLegacyCommitStatuses deletes CommitStatuses controlled by this ACS that still carry only the legacy
// commit-status=argocd-health label and were not applied in this reconcile.
func (r *ArgoCDCommitStatusReconciler) cleanupLegacyCommitStatuses(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus, applied []*promoterv1alpha1.CommitStatus) error {
	logger := log.FromContext(ctx)

	appliedNames := make(map[string]bool, len(applied))
	for _, cs := range applied {
		if cs != nil {
			appliedNames[cs.Name] = true
		}
	}

	var list promoterv1alpha1.CommitStatusList
	if err := r.localClient.List(ctx, &list,
		client.InNamespace(acs.Namespace),
		client.MatchingLabels{promoterv1alpha1.CommitStatusLabel: promoterv1alpha1.ArgoCDCommitStatusDefaultKey},
	); err != nil {
		return fmt.Errorf("failed to list CommitStatus resources: %w", err)
	}

	for i := range list.Items {
		cs := &list.Items[i]
		if appliedNames[cs.Name] {
			continue
		}
		if !metav1.IsControlledBy(cs, acs) {
			continue
		}

		logger.Info("Deleting legacy CommitStatus", "commitStatusName", cs.Name, "parent", acs.Name)
		if err := r.localClient.Delete(ctx, cs); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to delete legacy CommitStatus %q: %w", cs.Name, err)
		}

		r.Recorder.Eventf(acs, nil, "Normal", constants.OrphanedCommitStatusDeletedReason, "CleaningOrphanedResources", constants.OrphanedCommitStatusDeletedMessage, cs.Name)
	}
	return nil
}

// SetupWithManager registers the controller on the multicluster manager.
func (r *ArgoCDCommitStatusReconciler) SetupWithManager(ctx context.Context, mcMgr mcmanager.Manager) error {
	localManager := mcMgr.GetLocalManager()
	r.localClient = localManager.GetClient()

	// CleanupOrphanedCommitStatuses lists CommitStatuses by their controller owner.
	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, localManager.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{}); err != nil {
		return fmt.Errorf("ArgoCDCommitStatus controller: %w", err)
	}

	// Use Direct methods to read configuration from the API server without cache during setup.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ArgoCDCommitStatusConfiguration, mcreconcile.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ArgoCDCommitStatus rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ArgoCDCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ArgoCDCommitStatus max concurrent reconciles: %w", err)
	}

	r.watchLocalApplications, err = r.SettingsMgr.GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect(ctx)
	if err != nil {
		return fmt.Errorf("failed to get ArgoCDCommitStatus watch local applications setting: %w", err)
	}

	options := mccontroller.Options{
		MaxConcurrentReconciles: maxConcurrentReconciles,
		RateLimiter:             rateLimiter,
		UsePriorityQueue:        ptr.To(true),
	}
	if skip := localManager.GetControllerOptions().SkipNameValidation; skip != nil {
		options.SkipNameValidation = ptr.To(*skip)
	}

	err = mcbuilder.ControllerManagedBy(mcMgr).
		For(&promoterv1alpha1.ArgoCDCommitStatus{},
			mcbuilder.WithEngageWithLocalCluster(true),
			mcbuilder.WithEngageWithProviderClusters(false),
			mcbuilder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&argocd.Application{}, r.applicationEventHandler(),
			mcbuilder.WithEngageWithLocalCluster(r.watchLocalApplications),
			mcbuilder.WithEngageWithProviderClusters(true),
			mcbuilder.WithPredicates(applicationPredicate())).
		Watches(&promoterv1alpha1.PromotionStrategy{}, r.promotionStrategyEventHandler(),
			mcbuilder.WithEngageWithLocalCluster(true),
			mcbuilder.WithEngageWithProviderClusters(false),
			mcbuilder.WithPredicates(promotionStrategyCreatePredicate())).
		WithOptions(options).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// applicationEventHandler enqueues every ArgoCDCommitStatus whose application selector matches the labels of the
// Application in the event, tagged with the cluster the event came from.
func (r *ArgoCDCommitStatusReconciler) applicationEventHandler() mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request] {
	return func(clusterName multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
			logger := log.FromContext(ctx)
			metrics.ApplicationWatchEventsHandled.Inc()

			var acsList promoterv1alpha1.ArgoCDCommitStatusList
			if err := r.localClient.List(ctx, &acsList, client.UnsafeDisableDeepCopy, client.DisableReadYourWritesConsistency); err != nil {
				logger.Error(err, "failed to list ArgoCDCommitStatus objects")
				return nil
			}

			appLabels := labels.Set(obj.GetLabels())
			requests := []mcreconcile.Request{}
			for i := range acsList.Items {
				acs := &acsList.Items[i]
				selector, err := metav1.LabelSelectorAsSelector(acs.Spec.ApplicationSelector)
				if err != nil {
					logger.Error(err, "failed to parse application selector", "argoCDCommitStatus", client.ObjectKeyFromObject(acs))
					continue
				}
				if !selector.Matches(appLabels) {
					continue
				}
				requests = append(requests, mcreconcile.Request{
					Request:     reconcile.Request{NamespacedName: client.ObjectKeyFromObject(acs)},
					ClusterName: clusterName,
				})
			}
			return requests
		})
	}
}

// promotionStrategyEventHandler enqueues every ArgoCDCommitStatus referencing the PromotionStrategy in the event.
func (r *ArgoCDCommitStatusReconciler) promotionStrategyEventHandler() mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request] {
	return func(_ multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
			ps, ok := obj.(*promoterv1alpha1.PromotionStrategy)
			if !ok {
				return nil
			}
			reqs := EnqueueCommitStatusGatesForPromotionStrategy[promoterv1alpha1.ArgoCDCommitStatusList](ctx, r.localClient, ps)
			out := make([]mcreconcile.Request, 0, len(reqs))
			for _, req := range reqs {
				out = append(out, mcreconcile.Request{Request: req})
			}
			return out
		})
	}
}

// applicationPredicate passes creates, deletes and generic events, and updates that change the health status,
// sync status, sync revision or health lastTransitionTime of an Application.
func applicationPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldApp, okOld := e.ObjectOld.(*argocd.Application)
			newApp, okNew := e.ObjectNew.(*argocd.Application)
			if !okOld || !okNew {
				return true
			}
			if oldApp.Status.Health.Status != newApp.Status.Health.Status {
				return true
			}
			if oldApp.Status.Sync.Status != newApp.Status.Sync.Status {
				return true
			}
			if oldApp.Status.Sync.Revision != newApp.Status.Sync.Revision {
				return true
			}
			oldLTT := oldApp.Status.Health.LastTransitionTime
			newLTT := newApp.Status.Health.LastTransitionTime
			if (oldLTT == nil) != (newLTT == nil) {
				return true
			}
			if oldLTT != nil && !oldLTT.Equal(newLTT) {
				return true
			}
			return false
		},
	}
}

// promotionStrategyCreatePredicate passes only PromotionStrategy create events.
func promotionStrategyCreatePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
