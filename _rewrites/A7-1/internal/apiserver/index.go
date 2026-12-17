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
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/controller"
)

var log = ctrl.Log.WithName("dashboard-apiserver")

// debounceInterval coalesces bursts of child changes for the same PromotionStrategy.
const debounceInterval = 250 * time.Millisecond

// watcherBufferSize is the per-watcher headroom for delta events beyond the initial snapshot.
const watcherBufferSize = 64

// bundleQueueName is the name of the bundle rebuild workqueue.
const bundleQueueName = "dashboard-bundles"

// BundleProvider builds bundles from a read-only cache and fans out watch events.
type BundleProvider struct {
	cache  cache.Cache
	reader client.Reader
	queue  workqueue.TypedRateLimitingInterface[types.NamespacedName]
	// watchers keyed by a unique id assigned from nextID.
	watchers map[int]*bundleWatcher
	// known: last-broadcast labels of PS keys that have emitted ADDED.
	known map[types.NamespacedName]labels.Set
	// namespace, when set, is the only namespace the cache holds.
	namespace string
	// clusterScmProviderEnabled controls whether ClusterScmProviders are watched and resolved.
	clusterScmProviderEnabled bool

	mu     sync.RWMutex
	rv     atomic.Uint64
	nextID int
}

// NewBundleProvider returns a provider that reads from (and watches) the given cache.
func NewBundleProvider(c cache.Cache, namespace string, clusterScmProviderEnabled bool) *BundleProvider {
	p := newProviderWithReader(c)
	p.cache = c
	p.namespace = namespace
	p.clusterScmProviderEnabled = clusterScmProviderEnabled
	return p
}

// newProviderWithReader returns a provider that reads from reader. It has no cache, so
// SetupInformers cannot be used with it.
func newProviderWithReader(reader client.Reader) *BundleProvider {
	p := &BundleProvider{
		reader: reader,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[types.NamespacedName](),
			workqueue.TypedRateLimitingQueueConfig[types.NamespacedName]{Name: bundleQueueName},
		),
		watchers:                  map[int]*bundleWatcher{},
		known:                     map[types.NamespacedName]labels.Set{},
		clusterScmProviderEnabled: true,
	}
	p.rv.Store(1)
	return p
}

// outOfScope reports whether namespace lies outside the namespace the cache holds.
func (p *BundleProvider) outOfScope(namespace string) bool {
	return p.namespace != "" && namespace != "" && namespace != p.namespace
}

// nextResourceVersion increments the synthetic resourceVersion and returns the new value.
func (p *BundleProvider) nextResourceVersion() string {
	return strconv.FormatUint(p.rv.Add(1), 10)
}

// currentResourceVersion returns the synthetic resourceVersion without incrementing it.
func (p *BundleProvider) currentResourceVersion() string {
	return strconv.FormatUint(p.rv.Load(), 10)
}

// childKinds returns one prototype object per kind whose changes can affect a bundle.
func (p *BundleProvider) childKinds() []client.Object {
	kinds := []client.Object{
		&promoterv1alpha1.PromotionStrategy{},
		&promoterv1alpha1.ChangeTransferPolicyHistory{},
		&promoterv1alpha1.ChangeTransferPolicy{},
		&promoterv1alpha1.RestoreActiveCommit{},
		&promoterv1alpha1.PullRequest{},
		&promoterv1alpha1.CommitStatus{},
		&promoterv1alpha1.GitRepository{},
		&promoterv1alpha1.ScmProvider{},
	}
	if p.clusterScmProviderEnabled {
		kinds = append(kinds, &promoterv1alpha1.ClusterScmProvider{})
	}
	return append(kinds, controller.GateCommitStatusKinds()...)
}

// SetupInformers registers an event handler on the cache informer of every child kind. Every
// add, update and delete enqueues the affected PromotionStrategy keys.
func (p *BundleProvider) SetupInformers(ctx context.Context) error {
	for _, obj := range p.childKinds() {
		informer, err := p.cache.GetInformer(ctx, obj)
		if err != nil {
			return fmt.Errorf("failed to get informer for %T: %w", obj, err)
		}
		_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			AddFunc: func(o any) {
				p.enqueueForObject(ctx, o)
			},
			UpdateFunc: func(_, newObj any) {
				p.enqueueForObject(ctx, newObj)
			},
			DeleteFunc: func(o any) {
				if tombstone, ok := o.(toolscache.DeletedFinalStateUnknown); ok {
					o = tombstone.Obj
				}
				p.enqueueForObject(ctx, o)
			},
		})
		if err != nil {
			return fmt.Errorf("failed to add event handler for %T: %w", obj, err)
		}
	}
	return nil
}

