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

// nonAlphanumeric matches maximal runs of characters outside [a-zA-Z0-9].
var nonAlphanumeric = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// historySuffix is appended to a ChangeTransferPolicy name to form its history resource name.
const historySuffix = "-history"

// TruncateString returns the first length runes of str. A non-positive length yields "".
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

// TruncateStringFromBeginning returns the last length runes of str (as valid UTF-8). A non-positive
// length yields "".
func TruncateStringFromBeginning(str string, length int) string {
	if length <= 0 {
		return ""
	}
	runes := []rune(str)
	if len(runes) > length {
		runes = runes[len(runes)-length:]
	}
	return string(runes)
}

// KubeSafeUniqueName converts name into a valid DNS-1123 subdomain that ends with a hash of the
// sanitized name, so distinct inputs that sanitize to long or similar strings stay unique.
func KubeSafeUniqueName(name string) string {
	s := strings.ToLower(nonAlphanumeric.ReplaceAllString(name, "-"))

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

// GetPullRequestName returns the PullRequest name for the given repository and branches.
func GetPullRequestName(repoOwner, repoName, pcProposedBranch, pcActiveBranch string) string {
	return fmt.Sprintf("%s-%s-%s-%s", repoOwner, repoName, pcProposedBranch, pcActiveBranch)
}

// GetChangeTransferPolicyName returns the unsanitized ChangeTransferPolicy name for an environment.
func GetChangeTransferPolicyName(promotionStrategyName, environmentBranch string) string {
	return fmt.Sprintf("%s-%s", promotionStrategyName, environmentBranch)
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

// GetEnvironmentByBranch returns the index of and a copy of the first environment with the given branch,
// or (-1, nil) when there is none.
func GetEnvironmentByBranch(promotionStrategy promoterv1alpha1.PromotionStrategy, branch string) (int, *promoterv1alpha1.Environment) {
	for i, environment := range promotionStrategy.Spec.Environments {
		if environment.Branch == branch {
			env := environment
			return i, &env
		}
	}
	return -1, nil
}

// UpsertChangeTransferPolicyList upserts every policy of every list into slice, in order.
func UpsertChangeTransferPolicyList(slice []promoterv1alpha1.ChangeTransferPolicy, insertList ...[]promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy {
	for _, list := range insertList {
		for _, policy := range list {
			slice = UpsertChangeTransferPolicy(slice, policy)
		}
	}
	return slice
}

// UpsertChangeTransferPolicy replaces the policy with the same namespace and name, or appends it.
func UpsertChangeTransferPolicy(policies []promoterv1alpha1.ChangeTransferPolicy, policy promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.ChangeTransferPolicy {
	for i := range policies {
		if policies[i].Namespace == policy.Namespace && policies[i].Name == policy.Name {
			policies[i] = policy
			return policies
		}
	}
	return append(policies, policy)
}

// AreCommitStatusesPassing reports whether every commit status phase is success.
func AreCommitStatusesPassing(commitStatuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) bool {
	for _, status := range commitStatuses {
		if status.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			return false
		}
	}
	return true
}

// EnqueueChangeTransferPolicies enqueues the ChangeTransferPolicy of each transitioned branch.
func EnqueueChangeTransferPolicies(ctx context.Context, enqueueCTP func(namespace, name string), ps *promoterv1alpha1.PromotionStrategy, transitionedBranches []string, logReason string) {
	logger := log.FromContext(ctx)
	for _, branch := range transitionedBranches {
		ctpName := KubeSafeUniqueName(GetChangeTransferPolicyName(ps.Name, branch))
		if enqueueCTP == nil {
			logger.Info("Cannot enqueue ChangeTransferPolicy: enqueue function is nil",
				"reason", logReason, "branch", branch, "changeTransferPolicy", ctpName)
			continue
		}
		logger.Info("Enqueueing ChangeTransferPolicy",
			"reason", logReason, "branch", branch, "changeTransferPolicy", ctpName, "namespace", ps.Namespace)
		enqueueCTP(ps.Namespace, ctpName)
	}
}

// PromoterResource is implemented by every promoter CR reconciled through HandleReconciliationResult.
type PromoterResource interface {
	client.Object
	GetConditions() *[]metav1.Condition
	SetObservedGeneration(generation int64)
	SetStatusInstanceID(*string)
}

// RemoveReadyCondition removes the Ready condition from obj and returns a copy of it, or nil.
func RemoveReadyCondition(obj PromoterResource) *metav1.Condition {
	conditions := obj.GetConditions()
	if conditions == nil {
		return nil
	}
	cond := meta.FindStatusCondition(*conditions, string(promoterConditions.Ready))
	if cond == nil {
		return nil
	}
	removed := cond.DeepCopy()
	meta.RemoveStatusCondition(conditions, string(promoterConditions.Ready))
	return removed
}

// HandleReconciliationResult is deferred by every Reconcile. It recovers panics, writes the Ready
// condition and the full status through Server-Side Apply (falling back to a conditions-only apply),
// and emits an event when the Ready condition transitions.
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
	defer func() {
		logger.V(4).Info("Reconciliation finished", "duration", time.Since(startTime))
	}()

	if obj.GetName() == "" && obj.GetNamespace() == "" {
		return
	}

	generation := obj.GetGeneration()
	conditions := obj.GetConditions()

	var readyCondition metav1.Condition
	if existing := meta.FindStatusCondition(*conditions, string(promoterConditions.Ready)); existing != nil {
		readyCondition = *existing.DeepCopy()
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

	cfg, buildErr := buildStatusApplyConfiguration(obj, false)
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
	patchErr := c.Status().Patch(ctx, obj, ApplyPatch{ApplyConfig: cfg}, client.FieldOwner(fieldOwner), client.ForceOwnership)
	switch {
	case patchErr == nil:
		persisted = &readyCondition
	case k8serrors.IsNotFound(patchErr):
		return
	default:
		logger.Error(patchErr, "failed to apply status, falling back to applying only the conditions")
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

		condCfg, condBuildErr := buildStatusApplyConfiguration(obj, true)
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
		fallbackErr := c.Status().Patch(ctx, objCopy, ApplyPatch{ApplyConfig: condCfg}, client.FieldOwner(fallbackOwner), client.ForceOwnership)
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

// InheritNotReadyConditionFromObjects copies the first not-ready child (sorted by name) into the parent's
// Ready condition. When every child is Ready and up to date, the parent is not modified.
func InheritNotReadyConditionFromObjects[T PromoterResource](parent PromoterResource, notReadyReason promoterConditions.CommonReason, childObjs ...T) {
	children := slices.Clone(childObjs)
	slices.SortFunc(children, func(a, b T) int {
		return strings.Compare(a.GetName(), b.GetName())
	})

	for _, child := range children {
		kind := child.GetObjectKind().GroupVersionKind().Kind
		name := child.GetName()

		var childConditions []metav1.Condition
		if conds := child.GetConditions(); conds != nil {
			childConditions = *conds
		}
		childReady := meta.FindStatusCondition(childConditions, string(promoterConditions.Ready))

		var status metav1.ConditionStatus
		var message string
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

// GetScmProviderFromGitRepository returns the ScmProvider or ClusterScmProvider referenced by the GitRepository,
// checking that its type matches the repository.
func GetScmProviderFromGitRepository(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef *promoterv1alpha1.GitRepository, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, error) {
	ref := repositoryRef.Spec.ScmProviderRef

	var provider promoterv1alpha1.GenericScmProvider
	switch ref.Kind {
	case promoterv1alpha1.ClusterScmProviderKind:
		mode, err := settingsMgr.GetClusterScmProviderMode(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get ClusterScmProvider mode: %w", err)
		}
		if mode == promoterv1alpha1.FeatureModeDisabled {
			return nil, fmt.Errorf("GitRepository %q references ClusterScmProvider %q, but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)", repositoryRef.Name, ref.Name)
		}
		var csp promoterv1alpha1.ClusterScmProvider
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: ref.Name}, &csp); err != nil {
			return nil, fmt.Errorf("failed to get ClusterScmProvider: %w", err)
		}
		provider = &csp
	case promoterv1alpha1.ScmProviderKind:
		var sp promoterv1alpha1.ScmProvider
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: ref.Name}, &sp); err != nil {
			return nil, fmt.Errorf("failed to get ScmProvider: %w", err)
		}
		provider = &sp
	default:
		return nil, fmt.Errorf("unsupported ScmProvider kind: %s", ref.Kind)
	}

	repoSpec := repositoryRef.Spec
	providerSpec := provider.GetSpec()
	if (repoSpec.GitHub != nil && providerSpec.GitHub == nil) ||
		(repoSpec.GitLab != nil && providerSpec.GitLab == nil) ||
		(repoSpec.Forgejo != nil && providerSpec.Forgejo == nil) ||
		(repoSpec.Gitea != nil && providerSpec.Gitea == nil) ||
		(repoSpec.BitbucketCloud != nil && providerSpec.BitbucketCloud == nil) ||
		(repoSpec.BitbucketDataCenter != nil && providerSpec.BitbucketDataCenter == nil) ||
		(repoSpec.AzureDevOps != nil && providerSpec.AzureDevOps == nil) ||
		(repoSpec.Fake != nil && providerSpec.Fake == nil) {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}

	return provider, nil
}

// GetGitRepositoryFromObjectKey fetches the GitRepository with the given key.
func GetGitRepositoryFromObjectKey(ctx context.Context, k8sClient client.Client, objectKey client.ObjectKey) (*promoterv1alpha1.GitRepository, error) {
	var gitRepo promoterv1alpha1.GitRepository
	err := k8sClient.Get(ctx, objectKey, &gitRepo)
	if err != nil {
		return nil, err //nolint:wrapcheck // returned unwrapped by contract
	}
	return &gitRepo, nil
}

// GetScmProviderAndSecretFromRepositoryReference returns the SCM provider and its credentials Secret for the
// GitRepository referenced by repositoryRef.
func GetScmProviderAndSecretFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, error) {
	provider, secret, _, err := GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, k8sClient, settingsMgr, repositoryRef, obj)
	if err != nil {
		return nil, nil, err
	}
	return provider, secret, nil
}

// GetScmProviderSecretAndGitRepositoryFromRepositoryReference is like GetScmProviderAndSecretFromRepositoryReference
// and also returns the GitRepository.
func GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, *promoterv1alpha1.GitRepository, error) {
	var gitRepo promoterv1alpha1.GitRepository
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: repositoryRef.Name}, &gitRepo); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	provider, err := GetScmProviderFromGitRepository(ctx, k8sClient, settingsMgr, &gitRepo, obj)
	if err != nil {
		return nil, nil, nil, err
	}

	kind := provider.GetObjectKind().GroupVersionKind().Kind
	if kind == "" {
		kind = provider.SCMCallSCMProviderKind()
	}

	secretNamespace := provider.GetNamespace()
	if kind == promoterv1alpha1.ClusterScmProviderKind {
		secretNamespace = settingsMgr.GetControllerNamespace()
	}

	spec := provider.GetSpec()
	if spec.SecretRef == nil {
		if spec.AzureDevOps != nil && spec.AzureDevOps.WorkloadIdentity != nil {
			return provider, &v1.Secret{}, &gitRepo, nil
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

	return provider, &secret, &gitRepo, nil
}
