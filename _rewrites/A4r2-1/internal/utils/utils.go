// Package utils contains helpers shared by the promoter controllers: Kubernetes-safe names, the deferred
// status writer, Ready-condition helpers, SCM provider lookup and gate CommitStatus helpers.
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

const historySuffix = "-history"

// ---------------------------------------------------------------------------
// Strings and names
// ---------------------------------------------------------------------------

// TruncateString returns the first length runes of str (the whole string when it is shorter).
// A non-positive length yields the empty string.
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

// TruncateStringFromBeginning returns the last length runes of str. The result is always valid UTF-8:
// invalid bytes are converted to U+FFFD. A non-positive length yields the empty string.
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

// sanitizeName replaces every run of non-alphanumeric characters with a single '-' and lowercases the result.
func sanitizeName(name string) string {
	return strings.ToLower(nonAlphanumericRun.ReplaceAllString(name, "-"))
}

// fnvHex returns the FNV-1a 32-bit hash of s as lowercase, unpadded hex.
func fnvHex(s string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(uint64(h.Sum32()), 16)
}

// stemWithHash joins a sanitized stem and a hash, trimming and truncating the stem so the result is a valid
// DNS-1123 subdomain no longer than validation.DNS1123SubdomainMaxLength.
func stemWithHash(sanitized, hash string) string {
	budget := validation.DNS1123SubdomainMaxLength - len(hash) - 1
	stem := strings.Trim(sanitized, "-")
	if stem == "" {
		stem = "x"
	}
	stem = strings.TrimRight(TruncateString(stem, budget), "-")
	if stem == "" {
		stem = "x"
	}
	return stem + "-" + hash
}

// KubeSafeUniqueName converts name into a valid, deterministic DNS-1123 subdomain that ends in a hash of the
// sanitized name.
func KubeSafeUniqueName(name string) string {
	s := sanitizeName(name)
	return stemWithHash(s, fnvHex(s))
}

// GetPullRequestName returns the raw (unsanitized) pull request name for the given repository and branches.
func GetPullRequestName(repoOwner, repoName, pcProposedBranch, pcActiveBranch string) string {
	return fmt.Sprintf("%s-%s-%s-%s", repoOwner, repoName, pcProposedBranch, pcActiveBranch)
}

// scmOwnerAndName returns the owner (or namespace/project) and repository name of the first configured SCM.
func scmOwnerAndName(gitRepo *promoterv1alpha1.GitRepository) (string, string, error) {
	spec := gitRepo.Spec
	switch {
	case spec.GitHub != nil:
		return spec.GitHub.Owner, spec.GitHub.Name, nil
	case spec.GitLab != nil:
		return spec.GitLab.Namespace, spec.GitLab.Name, nil
	case spec.Forgejo != nil:
		return spec.Forgejo.Owner, spec.Forgejo.Name, nil
	case spec.Gitea != nil:
		return spec.Gitea.Owner, spec.Gitea.Name, nil
	case spec.Fake != nil:
		return spec.Fake.Owner, spec.Fake.Name, nil
	case spec.BitbucketCloud != nil:
		return spec.BitbucketCloud.Owner, spec.BitbucketCloud.Name, nil
	case spec.BitbucketDataCenter != nil:
		return spec.BitbucketDataCenter.Project, spec.BitbucketDataCenter.Name, nil
	case spec.AzureDevOps != nil:
		return spec.AzureDevOps.Project, spec.AzureDevOps.Name, nil
	default:
		return "", "", errors.New("unsupported git repository type")
	}
}

// PullRequestName returns the name of the PullRequest that promotes proposedBranch into activeBranch. The
// readable stem is the same as LegacyPullRequestName's; the hash is computed over the GitRepository name and
// the unsanitized branches, so promotions that collide under the legacy name get distinct names.
func PullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error) {
	owner, repo, err := scmOwnerAndName(gitRepo)
	if err != nil {
		return "", err
	}
	s := sanitizeName(GetPullRequestName(owner, repo, proposedBranch, activeBranch))
	hash := fnvHex(gitRepo.Name + ":" + proposedBranch + ":" + activeBranch)
	return stemWithHash(s, hash), nil
}

// LegacyPullRequestName returns the PullRequest name used before PullRequestName existed.
func LegacyPullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error) {
	owner, repo, err := scmOwnerAndName(gitRepo)
	if err != nil {
		return "", err
	}
	return KubeSafeUniqueName(GetPullRequestName(owner, repo, proposedBranch, activeBranch)), nil
}

// GetChangeTransferPolicyName returns the raw ChangeTransferPolicy name for an environment.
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

// ---------------------------------------------------------------------------
// ChangeTransferPolicy helpers
// ---------------------------------------------------------------------------

// UpsertChangeTransferPolicyList upserts every policy of every list, in order.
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

