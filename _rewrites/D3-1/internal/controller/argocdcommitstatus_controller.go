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
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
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
	"sigs.k8s.io/multicluster-runtime/pkg/builder"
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

// lastTransitionTimeThreshold is how long after the most recent Application health transition an aggregate
// may be reported healthy. Until then the aggregate phase is held at pending.
const lastTransitionTimeThreshold = 5 * time.Second

// ArgoCDCommitStatusReconciler reconciles an ArgoCDCommitStatus object.
type ArgoCDCommitStatusReconciler struct {
	Manager            mcmanager.Manager
	Recorder           events.EventRecorder
	SettingsMgr        *settings.Manager
	KubeConfigProvider *kubeconfig.Provider

	// localClient is the client of the local (host) cluster; set in SetupWithManager.
	localClient client.Client
	// watchLocalApplications controls whether Applications on the local cluster are watched and selected.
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

// Reconcile aggregates the health of the selected Argo CD Applications per environment branch and writes one
// CommitStatus per branch.
func (r *ArgoCDCommitStatusReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ArgoCDCommitStatus", "name", req.Name, "namespace", req.Namespace, "cluster", req.ClusterName)
	startTime := time.Now()

	var acs promoterv1alpha1.ArgoCDCommitStatus
	// The status is applied with Server-Side Apply by this deferred call; never write status manually.
	var previousReady *metav1.Condition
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
	psKey := client.ObjectKey{Namespace: acs.Namespace, Name: acs.Spec.PromotionStrategyRef.Name}
	if err = r.localClient.Get(ctx, psKey, &ps); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy object %q: %w", psKey.Name, err)
	}

	groups, err := groupApplications(&acs, &ps, appsByCluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	branches := make([]string, 0, len(groups))
	for branch := range groups {
		branches = append(branches, branch)
	}
	sort.Strings(branches)

	headShas, err := r.getHeadShas(ctx, &acs, &ps, branches)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get head shas for target branches %v: %w", branches, err)
	}

	key := acs.Spec.CommitStatusKey()
	var hysteresisRequeue time.Duration
	applied := make([]*promoterv1alpha1.CommitStatus, 0, len(branches))
	for _, branch := range branches {
		resolvedSha, ok := headShas[branch]
		if !ok || resolvedSha == "" {
			return ctrl.Result{}, fmt.Errorf("head sha not found for target branch %q", branch)
		}

		phase, description, requeueIn := aggregateApplications(groups[branch], resolvedSha)
		if requeueIn > hysteresisRequeue {
			hysteresisRequeue = requeueIn
		}

		cs, err := r.applyCommitStatus(ctx, &acs, &ps, key, branch, resolvedSha, phase, description)
		if err != nil {
			return ctrl.Result{}, err
		}
		applied = append(applied, cs)
	}

	if err = r.cleanupLegacyCommitStatuses(ctx, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup legacy CommitStatus resources: %w", err)
	}
	if err = utils.CleanupOrphanedCommitStatuses(ctx, r.localClient, r.Recorder, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&acs, promoterConditions.CommitStatusesNotReady, applied...)

	requeueAfter, err := settings.GetRequeueDuration[promoterv1alpha1.ArgoCDCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration: %w", err)
	}
	if hysteresisRequeue > 0 && hysteresisRequeue < requeueAfter {
		requeueAfter = hysteresisRequeue
	}

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// listApplications lists the Applications matching selector on every searched cluster: the provider's clusters,
// then the local cluster when local Applications are watched.
func (r *ArgoCDCommitStatusReconciler) listApplications(ctx context.Context, selector labels.Selector) ([]ApplicationsInEnvironment, error) {
	clusterNames := r.KubeConfigProvider.ListClusters()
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
		if err := cl.GetClient().List(ctx, &apps, &client.ListOptions{LabelSelector: selector}); err != nil {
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

// groupApplications validates the selected Applications, rebuilds status.applicationsSelected and returns the
// Applications grouped by environment branch.
func groupApplications(acs *promoterv1alpha1.ArgoCDCommitStatus, ps *promoterv1alpha1.PromotionStrategy, appsByCluster []ApplicationsInEnvironment) (map[string][]*argocd.Application, error) {
	groups := map[string][]*argocd.Application{}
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

			groups[environment] = append(groups[environment], app)
		}
	}

	slices.SortStableFunc(acs.Status.ApplicationsSelected, func(a, b promoterv1alpha1.ApplicationsSelected) int {
		ai, _ := utils.GetEnvironmentByBranch(*ps, a.Environment)
		bi, _ := utils.GetEnvironmentByBranch(*ps, b.Environment)
		if ai != bi {
			return ai - bi
		}
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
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

// aggregateApplications computes the phase and description of one environment's Applications at resolvedSha,
// applying the health-transition hysteresis. It returns a positive requeue delay when the hysteresis held the phase.
func aggregateApplications(apps []*argocd.Application, resolvedSha string) (promoterv1alpha1.CommitStatusPhase, string, time.Duration) {
	var healthy, degraded, pending int
	var latest *metav1.Time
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

		if t := app.Status.Health.LastTransitionTime; t != nil {
			if latest == nil || t.After(latest.Time) {
				latest = t
			}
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

	var requeueIn time.Duration
	if latest != nil {
		// metav1.Time has second precision; assume the latest possible instant of that second.
		since := time.Since(latest.Add(time.Second - time.Nanosecond))
		if since < lastTransitionTimeThreshold {
			phase = promoterv1alpha1.CommitPhasePending
			requeueIn = lastTransitionTimeThreshold - since
		}
	}

	return phase, description, requeueIn
}

// getHeadShas resolves the current head SHA of each branch with git ls-remote.
func (r *ArgoCDCommitStatusReconciler) getHeadShas(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus, ps *promoterv1alpha1.PromotionStrategy, branches []string) (map[string]string, error) {
	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.localClient, r.SettingsMgr, ps.Spec.RepositoryReference, ps)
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
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	shas, err := git.LsRemote(ctx, provider, gitRepo, branches...)
	if err != nil {
		return nil, fmt.Errorf("failed to ls-remote: %w", err)
	}
	return shas, nil
}

// renderURL renders spec.url.template for the given branch. It returns "" when no template is configured.
func renderURL(acs *promoterv1alpha1.ArgoCDCommitStatus, branch string) (string, error) {
	if acs.Spec.URL.Template == "" {
		return "", nil
	}
	rendered, err := utils.RenderStringTemplate(acs.Spec.URL.Template, URLTemplateData{ArgoCDCommitStatus: *acs, Environment: branch}, acs.Spec.URL.Options...)
	if err != nil {
		return "", fmt.Errorf("failed to render URL template: %w", err)
	}
	u, err := url.Parse(rendered)
	if err != nil {
		return "", fmt.Errorf("failed to parse URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("URL scheme is not http or https: %s", u.Scheme)
	}
	return rendered, nil
}

// applyCommitStatus server-side applies the child CommitStatus for a branch and emits a phase-change event.
func (r *ArgoCDCommitStatusReconciler) applyCommitStatus(
	ctx context.Context,
	acs *promoterv1alpha1.ArgoCDCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	key, branch, sha string,
	phase promoterv1alpha1.CommitStatusPhase,
	description string,
) (*promoterv1alpha1.CommitStatus, error) {
	renderedURL, err := renderURL(acs, branch)
	if err != nil {
		return nil, fmt.Errorf("failed to generate URL for environment %q: %w", branch, err)
	}

	name := utils.CommitStatusResourceName(ctx, acs, branch)

	previousPhase := ""
	var existing promoterv1alpha1.CommitStatus
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: name}, &existing); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get existing CommitStatus %q: %w", name, err)
		}
	} else {
		previousPhase = string(existing.Spec.Phase)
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

	apply := acv1alpha1.CommitStatus(name, acs.Namespace).
		WithLabels(utils.CommitStatusStandardLabels(acs, branch, key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind("ArgoCDCommitStatus").
			WithName(acs.Name).
			WithUID(acs.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	cs := &promoterv1alpha1.CommitStatus{}
	cs.Name = name
	cs.Namespace = acs.Namespace
	if err := r.localClient.Patch(ctx, cs, utils.ApplyPatch{ApplyConfig: apply}, client.FieldOwner(constants.ArgoCDCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus for environment %q: %w", branch, err)
	}

	emitCommitStatusPhaseChangedEvent(r.Recorder, acs, key, branch, previousPhase, string(phase))

	return cs, nil
}

// cleanupLegacyCommitStatuses deletes CommitStatuses controlled by this ACS that carry only the legacy
// commit-status label and were not applied in this reconcile.
// TODO(#1460): remove once old clusters are migrated.
func (r *ArgoCDCommitStatusReconciler) cleanupLegacyCommitStatuses(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus, applied []*promoterv1alpha1.CommitStatus) error {
	logger := log.FromContext(ctx)

	appliedNames := make(map[string]bool, len(applied))
	for _, cs := range applied {
		if cs != nil {
			appliedNames[cs.Name] = true
		}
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

// SetupWithManager sets up the controller with the multicluster Manager.
func (r *ArgoCDCommitStatusReconciler) SetupWithManager(ctx context.Context, mcMgr mcmanager.Manager) error {
	r.localClient = mcMgr.GetLocalManager().GetClient()

	// Use Direct methods: the cache is not started during setup.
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

	err = builder.ControllerManagedBy(mcMgr).
		For(&promoterv1alpha1.ArgoCDCommitStatus{},
			builder.WithEngageWithLocalCluster(true),
			builder.WithEngageWithProviderClusters(false),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(&argocd.Application{}, r.applicationEventHandler(),
			builder.WithEngageWithLocalCluster(r.watchLocalApplications),
			builder.WithEngageWithProviderClusters(true),
			builder.WithPredicates(applicationPredicate()),
		).
		Watches(&promoterv1alpha1.PromotionStrategy{}, r.promotionStrategyEventHandler(),
			builder.WithEngageWithLocalCluster(true),
			builder.WithEngageWithProviderClusters(false),
			builder.WithPredicates(promotionStrategyCreatePredicate()),
		).
		WithOptions(options).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// applicationEventHandler maps an Application event on any cluster to the first ArgoCDCommitStatus whose
// selector matches the Application's labels.
func (r *ArgoCDCommitStatusReconciler) applicationEventHandler() mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request] {
	return func(clusterName multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
			metrics.ApplicationWatchEventsHandled.Inc()
			logger := log.FromContext(ctx)

			var acsList promoterv1alpha1.ArgoCDCommitStatusList
			if err := r.localClient.List(ctx, &acsList); err != nil {
				logger.Error(err, "failed to list ArgoCDCommitStatus objects")
				return nil
			}

			appLabels := labels.Set(obj.GetLabels())
			for i := range acsList.Items {
				acs := &acsList.Items[i]
				selector, err := metav1.LabelSelectorAsSelector(acs.Spec.ApplicationSelector)
				if err != nil {
					logger.Error(err, "failed to parse ArgoCDCommitStatus application selector", "argoCDCommitStatus", client.ObjectKeyFromObject(acs))
					continue
				}
				if selector.Matches(appLabels) {
					return []mcreconcile.Request{{
						Request:     reconcile.Request{NamespacedName: client.ObjectKeyFromObject(acs)},
						ClusterName: clusterName,
					}}
				}
			}
			return nil
		})
	}
}

// promotionStrategyEventHandler enqueues the ArgoCDCommitStatuses that reference a PromotionStrategy.
func (r *ArgoCDCommitStatusReconciler) promotionStrategyEventHandler() mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request] {
	return mchandler.TypedEnqueueRequestsFromMapFunc[client.Object, mcreconcile.Request](func(ctx context.Context, obj client.Object) []mcreconcile.Request {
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

// applicationPredicate passes creates, deletes and generic events, and updates that change health status,
// sync status, sync revision or health lastTransitionTime.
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
				!lastTransitionTimeEqual(oldApp.Status.Health.LastTransitionTime, newApp.Status.Health.LastTransitionTime)
		},
	}
}

// lastTransitionTimeEqual compares two optional health transition times.
func lastTransitionTimeEqual(a, b *metav1.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(b)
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
