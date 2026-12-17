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
	"maps"
	"reflect"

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
	promotionStrategyKind  = "PromotionStrategy"
	scmProviderKind        = "ScmProvider"
	clusterScmProviderKind = "ClusterScmProvider"
)

// detailsUIDNamespace seeds the UUIDv5 derivation of bundle UIDs.
var detailsUIDNamespace = uuid.MustParse("6f0c3b9e-1c2d-4f7a-9b5e-2a1d3c4e5f60")

// detailsUID derives the bundle UID from the PromotionStrategy UID. It is deterministic and differs
// from the PromotionStrategy UID, so clients never confuse the two objects.
func detailsUID(psUID types.UID) types.UID {
	return types.UID(uuid.NewSHA1(detailsUIDNamespace, []byte(psUID)).String())
}

// notFound is the NotFound error returned for a missing (or out of scope) bundle.
func notFound(name string) error {
	return apierrors.NewNotFound(viewv1alpha1.Resource(resourceName), name)
}

// buildBundle assembles the bundle for one PromotionStrategy.
func buildBundle(ctx context.Context, reader client.Reader, namespace, name, resourceVersion string, clusterScmProviderEnabled bool) (*viewv1alpha1.PromotionStrategyDetails, error) {
	var ps promoterv1alpha1.PromotionStrategy
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &ps); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, notFound(name)
		}
		return nil, fmt.Errorf("failed to get PromotionStrategy %s/%s: %w", namespace, name, err)
	}

	// Consumers reconstruct per-environment state from the CTPs.
	ps.Status = promoterv1alpha1.PromotionStrategyStatus{}

	bundle := &viewv1alpha1.PromotionStrategyDetails{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			ResourceVersion:   resourceVersion,
			CreationTimestamp: ps.CreationTimestamp,
			Labels:            maps.Clone(ps.Labels),
			UID:               detailsUID(ps.UID),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: promoterv1alpha1.GroupVersion.String(),
				Kind:       promotionStrategyKind,
				Name:       ps.Name,
				UID:        ps.UID,
			}},
		},
		PromotionStrategy: ps,
	}

	inNamespace := client.InNamespace(namespace)
	byLabel := client.MatchingLabels{promoterv1alpha1.PromotionStrategyLabel: name}

	var ctps promoterv1alpha1.ChangeTransferPolicyList
	if err := reader.List(ctx, &ctps, inNamespace, byLabel); err != nil {
		return nil, fmt.Errorf("failed to list ChangeTransferPolicies: %w", err)
	}
	bundle.ChangeTransferPolicies = nilIfEmpty(ctps.Items)

	var histories promoterv1alpha1.ChangeTransferPolicyHistoryList
	if err := reader.List(ctx, &histories, inNamespace, byLabel); err != nil {
		return nil, fmt.Errorf("failed to list ChangeTransferPolicyHistories: %w", err)
	}
	bundle.ChangeTransferPolicyHistories = nilIfEmpty(histories.Items)

	var pullRequests promoterv1alpha1.PullRequestList
	if err := reader.List(ctx, &pullRequests, inNamespace, byLabel); err != nil {
		return nil, fmt.Errorf("failed to list PullRequests: %w", err)
	}
	bundle.PullRequests = nilIfEmpty(pullRequests.Items)

	var commitStatuses promoterv1alpha1.CommitStatusList
	if err := reader.List(ctx, &commitStatuses, inNamespace, byLabel); err != nil {
		return nil, fmt.Errorf("failed to list CommitStatuses: %w", err)
	}
	bundle.CommitStatuses = nilIfEmpty(commitStatuses.Items)

	var restores promoterv1alpha1.RestoreActiveCommitList
	if err := reader.List(ctx, &restores, inNamespace); err != nil {
		return nil, fmt.Errorf("failed to list RestoreActiveCommits: %w", err)
	}
	var matchingRestores []promoterv1alpha1.RestoreActiveCommit
	for _, rac := range restores.Items {
		if rac.Spec.PromotionStrategyRef.Name == name {
			matchingRestores = append(matchingRestores, rac)
		}
	}
	bundle.RestoreActiveCommits = nilIfEmpty(matchingRestores)

	if err := attachGateManagers(ctx, reader, namespace, name, bundle); err != nil {
		return nil, err
	}

	if err := attachGitConfig(ctx, reader, namespace, &ps, bundle, clusterScmProviderEnabled); err != nil {
		return nil, err
	}

	return bundle, nil
}

