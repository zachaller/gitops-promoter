// Package utils contains helpers shared by the promoter controllers.
package utils

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
)

// nonAlphanumericRun matches every maximal run of characters outside [a-zA-Z0-9].
var nonAlphanumericRun = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// historySuffix is appended to a ChangeTransferPolicy name to name its history resource.
const historySuffix = "-history"

// PromoterResource is implemented by every promoter CR reconciled through HandleReconciliationResult.
type PromoterResource interface {
	client.Object
	GetConditions() *[]metav1.Condition
	SetObservedGeneration(generation int64)
	SetStatusInstanceID(*string)
}

// ---- strings and names ----

// TruncateString returns the first length runes of str (all of str when shorter). length <= 0 yields "".
func TruncateString(str string, length int) string {
	if length <= 0 {
		return ""
	}
	count := 0
	for i := range str {
		if count == length {
			return str[:i]
		}
		count++
	}
	return str
}

// TruncateStringFromBeginning returns the last length runes of str. The result is always valid UTF-8.
// length <= 0 yields "".
func TruncateStringFromBeginning(str string, length int) string {
	if length <= 0 {
		return ""
	}
	runes := []rune(str)
	if len(runes) <= length {
		return string(runes)
	}
	return string(runes[len(runes)-length:])
}

// KubeSafeUniqueName converts name into a valid DNS-1123 subdomain that ends in "-<fnv32a hash>".
func KubeSafeUniqueName(name string) string {
	s := strings.ToLower(nonAlphanumericRun.ReplaceAllString(name, "-"))

	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	hash := strconv.FormatUint(uint64(h.Sum32()), 16)

	budget := validation.DNS1123SubdomainMaxLength - len(hash) - 1

	stem := strings.Trim(s, "-")
	if stem == "" {
		stem = "x"
	}
	stem = strings.TrimRight(TruncateString(stem, budget), "-")
	if stem == "" {
		stem = "x"
	}
	return stem + "-" + hash
}

// GetPullRequestName returns the PullRequest name for an environment's proposed/active branch pair.
func GetPullRequestName(repoOwner, repoName, pcProposedBranch, pcActiveBranch string) string {
	return fmt.Sprintf("%s-%s-%s-%s", repoOwner, repoName, pcProposedBranch, pcActiveBranch)
}

// GetChangeTransferPolicyName returns the unsanitized ChangeTransferPolicy name for an environment.
func GetChangeTransferPolicyName(promotionStrategyName, environmentBranch string) string {
	return promotionStrategyName + "-" + environmentBranch
}

// ChangeTransferPolicyNameForEnvironment returns the Kubernetes-safe ChangeTransferPolicy name for an environment.
func ChangeTransferPolicyNameForEnvironment(promotionStrategyName, environmentBranch string) string {
	return KubeSafeUniqueName(GetChangeTransferPolicyName(promotionStrategyName, environmentBranch))
}

// GetChangeTransferPolicyHistoryName returns the ChangeTransferPolicyHistory name for a ChangeTransferPolicy.
func GetChangeTransferPolicyHistoryName(ctpName string) string {
	stem := TruncateStringFromBeginning(ctpName, validation.DNS1123SubdomainMaxLength-len(historySuffix))
	stem = strings.TrimLeft(stem, "-")
	if stem == "" {
		stem = "x"
	}
	return stem + historySuffix
}

// ---- PromotionStrategy / ChangeTransferPolicy helpers ----