// AreCommitStatusesPassing reports whether every commit status is in the success phase.
func AreCommitStatusesPassing(commitStatuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) bool {
	for _, cs := range commitStatuses {
		if cs.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// SCM provider lookup
// ---------------------------------------------------------------------------

// GetScmProviderFromGitRepository returns the ScmProvider or ClusterScmProvider referenced by repositoryRef and
// checks that its type matches the repository's.
func GetScmProviderFromGitRepository(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef *promoterv1alpha1.GitRepository, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, error) {
	logger := log.FromContext(ctx)

	ref := repositoryRef.Spec.ScmProviderRef
	var provider promoterv1alpha1.GenericScmProvider
	switch ref.Kind {
	case promoterv1alpha1.ClusterScmProviderKind:
		mode, err := settingsMgr.GetClusterScmProviderMode(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get ClusterScmProvider mode: %w", err)
		}
		if mode == promoterv1alpha1.FeatureModeDisabled {
			return nil, fmt.Errorf("GitRepository %q references ClusterScmProvider %q, but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)",
				repositoryRef.Name, ref.Name)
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
	mismatch := (repoSpec.GitHub != nil && providerSpec.GitHub == nil) ||
		(repoSpec.GitLab != nil && providerSpec.GitLab == nil) ||
		(repoSpec.Forgejo != nil && providerSpec.Forgejo == nil) ||
		(repoSpec.Gitea != nil && providerSpec.Gitea == nil) ||
		(repoSpec.BitbucketCloud != nil && providerSpec.BitbucketCloud == nil) ||
		(repoSpec.BitbucketDataCenter != nil && providerSpec.BitbucketDataCenter == nil) ||
		(repoSpec.AzureDevOps != nil && providerSpec.AzureDevOps == nil) ||
		(repoSpec.Fake != nil && providerSpec.Fake == nil)
	if mismatch {
		logger.V(4).Info("ScmProvider type does not match GitRepository", "gitRepository", repositoryRef.Name, "scmProvider", ref.Name)
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}

	return provider, nil
}

// GetGitRepositoryFromObjectKey gets the GitRepository with the given key. The client error is returned as is.
func GetGitRepositoryFromObjectKey(ctx context.Context, k8sClient client.Client, objectKey client.ObjectKey) (*promoterv1alpha1.GitRepository, error) {
	var gitRepo promoterv1alpha1.GitRepository
	if err := k8sClient.Get(ctx, objectKey, &gitRepo); err != nil {
		return nil, err //nolint:wrapcheck // callers inspect and wrap the client error themselves
	}
	return &gitRepo, nil
}

// GetScmProviderAndSecretFromRepositoryReference returns the SCM provider and its credentials Secret for the
// GitRepository referenced by repositoryRef in obj's namespace.
func GetScmProviderAndSecretFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, error) {
	provider, secret, _, err := GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, k8sClient, settingsMgr, repositoryRef, obj)
	if err != nil {
		return nil, nil, err
	}
	return provider, secret, nil
}

// GetScmProviderSecretAndGitRepositoryFromRepositoryReference is GetScmProviderAndSecretFromRepositoryReference
// that also returns the GitRepository.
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
		// Fall back to the referenced kind when the client did not fill in TypeMeta.
		kind = gitRepo.Spec.ScmProviderRef.Kind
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

// ---------------------------------------------------------------------------
// Ready condition and status writing
// ---------------------------------------------------------------------------

// PromoterResource is implemented by every promoter CR reconciled through HandleReconciliationResult.
type PromoterResource interface {
	client.Object
	GetConditions() *[]metav1.Condition
	SetObservedGeneration(generation int64)
	SetStatusInstanceID(*string)
}

// RemoveReadyCondition removes the Ready condition from obj and returns a copy of it, or nil when absent.
func RemoveReadyCondition(obj PromoterResource) *metav1.Condition {
	conditions := obj.GetConditions()
	if conditions == nil {
		return nil
	}
	existing := meta.FindStatusCondition(*conditions, string(promoterConditions.Ready))
	if existing == nil {
		return nil
	}
	removed := existing.DeepCopy()
	meta.RemoveStatusCondition(conditions, string(promoterConditions.Ready))
	return removed
}

// derefPrevious returns *previousReady, or nil when the pointer is nil.
func derefPrevious(previousReady **metav1.Condition) *metav1.Condition {
	if previousReady == nil {
		return nil
	}
	return *previousReady
}

// preserveTransitionTime keeps the previous lastTransitionTime when the status did not change.
func preserveTransitionTime(cond *metav1.Condition, prev *metav1.Condition) {
	if prev != nil && prev.Status == cond.Status && !prev.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = prev.LastTransitionTime
	}
}

// writeReadyCondition replaces obj's Ready condition with a copy of cond.
func writeReadyCondition(obj PromoterResource, cond metav1.Condition) {
	conditions := obj.GetConditions()
	meta.RemoveStatusCondition(conditions, string(promoterConditions.Ready))
	meta.SetStatusCondition(conditions, *cond.DeepCopy())
}

// HandleReconciliationResult is deferred by every Reconcile. It recovers panics, computes and persists the
// Ready condition and the rest of the status via Server-Side Apply (falling back to applying only the
// conditions under a separate field owner) and emits an event when Ready transitions.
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

	if obj.GetName() == "" && obj.GetNamespace() == "" {
		// The object was not found; there is nothing to write.
		return
	}

	defer func() {
		logger.V(4).Info("Reconciliation finished", "duration", time.Since(startTime))
	}()

	generation := obj.GetGeneration()
	conditions := obj.GetConditions()

	var cond metav1.Condition
	if existing := meta.FindStatusCondition(*conditions, string(promoterConditions.Ready)); existing != nil {
		cond = *existing.DeepCopy()
	} else {
		cond = metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionTrue,
			Reason:             string(promoterConditions.ReconciliationSuccess),
			Message:            "Reconciliation successful",
			ObservedGeneration: generation,
			LastTransitionTime: metav1.Now(),
		}
	}
	if *err != nil {
		cond = metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             string(promoterConditions.ReconciliationError),
			Message:            "Reconciliation failed: " + (*err).Error(),
			ObservedGeneration: generation,
		}
	}
	preserveTransitionTime(&cond, derefPrevious(previousReady))
	writeReadyCondition(obj, cond)

	obj.SetStatusInstanceID(settings.ControllerInstanceID())
	obj.SetObservedGeneration(generation)

	clearResult := func() {
		if result != nil {
			*result = reconcile.Result{}
		}
	}

	statusApply, buildErr := buildStatusApplyConfiguration(obj, false)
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
	patchErr := c.Status().Patch(ctx, obj, ApplyPatch{ApplyConfig: statusApply}, client.FieldOwner(fieldOwner), client.ForceOwnership)
	switch {
	case patchErr == nil:
		persisted = &cond
	case k8serrors.IsNotFound(patchErr):
		logger.V(4).Info("Object not found while applying status, skipping")
		return
	default:
		logger.Error(patchErr, "failed to apply status, falling back to applying only the Ready condition")
		fallbackOwner := fieldOwner + "-fallback"

		message := "Reconciliation succeeded but failed to apply status: " + patchErr.Error()
		if *err != nil {
			message = "Reconciliation failed: " + (*err).Error()
		}
		fallbackCond := metav1.Condition{
			Type:               string(promoterConditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             string(promoterConditions.ReconciliationError),
			Message:            message,
			ObservedGeneration: generation,
		}
		preserveTransitionTime(&fallbackCond, derefPrevious(previousReady))
		writeReadyCondition(obj, fallbackCond)

		conditionsApply, condBuildErr := buildStatusApplyConfiguration(obj, true)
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
			// Every PromoterResource deep-copies to a client.Object; this is defensive only.
			objCopy = obj
		}
		fallbackErr := c.Status().Patch(ctx, objCopy, ApplyPatch{ApplyConfig: conditionsApply}, client.FieldOwner(fallbackOwner), client.ForceOwnership)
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

		persisted = &fallbackCond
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
	prev := derefPrevious(previousReady)
	if prev != nil && prev.Status == persisted.Status && prev.Reason == persisted.Reason {
		return
	}
	eventType := "Normal"
	if persisted.Status == metav1.ConditionFalse {
		eventType = "Warning"
	}
	recorder.Eventf(obj, nil, eventType, persisted.Reason, "Reconciling", persisted.Message)
}

