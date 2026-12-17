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

package apiserver

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/controller"
)

const (
	scmProviderKind        = "ScmProvider"
	clusterScmProviderKind = "ClusterScmProvider"
	promotionStrategyKind  = "PromotionStrategy"
)

// detailsUIDNamespace seeds the UUIDv5 derivation of bundle UIDs.
var detailsUIDNamespace = uuid.MustParse("6f0c3b9e-1c2d-4f7a-9b5e-2a1d3c4e5f60")

// detailsUID derives a stable bundle UID from the PromotionStrategy UID. It is deterministic but
// distinct from the PromotionStrategy UID, so clients never confuse the two objects.
func detailsUID(psUID types.UID) types.UID {
	return types.UID(uuid.NewSHA1(detailsUIDNamespace, []byte(psUID)).String())
}

// detailsNotFound is the NotFound error returned for a missing (or out-of-scope) bundle.
func detailsNotFound(name string) error {
	return apierrors.NewNotFound(viewv1alpha1.Resource(detailsResource), name)
}

// buildBundle assembles the PromotionStrategyDetails bundle for one PromotionStrategy.
func buildBundle(
	ctx context.Context,
	reader client.Reader,
	namespace, name, resourceVersion string,
	clusterScmProviderEnabled bool,
) (*viewv1alpha1.PromotionStrategyDetails, error) {
	var ps promoterv1alpha1.PromotionStrategy
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &ps); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, detailsNotFound(name)
		}
		return nil, fmt.Errorf("failed to get PromotionStrategy %s/%s: %w", namespace, name, err)
	}

	bundle := &viewv1alpha1.PromotionStrategyDetails{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			ResourceVersion:   resourceVersion,
			CreationTimestamp: ps.CreationTimestamp,
			Labels:            ps.Labels,
			UID:               detailsUID(ps.UID),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: promoterv1alpha1.GroupVersion.String(),
				Kind:       promotionStrategyKind,
				Name:       ps.Name,
				UID:        ps.UID,
			}},
		},
	}

	// Consumers reconstruct per-environment state from the CTPs; the PS status is redundant.
	ps.Status = promoterv1alpha1.PromotionStrategyStatus{}
	bundle.PromotionStrategy = ps

	byLabel := []client.ListOption{
		client.InNamespace(namespace),
		client.MatchingLabels{promoterv1alpha1.PromotionStrategyLabel: name},
	}

	var ctps promoterv1alpha1.ChangeTransferPolicyList
	if err := reader.List(ctx, &ctps, byLabel...); err != nil {
		return nil, fmt.Errorf("failed to list ChangeTransferPolicies: %w", err)
	}
	bundle.ChangeTransferPolicies = nilIfEmpty(ctps.Items)

	var histories promoterv1alpha1.ChangeTransferPolicyHistoryList
	if err := reader.List(ctx, &histories, byLabel...); err != nil {
		return nil, fmt.Errorf("failed to list ChangeTransferPolicyHistories: %w", err)
	}
	bundle.ChangeTransferPolicyHistories = nilIfEmpty(histories.Items)

	var prs promoterv1alpha1.PullRequestList
	if err := reader.List(ctx, &prs, byLabel...); err != nil {
		return nil, fmt.Errorf("failed to list PullRequests: %w", err)
	}
	bundle.PullRequests = nilIfEmpty(prs.Items)

	var commitStatuses promoterv1alpha1.CommitStatusList
	if err := reader.List(ctx, &commitStatuses, byLabel...); err != nil {
		return nil, fmt.Errorf("failed to list CommitStatuses: %w", err)
	}
	bundle.CommitStatuses = nilIfEmpty(commitStatuses.Items)

	var racs promoterv1alpha1.RestoreActiveCommitList
	if err := reader.List(ctx, &racs, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list RestoreActiveCommits: %w", err)
	}
	matchingRACs := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(racs.Items))
	for _, rac := range racs.Items {
		if rac.Spec.PromotionStrategyRef.Name == name {
			matchingRACs = append(matchingRACs, rac)
		}
	}
	bundle.RestoreActiveCommits = nilIfEmpty(matchingRACs)

	if err := attachGateCommitStatuses(ctx, reader, namespace, name, bundle); err != nil {
		return nil, err
	}

	if err := attachGitConfig(ctx, reader, namespace, &ps, bundle, clusterScmProviderEnabled); err != nil {
		return nil, err
	}

	return bundle, nil
}