// UpsertChangeTransferPolicyList upserts every policy of every list into slice, in order.
func UpsertChangeTransferPolicyList(slice []promoterv1alpha1.ChangeTransferPolicy, insertList ...[]promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy {
	for _, list := range insertList {
		for _, policy := range list {
			slice = UpsertChangeTransferPolicy(slice, policy)
		}
	}
	return slice
}

// UpsertChangeTransferPolicy replaces the first policy with the same namespace and name, or appends policy.
func UpsertChangeTransferPolicy(policies []promoterv1alpha1.ChangeTransferPolicy, policy promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy {
	for i := range policies {
		if policies[i].Namespace == policy.Namespace && policies[i].Name == policy.Name {
			policies[i] = policy
			return policies
		}
	}
	return append(policies, policy)
}

// AreCommitStatusesPassing reports whether every commit status phase is success (true for an empty slice).
func AreCommitStatusesPassing(commitStatuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) bool {
	for _, cs := range commitStatuses {
		if cs.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			return false
		}
	}
	return true
}

// EnqueueChangeTransferPolicies enqueues the ChangeTransferPolicy of each transitioned branch of ps.
func EnqueueChangeTransferPolicies(ctx context.Context, enqueueCTP func(namespace, name string), ps *promoterv1alpha1.PromotionStrategy, transitionedBranches []string, logReason string) {
	logger := log.FromContext(ctx)
	for _, branch := range transitionedBranches {
		name := KubeSafeUniqueName(GetChangeTransferPolicyName(ps.Name, branch))
		if enqueueCTP == nil {
			logger.Info("No ChangeTransferPolicy enqueue function configured, skipping enqueue",
				"reason", logReason, "branch", branch, "changeTransferPolicy", name, "namespace", ps.Namespace)
			continue
		}
		logger.V(4).Info("Enqueuing ChangeTransferPolicy",
			"reason", logReason, "branch", branch, "changeTransferPolicy", name, "namespace", ps.Namespace)
		enqueueCTP(ps.Namespace, name)
	}
}

// ---- Ready condition and status writing ----

// RemoveReadyCondition removes the Ready condition from obj and returns a copy of it, or nil when absent.
func RemoveReadyCondition(obj PromoterResource) *metav1.Condition {
	conditions := obj.GetConditions()
	if conditions == nil {
		return nil
	}
	for i := range *conditions {
		if (*conditions)[i].Type == string(promoterConditions.Ready) {
			removed := (*conditions)[i].DeepCopy()
			*conditions = slices.Delete(*conditions, i, i+1)
			return removed
		}
	}
	return nil
}

// HandleReconciliationResult is deferred by every Reconcile. It computes the Ready condition, writes the
// status through Server-Side Apply (with a conditions-only fallback) and emits Ready transition events.
//
//nolint:gocyclo,cyclop,funlen // mirrors the documented decision tree
func HandleReconciliationResult(
	ctx context.Context,
	startTime time.Time,
	obj PromoterResource,
	c client.Client,
	recorder events.EventRecorder,
	fieldOwner string,
	result *reconcile.Result,
	err *error,
	previousReady **metav1.Condition,
) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("panic in reconciliation: %v", r)
		if result != nil {
			*result = reconcile.Result{}
		}
	}

	logger := log.FromContext(ctx)

	// The reconciler's Get returned not found: there is nothing to write.
	if obj.GetName() == "" && obj.GetNamespace() == "" {
		return
	}

	defer func() {
		logger.V(4).Info("Reconciliation finished", "duration", time.Since(startTime))
	}()

	generation := obj.GetGeneration()
	conditions := obj.GetConditions()

	var readyCondition metav1.Condition
	if existing := meta.FindStatusCondition(*conditions, string(promoterConditions.Ready)); existing != nil {
		readyCondition = *existing
	} else {
		readyCondition = metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionTrue,
			Reason:             string(promoterConditions.ReconciliationSuccess),
			Message:            "Reconciliation successful",
			ObservedGeneration: generation,
			LastTransitionTime: metav1.Now(),
		}
	}
	if *err != nil {
		readyCondition = metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             string(promoterConditions.ReconciliationError),
			Message:            "Reconciliation failed: " + (*err).Error(),
			ObservedGeneration: generation,
		}
	}
	meta.SetStatusCondition(conditions, readyCondition)

	obj.SetStatusInstanceID(settings.ControllerInstanceID())
	obj.SetObservedGeneration(generation)

	clearResult := func() {
		if result != nil {
			*result = reconcile.Result{}
		}
	}

	applyConfig, buildErr := buildStatusApplyConfiguration(obj, false)
	if buildErr != nil {
		if *err == nil {
			*err = fmt.Errorf("failed to build status apply configuration: %w", buildErr)
		} else {
			*err = fmt.Errorf("failed to build status apply configuration with error %q: %w", (*err).Error(), buildErr)
		}
		clearResult()
		return
	}

	var persisted *metav1.Condition
	patchErr := c.Status().Patch(ctx, obj, ApplyPatch{ApplyConfig: applyConfig}, client.FieldOwner(fieldOwner), client.ForceOwnership)
	switch {
	case patchErr == nil:
		persisted = &readyCondition
	case k8serrors.IsNotFound(patchErr):
		logger.V(4).Info("Object not found while applying status; skipping", "error", patchErr.Error())
		return
	default:
		logger.Error(patchErr, "failed to apply status, falling back to applying only conditions")
		fallbackOwner := fieldOwner + "-fallback"

		fallbackCondition := metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             string(promoterConditions.ReconciliationError),
			ObservedGeneration: generation,
		}
		if *err != nil {
			fallbackCondition.Message = "Reconciliation failed: " + (*err).Error()
		} else {
			fallbackCondition.Message = "Reconciliation succeeded but failed to apply status: " + patchErr.Error()
		}
		meta.SetStatusCondition(obj.GetConditions(), fallbackCondition)

		conditionsConfig, condBuildErr := buildStatusApplyConfiguration(obj, true)
		if condBuildErr != nil {
			if *err == nil {
				*err = fmt.Errorf("failed to apply status (%w), and building conditions-only apply configuration also failed: %w", patchErr, condBuildErr)
			} else {
				*err = fmt.Errorf("failed to apply status with error condition regarding error %q (%w), and building conditions-only apply configuration also failed: %w", (*err).Error(), patchErr, condBuildErr)
			}
			clearResult()
			return
		}

		objCopy, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			objCopy = obj
		}
		fallbackErr := c.Status().Patch(ctx, objCopy, ApplyPatch{ApplyConfig: conditionsConfig}, client.FieldOwner(fallbackOwner), client.ForceOwnership)
		if fallbackErr != nil {
			if k8serrors.IsNotFound(fallbackErr) {
				return
			}
			if *err == nil {
				*err = fmt.Errorf("failed to apply status (original error: %w), and applying only the Ready condition also failed: %w", patchErr, fallbackErr)
			} else {
				*err = fmt.Errorf("failed to apply status with error condition regarding error %q (original status apply error: %w), and applying only the Ready condition also failed: %w", (*err).Error(), patchErr, fallbackErr)
			}
			clearResult()
			return
		}

		persisted = &fallbackCondition
		if *err == nil {
			*err = fmt.Errorf("failed to apply full status (but applying only the Ready condition succeeded): %w", patchErr)
		} else {
			*err = fmt.Errorf("failed to apply status with error condition regarding error %q (but applying only the Ready condition succeeded): %w", (*err).Error(), patchErr)
		}
		clearResult()
	}

	if persisted == nil || recorder == nil {
		return
	}
	if *err != nil && k8serrors.IsConflict(*err) {
		return
	}

	var previous *metav1.Condition
	if previousReady != nil {
		previous = *previousReady
	}
	if previous != nil && previous.Status == persisted.Status && previous.Reason == persisted.Reason {
		return
	}

	eventType := "Normal"
	if persisted.Status == metav1.ConditionFalse {
		eventType = "Warning"
	}
	recorder.Eventf(obj, nil, eventType, persisted.Reason, "Reconciling", persisted.Message)
}

