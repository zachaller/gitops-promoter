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
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// lastTransitionTimeThreshold is how long after the most recent Application health transition an
// environment's aggregate is held at pending before it may be reported healthy.
const lastTransitionTimeThreshold = 5 * time.Second

// ArgoCDCommitStatusReconciler reconciles an ArgoCDCommitStatus object.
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

// branchGroup holds the Applications that deploy one environment branch.
type branchGroup struct {
	apps []*argocd.Application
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

// Reconcile aggregates the health of the selected Argo CD Applications per environment branch and
// writes one CommitStatus per branch.
func (r *ArgoCDCommitStatusReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ArgoCDCommitStatus")
	startTime := time.Now()

	var acs promoterv1alpha1.ArgoCDCommitStatus
	var previousReady *metav1.Condition
	// Status is applied via Server-Side Apply at the end of every reconcile; never write it here.
	defer utils.HandleReconciliationResult(ctx, startTime, &acs, r.localClient, r.Recorder, constants.ArgoCDCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	if err = r.localClient.Get(ctx, req.NamespacedName, &acs); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ArgoCDCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ArgoCDCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&acs)

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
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
		return ctrl.Result{}, fmt.Errorf("no Argo CD Applications found matching selector %s - check that the clusters successfully engaged", selector.String())
	}

	var ps promoterv1alpha1.PromotionStrategy
	if err = r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: acs.Spec.PromotionStrategyRef.Name}, &ps); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy object %q: %w", acs.Spec.PromotionStrategyRef.Name, err)
	}

	groups, err := groupApplications(&acs, &ps, appsByCluster)
	if err != nil {
		return ctrl.Result{}, err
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

	key := acs.Spec.CommitStatusKey() //nolint:staticcheck // SA1019: #1465 use spec.Key directly in v1.0
	var hysteresisRequeue time.Duration
	applied := make([]*promoterv1alpha1.CommitStatus, 0, len(branches))
	for _, branch := range branches {
		resolvedSha, ok := headShas[branch]
		if !ok {
			return ctrl.Result{}, fmt.Errorf("failed to resolve head sha for branch %q", branch)
		}

		phase, description, candidate := aggregateBranchPhase(groups[branch].apps, resolvedSha)
		hysteresisRequeue = max(hysteresisRequeue, candidate)

		cs, err := r.applyCommitStatus(ctx, &acs, &ps, key, branch, resolvedSha, phase, description)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update CommitStatus for branch %q: %w", branch, err)
		}
		applied = append(applied, cs)
	}

	if err = r.cleanupLegacyCommitStatuses(ctx, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clean up legacy CommitStatus resources: %w", err)
	}

	if err = utils.CleanupOrphanedCommitStatuses(ctx, r.localClient, r.Recorder, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clean up orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&acs, promoterConditions.CommitStatusesNotReady, applied...)

	requeue, err := settings.GetRequeueDuration[promoterv1alpha1.ArgoCDCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration: %w", err)
	}
	if hysteresisRequeue > 0 && hysteresisRequeue < requeue {
		requeue = hysteresisRequeue
	}

	return ctrl.Result{RequeueAfter: requeue}, nil
}

// listApplications lists the selected Applications on every cluster to search, in a stable order:
// provider clusters first, then the local cluster when local Applications are watched.
func (r *ArgoCDCommitStatusReconciler) listApplications(ctx context.Context, selector labels.Selector) ([]ApplicationsInEnvironment, error) {
	clusterNames := r.KubeConfigProvider.ListClusters()
	if r.watchLocalApplications {
		clusterNames = append(clusterNames, mcmanager.LocalCluster)
	}

	result := make([]ApplicationsInEnvironment, 0, len(clusterNames))
	for _, clusterName := range clusterNames {
		where := "on cluster " + string(clusterName)
		if clusterName == mcmanager.LocalCluster {
			where = "on the local cluster"
		}

		cl, err := r.Manager.GetCluster(ctx, clusterName)
		if err != nil {
			return nil, fmt.Errorf("failed to get cluster %q: %w", clusterName, err)
		}

		var apps argocd.ApplicationList
		if err := cl.GetClient().List(ctx, &apps, client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return nil, fmt.Errorf("failed to list Argo CD Applications %s: %w", where, err)
		}

		result = append(result, ApplicationsInEnvironment{ClusterName: string(clusterName), ApplicationList: apps})
	}
	return result, nil
}

