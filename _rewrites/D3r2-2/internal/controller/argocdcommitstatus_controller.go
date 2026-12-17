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
	"github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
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

// Reconcile selects the Argo CD Applications matching the ArgoCDCommitStatus, groups them by environment
// branch, and writes one CommitStatus per branch aggregating the health of that branch's Applications.
func (r *ArgoCDCommitStatusReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ArgoCDCommitStatus", "name", req.Name, "namespace", req.Namespace, "cluster", req.ClusterName)
	startTime := time.Now()

	var acs promoterv1alpha1.ArgoCDCommitStatus
	// Status is server-side applied at the end of the reconcile by HandleReconciliationResult. Never write it here.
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
	for _, apps := range appsByCluster {
		total += len(apps.Items)
	}
	if total == 0 {
		return ctrl.Result{}, fmt.Errorf("no Argo CD Applications found matching selector %v - check that the clusters successfully engaged", selector)
	}

	var ps promoterv1alpha1.PromotionStrategy
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: acs.Spec.PromotionStrategyRef.Name}, &ps); err != nil {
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
	sort.Strings(branches)

	headShas, err := r.getHeadShas(ctx, &acs, branches)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get head shas for target branches: %w", err)
	}

	key := acs.Spec.CommitStatusKey()
	var requeueCandidate time.Duration
	applied := make([]*promoterv1alpha1.CommitStatus, 0, len(branches))
	for _, branch := range branches {
		resolvedSha, ok := headShas[branch]
		if !ok {
			return ctrl.Result{}, fmt.Errorf("failed to resolve target branch %q", branch)
		}

		phase, description := aggregatePhase(groups[branch], resolvedSha)

		if latest := latestHealthTransition(groups[branch]); latest != nil {
			since := time.Since(latest.Add(time.Second - time.Nanosecond))
			if since < lastTransitionTimeThreshold {
				phase = promoterv1alpha1.CommitPhasePending
				requeueCandidate = max(requeueCandidate, lastTransitionTimeThreshold-since)
			}
		}

		cs, err := r.upsertCommitStatus(ctx, &acs, &ps, branch, key, resolvedSha, description, phase)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to upsert CommitStatus for branch %q: %w", branch, err)
		}
		applied = append(applied, cs)
	}

	if err := r.cleanupLegacyCommitStatuses(ctx, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clean up legacy CommitStatus resources: %w", err)
	}

	if err := utils.CleanupOrphanedCommitStatuses(ctx, r.localClient, r.Recorder, &acs, applied); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clean up orphaned CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(&acs, conditions.CommitStatusesNotReady, applied...)

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ArgoCDCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration for ArgoCDCommitStatus %q: %w", acs.Name, err)
	}
	if requeueCandidate > 0 && requeueCandidate < requeueDuration {
		requeueDuration = requeueCandidate
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// listApplications lists the Applications matching selector on every searched cluster: the provider clusters,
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
				return nil, fmt.Errorf("failed to list Applications on the local cluster: %w", err)
			}
			return nil, fmt.Errorf("failed to list Applications on cluster %s: %w", clusterName, err)
		}

		result = append(result, ApplicationsInEnvironment{
			ClusterName:     string(clusterName),
			ApplicationList: apps,
		})
	}
	return result, nil
}

// groupApplications validates the Applications, rebuilds status.applicationsSelected, and groups the Applications
// by their environment branch.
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
		ai, _ := utils.GetEnvironmentByBranch(ps, a.Environment)
		bi, _ := utils.GetEnvironmentByBranch(ps, b.Environment)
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

// calculateApplicationPhase returns success when the Application is Healthy and Synced, failure when it is
// Degraded, and pending otherwise.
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