// InheritNotReadyConditionFromObjects copies the first not-ready child (children sorted by name) into the
// parent's Ready condition. If every child is Ready and up to date, the parent is not modified.
func InheritNotReadyConditionFromObjects[T PromoterResource](parent PromoterResource, notReadyReason promoterConditions.CommonReason, childObjs ...T) {
	children := make([]T, len(childObjs))
	copy(children, childObjs)
	slices.SortStableFunc(children, func(a, b T) int {
		return strings.Compare(a.GetName(), b.GetName())
	})

	for _, child := range children {
		kind := child.GetObjectKind().GroupVersionKind().Kind
		name := child.GetName()

		var status metav1.ConditionStatus
		var message string

		childReady := meta.FindStatusCondition(*child.GetConditions(), string(promoterConditions.Ready))
		switch {
		case childReady == nil:
			status = metav1.ConditionUnknown
			message = fmt.Sprintf("%s %q Ready condition is missing", kind, name)
		case childReady.ObservedGeneration != child.GetGeneration():
			status = metav1.ConditionUnknown
			message = fmt.Sprintf("%s %q Ready condition is not up to date", kind, name)
		case childReady.Status != metav1.ConditionTrue:
			status = childReady.Status
			message = fmt.Sprintf("%s %q is not Ready because %q: %s", kind, name, childReady.Reason, childReady.Message)
		default:
			continue
		}

		meta.SetStatusCondition(parent.GetConditions(), metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             status,
			Reason:             string(notReadyReason),
			Message:            message,
			ObservedGeneration: parent.GetGeneration(),
			LastTransitionTime: metav1.Now(),
		})
		return
	}
}

// ---- SCM provider lookup ----

// providerKind returns the kind of a GenericScmProvider, falling back to its concrete type when TypeMeta is empty.
func providerKind(p promoterv1alpha1.GenericScmProvider) string {
	if kind := p.GetObjectKind().GroupVersionKind().Kind; kind != "" {
		return kind
	}
	switch p.(type) {
	case *promoterv1alpha1.ClusterScmProvider:
		return promoterv1alpha1.ClusterScmProviderKind
	case *promoterv1alpha1.ScmProvider:
		return promoterv1alpha1.ScmProviderKind
	default:
		return ""
	}
}