// groupApplications validates the Applications, groups them by environment branch and rebuilds
// status.applicationsSelected.
func groupApplications(acs *promoterv1alpha1.ArgoCDCommitStatus, ps *promoterv1alpha1.PromotionStrategy, appsByCluster []ApplicationsInEnvironment) (map[string]*branchGroup, error) {
	groups := map[string]*branchGroup{}
	acs.Status.ApplicationsSelected = []promoterv1alpha1.ApplicationsSelected{}

	repoURL := ""
	first := true
	for ci := range appsByCluster {
		clusterApps := &appsByCluster[ci]
		for ai := range clusterApps.Items {
			app := &clusterApps.Items[ai]

			appRepoURL := app.GetRepoURL()
			if appRepoURL == "" {
				return nil, fmt.Errorf("application %s/%s must have either spec.sourceHydrator.drySource.repoURL or spec.source.repoURL configured", app.Namespace, app.Name)
			}
			if first {
				repoURL = appRepoURL
				first = false
			} else if appRepoURL != repoURL {
				return nil, errors.New("all applications must have the same repo configured")
			}

			environment := app.GetEnvironment()
			if environment == "" {
				return nil, fmt.Errorf("application %s/%s must have either spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision configured", app.Namespace, app.Name)
			}

			sha := ""
			if app.Status.Sync.Status == argocd.SyncStatusCodeSynced {
				// An OutOfSync revision may be a branch name rather than a SHA.
				sha = app.Status.Sync.Revision
			}

			acs.Status.ApplicationsSelected = append(acs.Status.ApplicationsSelected, promoterv1alpha1.ApplicationsSelected{
				Namespace:          app.Namespace,
				Name:               app.Name,
				Phase:              calculateApplicationPhase(app),
				Sha:                sha,
				LastTransitionTime: app.Status.Health.LastTransitionTime,
				Environment:        environment,
				ClusterName:        clusterApps.ClusterName,
			})

			group, ok := groups[environment]
			if !ok {
				group = &branchGroup{}
				groups[environment] = group
			}
			group.apps = append(group.apps, app)
		}
	}

	slices.SortStableFunc(acs.Status.ApplicationsSelected, func(a, b promoterv1alpha1.ApplicationsSelected) int {
		ai, _ := utils.GetEnvironmentByBranch(*ps, a.Environment)
		bi, _ := utils.GetEnvironmentByBranch(*ps, b.Environment)
		return cmp.Or(
			cmp.Compare(ai, bi),
			cmp.Compare(a.Namespace, b.Namespace),
			cmp.Compare(a.Name, b.Name),
		)
	})

	return groups, nil
}

// calculateApplicationPhase maps an Application's health and sync status to a commit status phase.
func calculateApplicationPhase(app *argocd.Application) promoterv1alpha1.CommitStatusPhase {
	switch {
	case app.Status.Health.Status == argocd.HealthStatusHealthy && app.Status.Sync.Status == argocd.SyncStatusCodeSynced:
		return promoterv1alpha1.CommitPhaseSuccess
	case app.Status.Health.Status == argocd.HealthStatusDegraded:
		return promoterv1alpha1.CommitPhaseFailure
	default:
		return promoterv1alpha1.CommitPhasePending
	}
}

// aggregateBranchPhase computes the phase and description of one environment branch, and the
// hysteresis requeue candidate (0 when none).
func aggregateBranchPhase(apps []*argocd.Application, resolvedSha string) (promoterv1alpha1.CommitStatusPhase, string, time.Duration) {
	healthy, degraded, pending := 0, 0, 0
	var mostRecent *metav1.Time
	for _, app := range apps {
		switch {
		case app.Status.Sync.Revision != resolvedSha:
			pending++
		default:
			switch calculateApplicationPhase(app) {
			case promoterv1alpha1.CommitPhaseSuccess:
				healthy++
			case promoterv1alpha1.CommitPhaseFailure:
				degraded++
			default:
				pending++
			}
		}

		ltt := app.Status.Health.LastTransitionTime
		if ltt != nil && (mostRecent == nil || ltt.After(mostRecent.Time)) {
			mostRecent = ltt
		}
	}

	total := len(apps)
	var phase promoterv1alpha1.CommitStatusPhase
	var description string
	switch {
	case healthy == total:
		phase = promoterv1alpha1.CommitPhaseSuccess
		description = fmt.Sprintf("%d/%d apps are healthy", healthy, total)
	case degraded == total:
		phase = promoterv1alpha1.CommitPhaseFailure
		description = fmt.Sprintf("%d/%d apps are degraded", degraded, total)
	default:
		phase = promoterv1alpha1.CommitPhasePending
		description = fmt.Sprintf("Waiting for apps to be healthy (%d healthy, %d degraded, %d pending)", healthy, degraded, pending)
	}

	var requeue time.Duration
	if mostRecent != nil {
		// metav1.Time has second precision, so assume the latest instant the transition could have happened.
		since := time.Since(mostRecent.Add(time.Second - time.Nanosecond))
		if since < lastTransitionTimeThreshold {
			phase = promoterv1alpha1.CommitPhasePending
			requeue = lastTransitionTimeThreshold - since
		}
	}

	return phase, description, requeue
}

