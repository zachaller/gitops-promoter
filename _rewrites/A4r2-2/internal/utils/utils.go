package utils

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// nonAlphanumericRun matches every maximal run of characters outside [a-zA-Z0-9].
var nonAlphanumericRun = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// historyNameSuffix is appended to a ChangeTransferPolicy name to form its history object's name.
const historyNameSuffix = "-history"

// TruncateString returns the first length runes of str (the whole string when shorter).
// A non-positive length yields an empty string.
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

// TruncateStringFromBeginning returns the last length runes of str. The input is converted to runes first, so
// the result is always valid UTF-8. A non-positive length yields an empty string.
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

// kubeSafeStem replaces every run of non-alphanumeric characters with a single dash and lowercases the result.
func kubeSafeStem(name string) string {
	return strings.ToLower(nonAlphanumericRun.ReplaceAllString(name, "-"))
}

// fnvHex returns the FNV-1a 32-bit hash of data as lowercase, unpadded hex.
func fnvHex(data string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(data))
	return strconv.FormatUint(uint64(h.Sum32()), 16)
}

// joinStemAndHash trims and truncates stem so that "<stem>-<hash>" fits in a DNS-1123 subdomain.
func joinStemAndHash(stem, hash string) string {
	budget := validation.DNS1123SubdomainMaxLength - len(hash) - 1
	stem = strings.Trim(stem, "-")
	if stem == "" {
		stem = "x"
	}
	stem = strings.TrimRight(TruncateString(stem, budget), "-")
	if stem == "" {
		stem = "x"
	}
	return stem + "-" + hash
}

// KubeSafeUniqueName returns a deterministic DNS-1123 subdomain derived from name, ending in "-<fnv hash>".
func KubeSafeUniqueName(name string) string {
	stem := kubeSafeStem(name)
	return joinStemAndHash(stem, fnvHex(stem))
}

// GetPullRequestName returns the raw (unsanitized) PullRequest name for a promotion.
func GetPullRequestName(repoOwner, repoName, pcProposedBranch, pcActiveBranch string) string {
	return fmt.Sprintf("%s-%s-%s-%s", repoOwner, repoName, pcProposedBranch, pcActiveBranch)
}

// repoOwnerAndName returns the owner (or namespace/project) and name of the first SCM set on the GitRepository.
func repoOwnerAndName(gitRepo *promoterv1alpha1.GitRepository) (string, string, error) {
	if gitRepo == nil {
		return "", "", errors.New("unsupported git repository type")
	}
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

// PullRequestName returns the name of the PullRequest promoting proposedBranch into activeBranch. The readable
// stem matches LegacyPullRequestName; the hash is computed over "<GitRepository name>:<proposed>:<active>".
func PullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error) {
	owner, name, err := repoOwnerAndName(gitRepo)
	if err != nil {
		return "", err
	}
	stem := kubeSafeStem(GetPullRequestName(owner, name, proposedBranch, activeBranch))
	hash := fnvHex(gitRepo.Name + ":" + proposedBranch + ":" + activeBranch)
	return joinStemAndHash(stem, hash), nil
}

// LegacyPullRequestName returns the PullRequest name used before PullRequestName existed.
func LegacyPullRequestName(gitRepo *promoterv1alpha1.GitRepository, proposedBranch, activeBranch string) (string, error) {
	owner, name, err := repoOwnerAndName(gitRepo)
	if err != nil {
		return "", err
	}
	return KubeSafeUniqueName(GetPullRequestName(owner, name, proposedBranch, activeBranch)), nil
}

// GetChangeTransferPolicyName returns the raw ChangeTransferPolicy name "<ps>-<branch>".
func GetChangeTransferPolicyName(promotionStrategyName, environmentBranch string) string {
	return promotionStrategyName + "-" + environmentBranch
}

// ChangeTransferPolicyNameForEnvironment returns the Kubernetes-safe ChangeTransferPolicy name for an environment.
func ChangeTransferPolicyNameForEnvironment(promotionStrategyName, environmentBranch string) string {
	return KubeSafeUniqueName(GetChangeTransferPolicyName(promotionStrategyName, environmentBranch))
}

// GetChangeTransferPolicyHistoryName returns the ChangeTransferPolicyHistory name for a ChangeTransferPolicy.
func GetChangeTransferPolicyHistoryName(ctpName string) string {
	stem := TruncateStringFromBeginning(ctpName, validation.DNS1123SubdomainMaxLength-len(historyNameSuffix))
	stem = strings.TrimLeft(stem, "-")
	if stem == "" {
		stem = "x"
	}
	return stem + historyNameSuffix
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

// GetScmProviderFromGitRepository fetches the ScmProvider or ClusterScmProvider referenced by the GitRepository
// and checks that it is configured for the repository's SCM type.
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

	if !providerMatchesRepository(repositoryRef, provider.GetSpec()) {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}
	return provider, nil
}

// providerMatchesRepository reports whether every SCM type set on the repository is also configured on the provider.
func providerMatchesRepository(repo *promoterv1alpha1.GitRepository, spec *promoterv1alpha1.ClusterScmProviderSpec) bool {
	rs := repo.Spec
	switch {
	case rs.GitHub != nil && spec.GitHub == nil,
		rs.GitLab != nil && spec.GitLab == nil,
		rs.Forgejo != nil && spec.Forgejo == nil,
		rs.Gitea != nil && spec.Gitea == nil,
		rs.BitbucketCloud != nil && spec.BitbucketCloud == nil,
		rs.BitbucketDataCenter != nil && spec.BitbucketDataCenter == nil,
		rs.AzureDevOps != nil && spec.AzureDevOps == nil,
		rs.Fake != nil && spec.Fake == nil:
		return false
	}
	return true
}

// GetGitRepositoryFromObjectKey fetches a GitRepository; the client error is returned unwrapped.
func GetGitRepositoryFromObjectKey(ctx context.Context, k8sClient client.Client, objectKey client.ObjectKey) (*promoterv1alpha1.GitRepository, error) {
	var gitRepo promoterv1alpha1.GitRepository
	if err := k8sClient.Get(ctx, objectKey, &gitRepo); err != nil {
		return nil, err //nolint:wrapcheck // returned as is by contract
	}
	return &gitRepo, nil
}

// GetScmProviderAndSecretFromRepositoryReference returns the SCM provider and its credentials Secret for the
// GitRepository referenced from obj's namespace.
func GetScmProviderAndSecretFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, error) {
	provider, secret, _, err := GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, k8sClient, settingsMgr, repositoryRef, obj)
	if err != nil {
		return nil, nil, err
	}
	return provider, secret, nil
}

// GetScmProviderSecretAndGitRepositoryFromRepositoryReference is GetScmProviderAndSecretFromRepositoryReference
// that also returns the GitRepository it read.
func GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, repositoryRef promoterv1alpha1.ObjectReference, obj metav1.Object) (promoterv1alpha1.GenericScmProvider, *v1.Secret, *promoterv1alpha1.GitRepository, error) {
	gitRepo, err := GetGitRepositoryFromObjectKey(ctx, k8sClient, client.ObjectKey{Namespace: obj.GetNamespace(), Name: repositoryRef.Name})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	provider, err := GetScmProviderFromGitRepository(ctx, k8sClient, settingsMgr, gitRepo, obj)
	if err != nil {
		return nil, nil, nil, err
	}

	kind := provider.GetObjectKind().GroupVersionKind().Kind
	if kind == "" {
		kind = gitRepo.Spec.ScmProviderRef.Kind
	}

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