// Run processes the bundle queue until ctx is done.
func (p *BundleProvider) Run(ctx context.Context) {
	defer p.queue.ShutDown()

	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			p.queue.ShutDown()
		case <-stopped:
		}
	}()

	for p.processNext(ctx) {
	}
}

// processNext handles one queued key. It returns false once the queue is shut down.
func (p *BundleProvider) processNext(ctx context.Context) bool {
	key, shutdown := p.queue.Get()
	if shutdown {
		return false
	}
	defer p.queue.Done(key)

	if err := p.reconcileKey(ctx, key); err != nil {
		log.Error(err, "failed to rebuild PromotionStrategyDetails, retrying", "key", key)
		p.queue.AddRateLimited(key)
		return true
	}
	p.queue.Forget(key)
	return true
}

// reconcileKey rebuilds the bundle for key and broadcasts the resulting watch event.
func (p *BundleProvider) reconcileKey(ctx context.Context, key types.NamespacedName) error {
	bundle, err := buildBundle(ctx, p.reader, key.Namespace, key.Name, p.nextResourceVersion(), p.clusterScmProviderEnabled)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}

		p.mu.Lock()
		prevLabels, wasKnown := p.known[key]
		delete(p.known, key)
		p.mu.Unlock()

		if wasKnown {
			tombstone := &viewv1alpha1.PromotionStrategyDetails{
				ObjectMeta: metav1.ObjectMeta{
					Name:            key.Name,
					Namespace:       key.Namespace,
					Labels:          prevLabels,
					ResourceVersion: p.currentResourceVersion(),
				},
			}
			p.broadcast(watch.Event{Type: watch.Deleted, Object: tombstone}, key, prevLabels, nil)
		}
		return nil
	}

	curLabels := labels.Set(bundle.Labels)

	p.mu.Lock()
	prevLabels, wasKnown := p.known[key]
	eventType := watch.Modified
	if !wasKnown {
		eventType = watch.Added
	}
	p.known[key] = curLabels
	p.mu.Unlock()

	p.broadcast(watch.Event{Type: eventType, Object: bundle}, key, prevLabels, curLabels)
	return nil
}

// enqueueForObject queues (debounced) every PromotionStrategy key affected by obj.
func (p *BundleProvider) enqueueForObject(ctx context.Context, obj any) {
	o, ok := obj.(client.Object)
	if !ok {
		return
	}
	for _, key := range p.mapObjectToPromotionStrategies(ctx, o) {
		p.queue.AddAfter(key, debounceInterval)
	}
}

// mapObjectToPromotionStrategies returns the keys of the PromotionStrategies whose bundle
// includes (or depends on) obj.
func (p *BundleProvider) mapObjectToPromotionStrategies(ctx context.Context, obj client.Object) []types.NamespacedName {
	namespace := obj.GetNamespace()
	switch o := obj.(type) {
	case *promoterv1alpha1.PromotionStrategy:
		return keyFromRef(namespace, o.Name)
	case *promoterv1alpha1.ChangeTransferPolicy,
		*promoterv1alpha1.ChangeTransferPolicyHistory,
		*promoterv1alpha1.PullRequest,
		*promoterv1alpha1.CommitStatus:
		return keyFromLabel(namespace, obj.GetLabels())
	case *promoterv1alpha1.RestoreActiveCommit:
		return keyFromRef(namespace, o.Spec.PromotionStrategyRef.Name)
	case *promoterv1alpha1.GitRepository:
		return p.keysReferencingGitRepository(ctx, namespace, o.Name)
	case *promoterv1alpha1.ScmProvider:
		return p.keysReferencingScmProvider(ctx, scmProviderKind, namespace, o.Name)
	case *promoterv1alpha1.ClusterScmProvider:
		return p.keysReferencingScmProvider(ctx, clusterScmProviderKind, "", o.Name)
	default:
		return keyFromRef(namespace, controller.PromotionStrategyRefName(obj))
	}
}

// keyFromLabel returns the key named by the PromotionStrategy label, if set.
func keyFromLabel(namespace string, labels map[string]string) []types.NamespacedName {
	return keyFromRef(namespace, labels[promoterv1alpha1.PromotionStrategyLabel])
}

// keyFromRef returns the single key namespace/name, or nil when name is empty.
func keyFromRef(namespace, name string) []types.NamespacedName {
	if name == "" {
		return nil
	}
	return []types.NamespacedName{{Namespace: namespace, Name: name}}
}