// attachGateCommitStatuses lists every commit-status gate kind that references the PromotionStrategy
// through the PromotionStrategyRefField index.
func attachGateCommitStatuses(ctx context.Context, reader client.Reader, namespace, name string, bundle *viewv1alpha1.PromotionStrategyDetails) error {
	byRef := []client.ListOption{
		client.InNamespace(namespace),
		client.MatchingFields{controller.PromotionStrategyRefField: name},
	}

	var argocd promoterv1alpha1.ArgoCDCommitStatusList
	if err := reader.List(ctx, &argocd, byRef...); err != nil {
		return fmt.Errorf("failed to list ArgoCDCommitStatuses: %w", err)
	}
	bundle.ArgoCDCommitStatuses = nilIfEmpty(argocd.Items)

	var git promoterv1alpha1.GitCommitStatusList
	if err := reader.List(ctx, &git, byRef...); err != nil {
		return fmt.Errorf("failed to list GitCommitStatuses: %w", err)
	}
	bundle.GitCommitStatuses = nilIfEmpty(git.Items)

	var timed promoterv1alpha1.TimedCommitStatusList
	if err := reader.List(ctx, &timed, byRef...); err != nil {
		return fmt.Errorf("failed to list TimedCommitStatuses: %w", err)
	}
	bundle.TimedCommitStatuses = nilIfEmpty(timed.Items)

	var webRequest promoterv1alpha1.WebRequestCommitStatusList
	if err := reader.List(ctx, &webRequest, byRef...); err != nil {
		return fmt.Errorf("failed to list WebRequestCommitStatuses: %w", err)
	}
	bundle.WebRequestCommitStatuses = nilIfEmpty(webRequest.Items)

	var dependents promoterv1alpha1.DependentsSuccessfulCommitStatusList
	if err := reader.List(ctx, &dependents, byRef...); err != nil {
		return fmt.Errorf("failed to list DependentsSuccessfulCommitStatuses: %w", err)
	}
	bundle.DependentsSuccessfulCommitStatuses = nilIfEmpty(dependents.Items)

	var scheduled promoterv1alpha1.ScheduledCommitStatusList
	if err := reader.List(ctx, &scheduled, byRef...); err != nil {
		return fmt.Errorf("failed to list ScheduledCommitStatuses: %w", err)
	}
	bundle.ScheduledCommitStatuses = nilIfEmpty(scheduled.Items)

	return nil
}

// attachGitConfig resolves the GitRepository referenced by the PromotionStrategy and, through it,
// the (Cluster)ScmProvider. Missing objects are skipped silently.
func attachGitConfig(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	ps *promoterv1alpha1.PromotionStrategy,
	bundle *viewv1alpha1.PromotionStrategyDetails,
	clusterScmProviderEnabled bool,
) error {
	repoName := ps.Spec.RepositoryReference.Name
	if repoName == "" {
		return nil
	}

	var gitRepo promoterv1alpha1.GitRepository
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: repoName}, &gitRepo); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get GitRepository %s/%s: %w", namespace, repoName, err)
	}
	bundle.GitRepository = &gitRepo

	return attachScmProvider(ctx, reader, namespace, &gitRepo, bundle, clusterScmProviderEnabled)
}

// attachScmProvider resolves the ScmProvider or ClusterScmProvider referenced by gitRepo. The
// credentials Secret is never read.
func attachScmProvider(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	gitRepo *promoterv1alpha1.GitRepository,
	bundle *viewv1alpha1.PromotionStrategyDetails,
	clusterScmProviderEnabled bool,
) error {
	ref := gitRepo.Spec.ScmProviderRef

	if ref.Kind == clusterScmProviderKind {
		if !clusterScmProviderEnabled {
			return nil
		}
		var provider promoterv1alpha1.ClusterScmProvider
		if err := reader.Get(ctx, client.ObjectKey{Name: ref.Name}, &provider); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("failed to get ClusterScmProvider %s: %w", ref.Name, err)
		}
		bundle.ClusterScmProvider = &provider
		return nil
	}

	var provider promoterv1alpha1.ScmProvider
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, &provider); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get ScmProvider %s/%s: %w", namespace, ref.Name, err)
	}
	bundle.ScmProvider = &provider
	return nil
}

// nilIfEmpty returns nil for an empty slice so bundle JSON omits empty arrays.
func nilIfEmpty[T any](items []T) []T {
	if len(items) == 0 {
		return nil
	}
	return items
}