// aggregatePhase computes the phase and description of one environment branch from its Applications.
func aggregatePhase(apps []*argocd.Application, resolvedSha string) (promoterv1alpha1.CommitStatusPhase, string) {
	healthy, degraded, pending := 0, 0, 0
	for _, a := range apps {
		if a.Status.Sync.Revision != resolvedSha {
			pending++
			continue
		}
		switch calculateApplicationPhase(a) {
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

// latestHealthTransition returns the most recent non-nil health lastTransitionTime among the Applications, or nil.
func latestHealthTransition(apps []*argocd.Application) *time.Time {
	var latest *time.Time
	for _, a := range apps {
		ltt := a.Status.Health.LastTransitionTime
		if ltt == nil {
			continue
		}
		t := ltt.Time
		if latest == nil || t.After(*latest) {
			latest = &t
		}
	}
	return latest
}

// getHeadShas resolves the head SHA of every branch with git ls-remote. Branches are passed in the order given,
// which the caller sorts so error messages are deterministic.
func (r *ArgoCDCommitStatusReconciler) getHeadShas(ctx context.Context, acs *promoterv1alpha1.ArgoCDCommitStatus, branches []string) (map[string]string, error) {
	var ps promoterv1alpha1.PromotionStrategy
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: acs.Spec.PromotionStrategyRef.Name}, &ps); err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy object: %w", err)
	}

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.localClient, r.SettingsMgr, ps.Spec.RepositoryReference, &ps)
	if err != nil {
		return nil, fmt.Errorf("failed to get git auth provider: %w", err)
	}

	repoKey := client.ObjectKey{Namespace: acs.Namespace, Name: ps.Spec.RepositoryReference.Name}
	provider, err := gitauth.CreateGitOperationsProvider(ctx, r.localClient, scmProvider, secret, repoKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get git auth provider: %w", err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.localClient, repoKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	shas, err := git.LsRemote(ctx, provider, gitRepo, branches...)
	if err != nil {
		return nil, fmt.Errorf("failed to ls-remote sha: %w", err)
	}
	return shas, nil
}

// upsertCommitStatus server-side applies the child CommitStatus for one environment branch and emits a
// phase-change event when its phase changed.
func (r *ArgoCDCommitStatusReconciler) upsertCommitStatus(
	ctx context.Context,
	acs *promoterv1alpha1.ArgoCDCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	branch, key, sha, description string,
	phase promoterv1alpha1.CommitStatusPhase,
) (*promoterv1alpha1.CommitStatus, error) {
	commitStatusName := utils.CommitStatusResourceName(ctx, acs, branch)

	renderedURL := ""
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

	gvk := promoterv1alpha1.GroupVersion.WithKind("ArgoCDCommitStatus")

	spec := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithSha(sha).
		WithName(key + "/" + branch).
		WithDescription(description).
		WithPhase(phase)
	if acs.Spec.PublishTo != nil {
		// An explicit list, even an empty one, is kept; nil leaves the CRD default.
		spec = spec.WithPublishTo(*acs.Spec.PublishTo)
	}
	if renderedURL != "" {
		spec = spec.WithUrl(renderedURL)
	}

	applyConfig := acv1alpha1.CommitStatus(commitStatusName, acs.Namespace).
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
	existing := &promoterv1alpha1.CommitStatus{}
	if err := r.localClient.Get(ctx, client.ObjectKey{Namespace: acs.Namespace, Name: commitStatusName}, existing); err == nil {
		previousPhase = string(existing.Spec.Phase)
	} else if !k8serrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get existing CommitStatus %q: %w", commitStatusName, err)
	}

	commitStatus := &promoterv1alpha1.CommitStatus{}
	commitStatus.Name = commitStatusName
	commitStatus.Namespace = acs.Namespace
	if err := r.localClient.Patch(ctx, commitStatus, utils.ApplyPatch{ApplyConfig: applyConfig},
		client.FieldOwner(constants.ArgoCDCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply CommitStatus %q: %w", commitStatusName, err)
	}

	emitCommitStatusPhaseChangedEvent(r.Recorder, acs, key, branch, previousPhase, string(phase))

	return commitStatus, nil
}