// keysReferencingGitRepository returns the PromotionStrategies in namespace that use repoName.
func (p *BundleProvider) keysReferencingGitRepository(ctx context.Context, namespace, repoName string) []types.NamespacedName {
	var strategies promoterv1alpha1.PromotionStrategyList
	if err := p.reader.List(ctx, &strategies, client.InNamespace(namespace)); err != nil {
		log.Error(err, "failed to list PromotionStrategies referencing GitRepository",
			"namespace", namespace, "gitRepository", repoName)
		return nil
	}
	var keys []types.NamespacedName
	for _, ps := range strategies.Items {
		if ps.Spec.RepositoryReference.Name == repoName {
			keys = append(keys, types.NamespacedName{Namespace: ps.Namespace, Name: ps.Name})
		}
	}
	return keys
}

// keysReferencingScmProvider returns the PromotionStrategies whose GitRepository references the
// given provider. For a ClusterScmProvider, providerNamespace is empty and GitRepositories in all
// namespaces are considered.
func (p *BundleProvider) keysReferencingScmProvider(ctx context.Context, providerKind, providerNamespace, providerName string) []types.NamespacedName {
	var repos promoterv1alpha1.GitRepositoryList
	if err := p.reader.List(ctx, &repos, client.InNamespace(providerNamespace)); err != nil {
		log.Error(err, "failed to list GitRepositories referencing provider",
			"kind", providerKind, "namespace", providerNamespace, "name", providerName)
		return nil
	}
	var keys []types.NamespacedName
	for _, repo := range repos.Items {
		ref := repo.Spec.ScmProviderRef
		if ref.Name != providerName || !scmProviderKindMatches(ref.Kind, providerKind) {
			continue
		}
		keys = append(keys, p.keysReferencingGitRepository(ctx, repo.Namespace, repo.Name)...)
	}
	return keys
}

// scmProviderKindMatches compares a GitRepository's scmProviderRef.kind with a provider kind. An
// empty reference kind means ScmProvider (the CRD default), matching how buildBundle resolves it.
func scmProviderKindMatches(refKind, providerKind string) bool {
	if refKind == "" {
		refKind = scmProviderKind
	}
	return refKind == providerKind
}

// Get returns the bundle for namespace/name, built at the current resourceVersion.
func (p *BundleProvider) Get(ctx context.Context, namespace, name string) (*viewv1alpha1.PromotionStrategyDetails, error) {
	if p.outOfScope(namespace) {
		return nil, detailsNotFound(name)
	}
	return buildBundle(ctx, p.reader, namespace, name, p.currentResourceVersion(), p.clusterScmProviderEnabled)
}

// List returns the bundles in namespace (all namespaces when empty), optionally restricted to a
// single name, whose PromotionStrategy labels match labelSelector.
func (p *BundleProvider) List(ctx context.Context, namespace, name string, labelSelector labels.Selector) (*viewv1alpha1.PromotionStrategyDetailsList, error) {
	resourceVersion := p.currentResourceVersion()
	list := &viewv1alpha1.PromotionStrategyDetailsList{
		ListMeta: metav1.ListMeta{ResourceVersion: resourceVersion},
		Items:    []viewv1alpha1.PromotionStrategyDetails{},
	}
	if p.outOfScope(namespace) {
		return list, nil
	}

	if name != "" {
		bundle, err := p.Get(ctx, namespace, name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return list, nil
			}
			return nil, err
		}
		if matchesLabels(labelSelector, bundle.Labels) {
			list.Items = append(list.Items, *bundle)
		}
		return list, nil
	}

	var strategies promoterv1alpha1.PromotionStrategyList
	if err := p.reader.List(ctx, &strategies, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list PromotionStrategies: %w", err)
	}
	for _, ps := range strategies.Items {
		if !matchesLabels(labelSelector, ps.Labels) {
			continue
		}
		bundle, err := buildBundle(ctx, p.reader, ps.Namespace, ps.Name, resourceVersion, p.clusterScmProviderEnabled)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		list.Items = append(list.Items, *bundle)
	}
	return list, nil
}