// GetScmProviderFromGitRepository returns the ScmProvider or ClusterScmProvider referenced by repositoryRef,
// checking that it is configured for the same SCM as the repository.
func GetScmProviderFromGitRepository(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef *promoterv1alpha1.GitRepository, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, error) {
	var provider promoterv1alpha1.GenericScmProvider

	switch repositoryRef.Spec.ScmProviderRef.Kind {
	case promoterv1alpha1.ClusterScmProviderKind:
		mode, err := settingsMgr.GetClusterScmProviderMode(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get ClusterScmProvider mode: %w", err)
		}
		if mode == promoterv1alpha1.FeatureModeDisabled {
			return nil, fmt.Errorf("GitRepository %q references ClusterScmProvider %q, but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)",
				repositoryRef.Name, repositoryRef.Spec.ScmProviderRef.Name)
		}
		var csp promoterv1alpha1.ClusterScmProvider
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: repositoryRef.Spec.ScmProviderRef.Name}, &csp); err != nil {
			return nil, fmt.Errorf("failed to get ClusterScmProvider: %w", err)
		}
		if csp.GetObjectKind().GroupVersionKind().Kind == "" {
			csp.SetGroupVersionKind(promoterv1alpha1.GroupVersion.WithKind(promoterv1alpha1.ClusterScmProviderKind))
		}
		provider = &csp
	case promoterv1alpha1.ScmProviderKind:
		var sp promoterv1alpha1.ScmProvider
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: repositoryRef.Spec.ScmProviderRef.Name}, &sp); err != nil {
			return nil, fmt.Errorf("failed to get ScmProvider: %w", err)
		}
		if sp.GetObjectKind().GroupVersionKind().Kind == "" {
			sp.SetGroupVersionKind(promoterv1alpha1.GroupVersion.WithKind(promoterv1alpha1.ScmProviderKind))
		}
		provider = &sp
	default:
		return nil, fmt.Errorf("unsupported ScmProvider kind: %s", repositoryRef.Spec.ScmProviderRef.Kind)
	}

	repoSpec := repositoryRef.Spec
	providerSpec := provider.GetSpec()
	errWrongProvider := errors.New("wrong ScmProvider configured for Repository")
	switch {
	case repoSpec.GitHub != nil && providerSpec.GitHub == nil,
		repoSpec.GitLab != nil && providerSpec.GitLab == nil,
		repoSpec.Forgejo != nil && providerSpec.Forgejo == nil,
		repoSpec.Gitea != nil && providerSpec.Gitea == nil,
		repoSpec.BitbucketCloud != nil && providerSpec.BitbucketCloud == nil,
		repoSpec.BitbucketDataCenter != nil && providerSpec.BitbucketDataCenter == nil,
		repoSpec.AzureDevOps != nil && providerSpec.AzureDevOps == nil,
		repoSpec.Fake != nil && providerSpec.Fake == nil:
		return nil, errWrongProvider
	}

	return provider, nil
}

// GetGitRepositoryFromObjectKey returns the GitRepository at objectKey. The client error is returned unwrapped.
func GetGitRepositoryFromObjectKey(ctx context.Context, k8sClient client.Client, objectKey client.ObjectKey) (*promoterv1alpha1.GitRepository, error) {
	var gitRepo promoterv1alpha1.GitRepository
	err := k8sClient.Get(ctx, objectKey, &gitRepo)
	if err != nil {
		return nil, err //nolint:wrapcheck // callers inspect the raw client error
	}
	return &gitRepo, nil
}

// GetScmProviderAndSecretFromRepositoryReference returns the SCM provider and its credentials Secret for
// the GitRepository referenced by repositoryRef (in obj's namespace).
func GetScmProviderAndSecretFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, error) {
	provider, secret, _, err := GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, k8sClient, settingsMgr, repositoryRef, obj)
	if err != nil {
		return nil, nil, err
	}
	return provider, secret, nil
}

// GetScmProviderSecretAndGitRepositoryFromRepositoryReference is like
// GetScmProviderAndSecretFromRepositoryReference and also returns the GitRepository.
func GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, *promoterv1alpha1.GitRepository, error) {
	gitRepo, err := GetGitRepositoryFromObjectKey(ctx, k8sClient, client.ObjectKey{Namespace: obj.GetNamespace(), Name: repositoryRef.Name})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	provider, err := GetScmProviderFromGitRepository(ctx, k8sClient, settingsMgr, gitRepo, obj)
	if err != nil {
		return nil, nil, nil, err
	}

	kind := providerKind(provider)
	secretNamespace := provider.GetNamespace()
	if kind == promoterv1alpha1.ClusterScmProviderKind {
		secretNamespace = settingsMgr.GetControllerNamespace()
	}

	spec := provider.GetSpec()
	if spec.SecretRef == nil {
		if spec.AzureDevOps != nil && spec.AzureDevOps.WorkloadIdentity != nil {
			return provider, &v1.Secret{}, gitRepo, nil
		}
		return nil, nil, nil, fmt.Errorf("%s %q has no secretRef", kind, provider.GetName())
	}

	var secret v1.Secret
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: secretNamespace, Name: spec.SecretRef.Name}, &secret); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil, nil, fmt.Errorf("secret from %s not found: %w", kind, err)
		}
		return nil, nil, nil, fmt.Errorf("failed to get Secret from %s: %w", kind, err)
	}

	return provider, &secret, gitRepo, nil
}