// attachGateManagers lists every gate commit-status kind (controller.GateCommitStatusKinds) that
// references the PromotionStrategy through the indexed spec.promotionStrategyRef.name field, and
// stores the items in the bundle's []T field whose element type is that kind.
func attachGateManagers(ctx context.Context, reader client.Reader, namespace, name string, bundle *viewv1alpha1.PromotionStrategyDetails) error {
	bundleValue := reflect.ValueOf(bundle).Elem()
	for _, gate := range controller.GateCommitStatusKinds() {
		field, ok := bundleSliceFieldFor(bundleValue.Type(), reflect.TypeOf(gate))
		if !ok {
			log.Info("PromotionStrategyDetails has no field for gate kind; skipping", "kind", fmt.Sprintf("%T", gate))
			continue
		}

		list, err := newListFor(gate)
		if err != nil {
			return err
		}
		if err := reader.List(ctx, list, client.InNamespace(namespace),
			client.MatchingFields{controller.PromotionStrategyRefField: name}); err != nil {
			return fmt.Errorf("failed to list %s: %w", field.Name, err)
		}

		items := reflect.ValueOf(list).Elem().FieldByName("Items")
		target := bundleValue.FieldByIndex(field.Index)
		if !items.IsValid() || items.Len() == 0 {
			target.Set(reflect.Zero(target.Type()))
			continue
		}
		target.Set(items)
	}
	return nil
}

// bundleSliceFieldFor finds the PromotionStrategyDetails field of type []T where obj is a *T.
func bundleSliceFieldFor(bundleType reflect.Type, objType reflect.Type) (reflect.StructField, bool) {
	if objType.Kind() == reflect.Pointer {
		objType = objType.Elem()
	}
	for i := range bundleType.NumField() {
		field := bundleType.Field(i)
		if field.Type.Kind() == reflect.Slice && field.Type.Elem() == objType {
			return field, true
		}
	}
	return reflect.StructField{}, false
}

// newListFor returns an empty list object (<Kind>List) for obj's kind from the package Scheme.
func newListFor(obj client.Object) (client.ObjectList, error) {
	gvks, _, err := Scheme.ObjectKinds(obj)
	if err != nil || len(gvks) == 0 {
		return nil, fmt.Errorf("failed to resolve kind for %T: %w", obj, err)
	}
	gvk := gvks[0]
	listObj, err := Scheme.New(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err != nil {
		return nil, fmt.Errorf("failed to create list for %s: %w", gvk.Kind, err)
	}
	list, ok := listObj.(client.ObjectList)
	if !ok {
		return nil, fmt.Errorf("%T is not a client.ObjectList", listObj)
	}
	return list, nil
}

// attachGitConfig resolves the PromotionStrategy's GitRepository and its SCM provider. A missing
// GitRepository is not an error: the bundle simply omits it.
func attachGitConfig(ctx context.Context, reader client.Reader, namespace string, ps *promoterv1alpha1.PromotionStrategy, bundle *viewv1alpha1.PromotionStrategyDetails, clusterScmProviderEnabled bool) error {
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

// attachScmProvider resolves the (Cluster)ScmProvider referenced by gitRepo. The credentials Secret
// is never read.
func attachScmProvider(ctx context.Context, reader client.Reader, namespace string, gitRepo *promoterv1alpha1.GitRepository, bundle *viewv1alpha1.PromotionStrategyDetails, clusterScmProviderEnabled bool) error {
	ref := gitRepo.Spec.ScmProviderRef
	if ref.Name == "" {
		return nil
	}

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