// Watch registers a watcher for bundles matching the namespace, name and label filters. With
// sendInitial it first emits an ADDED event per current bundle, optionally followed by an
// initial-events-end bookmark. The snapshot and the registration happen atomically with respect
// to broadcasts.
func (p *BundleProvider) Watch(
	ctx context.Context,
	namespace, name string,
	labelSelector labels.Selector,
	sendInitial, sendInitialEventsBookmark bool,
) (watch.Interface, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var initial []watch.Event
	if sendInitial {
		list, err := p.List(ctx, namespace, name, labelSelector)
		if err != nil {
			return nil, err
		}
		initial = make([]watch.Event, 0, len(list.Items)+1)
		for i := range list.Items {
			initial = append(initial, watch.Event{Type: watch.Added, Object: &list.Items[i]})
		}
		if sendInitialEventsBookmark {
			initial = append(initial, watch.Event{
				Type: watch.Bookmark,
				Object: &viewv1alpha1.PromotionStrategyDetails{
					ObjectMeta: metav1.ObjectMeta{
						ResourceVersion: list.ResourceVersion,
						Annotations:     map[string]string{metav1.InitialEventsAnnotationKey: "true"},
					},
				},
			})
		}
	}

	w := &bundleWatcher{
		provider:      p,
		input:         make(chan watch.Event, len(initial)+watcherBufferSize),
		result:        make(chan watch.Event),
		done:          make(chan struct{}),
		labelSelector: labelSelector,
		namespace:     namespace,
		name:          name,
	}
	for _, ev := range initial {
		w.input <- ev
	}

	p.nextID++
	w.id = p.nextID
	p.watchers[w.id] = w

	go w.process()
	return w, nil
}

// broadcast delivers ev for key to every matching watcher, translating label-selector transitions
// into ADDED/DELETED events. Watchers that cannot keep up are stopped so their clients re-list.
func (p *BundleProvider) broadcast(ev watch.Event, key types.NamespacedName, prevLabels, curLabels labels.Set) {
	var overflowed []*bundleWatcher

	p.mu.RLock()
	for _, w := range p.watchers {
		if !w.matchesKey(key.Namespace, key.Name) {
			continue
		}
		matchesPrev := ev.Type != watch.Added && w.matchesLabels(prevLabels)
		matchesCur := ev.Type != watch.Deleted && w.matchesLabels(curLabels)

		var eventType watch.EventType
		switch {
		case matchesPrev && matchesCur:
			eventType = ev.Type
		case matchesCur:
			eventType = watch.Added
		case matchesPrev:
			eventType = watch.Deleted
		default:
			continue
		}

		// Each watcher gets its own copy: the apiserver encoder mutates TypeMeta while encoding.
		out := watch.Event{Type: eventType, Object: ev.Object.DeepCopyObject()}
		select {
		case w.input <- out:
		default:
			overflowed = append(overflowed, w)
		}
	}
	p.mu.RUnlock()

	for _, w := range overflowed {
		log.Info("stopping slow PromotionStrategyDetails watcher; client must re-list",
			"watcher", w.id, "namespace", w.namespace, "name", w.name)
		w.Stop()
	}
}

// removeWatcher unregisters the watcher with the given id.
func (p *BundleProvider) removeWatcher(id int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.watchers, id)
}

// matchesLabels reports whether lbls match selector. A nil selector matches everything.
func matchesLabels(selector labels.Selector, lbls map[string]string) bool {
	if selector == nil {
		return true
	}
	return selector.Matches(labels.Set(lbls))
}

// bundleWatcher implements watch.Interface for one registered watcher.
type bundleWatcher struct {
	provider      *BundleProvider
	input         chan watch.Event
	result        chan watch.Event
	done          chan struct{}
	labelSelector labels.Selector
	namespace     string
	name          string
	stopOnce      sync.Once
	id            int
}

var _ watch.Interface = &bundleWatcher{}

// process forwards input events to the result channel until the watcher is stopped. It is the
// only sender on, and the closer of, the result channel.
func (w *bundleWatcher) process() {
	defer close(w.result)
	for {
		select {
		case <-w.done:
			return
		case ev := <-w.input:
			select {
			case w.result <- ev:
			case <-w.done:
				return
			}
		}
	}
}

// matchesKey reports whether the watcher's namespace and name filters (empty = any) admit the key.
func (w *bundleWatcher) matchesKey(namespace, name string) bool {
	if w.namespace != "" && w.namespace != namespace {
		return false
	}
	if w.name != "" && w.name != name {
		return false
	}
	return true
}

// matchesLabels reports whether lbls match the watcher's label selector.
func (w *bundleWatcher) matchesLabels(lbls labels.Set) bool {
	return matchesLabels(w.labelSelector, lbls)
}

// Stop unregisters the watcher and ends its result stream. It is safe to call more than once and
// concurrently.
func (w *bundleWatcher) Stop() {
	w.stopOnce.Do(func() {
		if w.provider != nil {
			w.provider.removeWatcher(w.id)
		}
		close(w.done)
	})
}

// ResultChan returns the channel of watch events.
func (w *bundleWatcher) ResultChan() <-chan watch.Event {
	return w.result
}