// cleanupLegacyCommitStatuses deletes CommitStatuses controlled by the ArgoCDCommitStatus that carry only the
// legacy commit-status=argocd-health label and are not among those applied in this reconcile.
//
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
	if err := r.localClient.List(ctx, &list,
		client.InNamespace(acs.Namespace),
		client.MatchingLabels{promoterv1alpha1.CommitStatusLabel: promoterv1alpha1.ArgoCDCommitStatusDefaultKey},
	); err != nil {
		return fmt.Errorf("failed to list CommitStatus resources: %w", err)
	}

	for i := range list.Items {
		cs := &list.Items[i]
		if appliedNames[cs.Name] || !metav1.IsControlledBy(cs, acs) {
			continue
		}

		logger.Info("Deleting legacy CommitStatus", "commitStatusName", cs.Name, "namespace", cs.Namespace)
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

	// The cache is not started yet, so configuration is read directly from the API server.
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
		UsePriorityQueue:        new(true),
	}
	if skip := localManager.GetControllerOptions().SkipNameValidation; skip != nil {
		options.SkipNameValidation = skip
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

// applicationEventHandler enqueues every ArgoCDCommitStatus whose selector matches the Application's labels,
// tagging each request with the cluster the event came from.
func (r *ArgoCDCommitStatusReconciler) applicationEventHandler() mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request] {
	return func(clusterName multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
			metrics.ApplicationWatchEventsHandled.Inc()
			logger := log.FromContext(ctx)

			// Items are only read. Do not wait for in-flight ArgoCDCommitStatus writes: this runs on the
			// informer's delivery goroutine, and a gate not yet in the cache is reconciled by its own create event.
			var acsList promoterv1alpha1.ArgoCDCommitStatusList
			if err := r.localClient.List(ctx, &acsList, client.UnsafeDisableDeepCopy, client.DisableReadYourWritesConsistency); err != nil {
				logger.Error(err, "failed to list ArgoCDCommitStatus objects")
				return nil
			}

			appLabels := labels.Set(obj.GetLabels())
			var requests []mcreconcile.Request
			for i := range acsList.Items {
				acs := &acsList.Items[i]
				selector, err := metav1.LabelSelectorAsSelector(acs.Spec.ApplicationSelector)
				if err != nil {
					logger.Error(err, "failed to parse ArgoCDCommitStatus application selector",
						"name", acs.Name, "namespace", acs.Namespace)
					continue
				}
				if !selector.Matches(appLabels) {
					continue
				}
				requests = append(requests, mcreconcile.Request{
					Request:     ctrl.Request{NamespacedName: client.ObjectKeyFromObject(acs)},
					ClusterName: clusterName,
				})
			}
			return requests
		})
	}
}

// promotionStrategyEventHandler enqueues every ArgoCDCommitStatus that references the PromotionStrategy.
func (r *ArgoCDCommitStatusReconciler) promotionStrategyEventHandler() mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request] {
	return func(_ multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
			ps, ok := obj.(*promoterv1alpha1.PromotionStrategy)
			if !ok {
				return nil
			}
			reqs := EnqueueCommitStatusGatesForPromotionStrategy[promoterv1alpha1.ArgoCDCommitStatusList](ctx, r.localClient, ps)
			requests := make([]mcreconcile.Request, 0, len(reqs))
			for _, req := range reqs {
				requests = append(requests, mcreconcile.Request{Request: req})
			}
			return requests
		})
	}
}

// applicationPredicate passes creates, deletes and generic events, and updates that change what this
// controller reads: health status, sync status, sync revision or health lastTransitionTime.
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
			if oldApp.Status.Health.Status != newApp.Status.Health.Status ||
				oldApp.Status.Sync.Status != newApp.Status.Sync.Status ||
				oldApp.Status.Sync.Revision != newApp.Status.Sync.Revision {
				return true
			}
			return !lastTransitionTimeEqual(oldApp.Status.Health.LastTransitionTime, newApp.Status.Health.LastTransitionTime)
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