// InheritNotReadyConditionFromObjects sets the parent's Ready condition from the first (by name) child whose
// Ready condition is missing, stale or not True. The parent is untouched when every child is Ready and current.
func InheritNotReadyConditionFromObjects[T PromoterResource](parent PromoterResource, notReadyReason promoterConditions.CommonReason, childObjs ...T) {
	children := slices.Clone(childObjs)
	slices.SortStableFunc(children, func(a, b T) int {
		return strings.Compare(a.GetName(), b.GetName())
	})

	for _, child := range children {
		kind := child.GetObjectKind().GroupVersionKind().Kind
		childReady := meta.FindStatusCondition(*child.GetConditions(), string(promoterConditions.Ready))

		var status metav1.ConditionStatus
		var message string
		switch {
		case childReady == nil:
			status = metav1.ConditionUnknown
			message = fmt.Sprintf("%s %q Ready condition is missing", kind, child.GetName())
		case childReady.ObservedGeneration != child.GetGeneration():
			status = metav1.ConditionUnknown
			message = fmt.Sprintf("%s %q Ready condition is not up to date", kind, child.GetName())
		case childReady.Status != metav1.ConditionTrue:
			status = childReady.Status
			message = fmt.Sprintf("%s %q is not Ready because %q: %s", kind, child.GetName(), childReady.Reason, childReady.Message)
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