// getHeadShas resolves the current head SHA of each branch with git ls-remote.
func (r *ArgoCDCommitStatusReconciler) getHeadShas(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus, branches []string) (map[string]string, error) {
	var ps promoterv1alpha1.PromotionStrategy
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: acs.Spec.PromotionStrategyRef.Name}, &ps); err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy object %q: %w", acs.Spec.PromotionStrategyRef.Name, err)
	}

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.localClient, r.SettingsMgr, ps.Spec.RepositoryReference, &ps)
	if err != nil {
		return nil, fmt.Errorf("failed to get ScmProvider and secret: %w", err)
	}

	repoKey := client.ObjectKey{Namespace: acs.Namespace, Name: ps.Spec.RepositoryReference.Name}
	provider, err := gitauth.CreateGitOperationsProvider(ctx, r.localClient, scmProvider, secret, repoKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create git operations provider: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.localClient, repoKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository %q: %w", repoKey.Name, err)
	}

	shas, err := git.LsRemote(ctx, provider, gitRepo, branches...)
	if err != nil {
		return nil, fmt.Errorf("failed to ls-remote branches: %w", err)
	}
	return shas, nil
}

// applyCommitStatus server-side-applies the child CommitStatus for one branch and emits a
// phase-change event when its phase changed.
func (r *ArgoCDCommitStatusReconciler) applyCommitStatus(
	ctx context.Context,
	acs *promoterv1alpha1.ArgoCDCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	key, branch, sha string,
	phase promoterv1alpha1.CommitStatusPhase,
	description string,
) (*promoterv1alpha1.CommitStatus, error) {
	name := utils.CommitStatusResourceName(ctx, acs, branch)

	renderedURL, err := renderACSURL(acs, branch)
	if err != nil {
		return nil, err
	}

	spec := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithSha(sha).
		WithName(key + "/" + branch).
		WithDescription(description).
		WithPhase(phase)
	if acs.Spec.PublishTo != nil {
		spec = spec.WithPublishTo(*acs.Spec.PublishTo)
	}
	if renderedURL != "" {
		spec = spec.WithUrl(renderedURL)
	}

	gvk := promoterv1alpha1.GroupVersion.WithKind("ArgoCDCommitStatus")
	applyConfig := acv1alpha1.CommitStatus(name, acs.Namespace).
		WithLabels(utils.CommitStatusStandardLabels(acs, branch, key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(acs.Name).
			WithUID(acs.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	previousPhase := ""
	var existing promoterv1alpha1.CommitStatus
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: name}, &existing); err == nil {
		previousPhase = string(existing.Spec.Phase)
	} else if !k8serrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get existing CommitStatus %q: %w", name, err)
	}

	cs := &promoterv1alpha1.CommitStatus{}
	cs.Name = name
	cs.Namespace = acs.Namespace
	if err := r.localClient.Patch(ctx, cs, utils.ApplyPatch{ApplyConfig: applyConfig}, client.FieldOwner(constants.ArgoCDCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus %q: %w", name, err)
	}

	emitCommitStatusPhaseChangedEvent(r.Recorder, acs, key, branch, previousPhase, string(phase))

	return cs, nil
}

// renderACSURL renders spec.url.template for a branch; it returns "" when no template is set.
func renderACSURL(acs *promoterv1alpha1.ArgoCDCommitStatus, branch string) (string, error) {
	if acs.Spec.URL.Template == "" {
		return "", nil
	}
	rendered, err := utils.RenderStringTemplate(acs.Spec.URL.Template, URLTemplateData{ArgoCDCommitStatus: *acs, Environment: branch}, acs.Spec.URL.Options...)
	if err != nil {
		return "", fmt.Errorf("failed to render URL template: %w", err)
	}
	parsed, err := url.Parse(rendered)
	if err != nil {
		return "", fmt.Errorf("failed to parse URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("URL scheme is not http or https: %s", parsed.Scheme)
	}
	return rendered, nil
}

// cleanupLegacyCommitStatuses deletes CommitStatuses created by older versions of this controller,
// which are labeled only with the default commit-status key, that this ACS controls but did not
// apply in this reconcile.
// TODO(#1460): remove once old clusters are migrated.
func (r *ArgoCDCommitStatusReconciler) cleanupLegacyCommitStatuses(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus, applied []*promoterv1alpha1.CommitStatus) error {
	logger := log.FromContext(ctx)

	appliedNames := make(map[string]bool, len(applied))
	for _, cs := range applied {
		appliedNames[cs.Name] = true
	}

	var list promoterv1alpha1.CommitStatusList
	if err := r.localClient.List(ctx, &list, client.InNamespace(acs.Namespace), client.MatchingLabels{
		promoterv1alpha1.CommitStatusLabel: promoterv1alpha1.ArgoCDCommitStatusDefaultKey,
	}); err != nil {
		return fmt.Errorf("failed to list CommitStatus resources: %w", err)
	}

	for i := range list.Items {
		cs := &list.Items[i]
		if appliedNames[cs.Name] || !metav1.IsControlledBy(cs, acs) {
			continue
		}
		logger.Info("Deleting legacy CommitStatus", "commitStatusName", cs.Name)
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
	r.localClient = mcMgr.GetLocalManager().GetClient()

	// Direct (uncached) reads: the cache is not started yet during setup.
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
		return fmt.Errorf("failed to get ArgoCDCommitStatus watchLocalApplications setting: %w", err)
	}

	options := mccontroller.Options{
		MaxConcurrentReconciles: maxConcurrentReconciles,
		RateLimiter:             rateLimiter,
		UsePriorityQueue:        ptr.To(true),
	}
	if skip := mcMgr.GetLocalManager().GetControllerOptions().SkipNameValidation; skip != nil {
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

// applicationEventHandler maps an Application event on any cluster to the first ArgoCDCommitStatus
// whose selector matches the Application's labels.
func (r *ArgoCDCommitStatusReconciler) applicationEventHandler() mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request] {
	return func(clusterName multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
			metrics.ApplicationWatchEventsHandled.Inc()
			logger := log.FromContext(ctx)

			var acsList promoterv1alpha1.ArgoCDCommitStatusList
			if err := r.localClient.List(ctx, &acsList); err != nil {
				logger.Error(err, "failed to list ArgoCDCommitStatus resources")
				return nil
			}

			appLabels := labels.Set(obj.GetLabels())
			for i := range acsList.Items {
				acs := &acsList.Items[i]
				selector, err := metav1.LabelSelectorAsSelector(acs.Spec.ApplicationSelector)
				if err != nil {
					logger.Error(err, "failed to parse ArgoCDCommitStatus application selector", "namespace", acs.Namespace, "name", acs.Name)
					continue
				}
				if selector.Matches(appLabels) {
					return []mcreconcile.Request{{
						Request:     ctrl.Request{NamespacedName: client.ObjectKeyFromObject(acs)},
						ClusterName: clusterName,
					}}
				}
			}
			return nil
		})
	}
}

// promotionStrategyEventHandler enqueues every ArgoCDCommitStatus referencing a PromotionStrategy.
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

// applicationPredicate passes creates, deletes and generic events, and updates that change the
// Application's health status, sync status, sync revision or health lastTransitionTime.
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
			return oldApp.Status.Health.Status != newApp.Status.Health.Status ||
				oldApp.Status.Sync.Status != newApp.Status.Sync.Status ||
				oldApp.Status.Sync.Revision != newApp.Status.Sync.Revision ||
				!oldApp.Status.Health.LastTransitionTime.Equal(newApp.Status.Health.LastTransitionTime)
		},
	}
}

// promotionStrategyCreatePredicate passes only create events.
func promotionStrategyCreatePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
