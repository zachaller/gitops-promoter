package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"reflect"
	"sync"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/workqueue"
)

const (
	group                = "promoter.argoproj.io"
	apiVersion           = "promoter.argoproj.io/v1alpha1"
	controllerConfigName = "promoter-controller-configuration"
	fieldManager         = "promoter.argoproj.io/timedcommitstatus-controller"

	labelInstanceID = "promoter.argoproj.io/instance-id"
	labelTCS        = "promoter.argoproj.io/timed-commit-status"
	labelEnv        = "promoter.argoproj.io/environment"
	labelKey        = "promoter.argoproj.io/commit-status"

	psIndex = "byPromotionStrategy"
)

var (
	tcsGVR = schema.GroupVersionResource{Group: group, Version: "v1alpha1", Resource: "timedcommitstatuses"}
	psGVR  = schema.GroupVersionResource{Group: group, Version: "v1alpha1", Resource: "promotionstrategies"}
	csGVR  = schema.GroupVersionResource{Group: group, Version: "v1alpha1", Resource: "commitstatuses"}
	ccGVR  = schema.GroupVersionResource{Group: group, Version: "v1alpha1", Resource: "controllerconfigurations"}
)

type Controller struct {
	dyn          dynamic.Interface
	kube         kubernetes.Interface
	namespace    string // controller namespace
	instanceID   string
	hasInstance  bool
	queue        workqueue.TypedRateLimitingInterface[string]
	tcsInformer  cache.SharedIndexInformer
	partitionSel string
}

func main() {
	if err := run(); err != nil {
		log.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func run() error {
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, &clientcmd.ConfigOverrides{})
	raw, err := cc.RawConfig()
	if err != nil {
		return fmt.Errorf("loading kubeconfig: %w", err)
	}
	kctx, ok := raw.Contexts[raw.CurrentContext]
	if !ok || kctx == nil {
		return fmt.Errorf("kubeconfig has no current context")
	}
	if kctx.Namespace == "" {
		return fmt.Errorf("kubeconfig current context %q sets no namespace", raw.CurrentContext)
	}
	restCfg, err := cc.ClientConfig()
	if err != nil {
		return fmt.Errorf("building rest config: %w", err)
	}
	restCfg.QPS = 100
	restCfg.Burst = 200
	restCfg.Timeout = 30 * time.Second

	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	c := &Controller{dyn: dyn, kube: kube, namespace: kctx.Namespace}

	// C-20: read the instance ID once at start-up.
	for {
		id, has, err := c.readInstanceID(ctx)
		if err == nil {
			c.instanceID, c.hasInstance = id, has
			break
		}
		log.Printf("reading ControllerConfiguration: %v (retrying)", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	if c.hasInstance {
		c.partitionSel = labelInstanceID + "=" + c.instanceID
	} else {
		c.partitionSel = "!" + labelInstanceID
	}
	log.Printf("starting: namespace=%s instanceID=%q (set=%v)", c.namespace, c.instanceID, c.hasInstance)

	c.queue = workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.NewTypedItemExponentialFailureRateLimiter[string](500*time.Millisecond, 5*time.Minute),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "timedcommitstatus"},
	)

	partitionTweak := func(sel string) dynamicinformer.TweakListOptionsFunc {
		return func(o *metav1.ListOptions) { o.LabelSelector = sel }
	}

	// TimedCommitStatus informer.
	c.tcsInformer = dynamicinformer.NewFilteredDynamicInformer(dyn, tcsGVR, metav1.NamespaceAll, 0,
		cache.Indexers{
			cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			psIndex: func(obj interface{}) ([]string, error) {
				u, ok := obj.(*unstructured.Unstructured)
				if !ok {
					return nil, nil
				}
				name, _, _ := unstructured.NestedString(u.Object, "spec", "promotionStrategyRef", "name")
				return []string{u.GetNamespace() + "/" + name}, nil
			},
		}, partitionTweak(c.partitionSel)).Informer()
	_, _ = c.tcsInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) { c.enqueueObj(obj) },
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*unstructured.Unstructured)
			n, ok2 := newObj.(*unstructured.Unstructured)
			if !ok1 || !ok2 {
				return
			}
			if o.GetGeneration() != n.GetGeneration() || !reflect.DeepEqual(o.GetLabels(), n.GetLabels()) {
				c.enqueueObj(n)
			}
		},
	})

	// PromotionStrategy informer.
	psInformer := dynamicinformer.NewFilteredDynamicInformer(dyn, psGVR, metav1.NamespaceAll, 0,
		cache.Indexers{}, partitionTweak(c.partitionSel)).Informer()
	_, _ = psInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) { c.enqueueForPS(obj) },
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*unstructured.Unstructured)
			n, ok2 := newObj.(*unstructured.Unstructured)
			if !ok1 || !ok2 {
				return
			}
			if o.GetGeneration() != n.GetGeneration() ||
				!reflect.DeepEqual(o.GetLabels(), n.GetLabels()) ||
				!reflect.DeepEqual(psHydrated(o), psHydrated(n)) {
				c.enqueueForPS(n)
			}
		},
		DeleteFunc: func(obj interface{}) { c.enqueueForPS(obj) },
	})

	// CommitStatus informer (optional extra trigger, rule TCS-44 allows it): re-evaluate the owner when
	// the status of one of its CommitStatuses changes or the CommitStatus disappears.
	csInformer := dynamicinformer.NewFilteredDynamicInformer(dyn, csGVR, metav1.NamespaceAll, 0,
		cache.Indexers{}, partitionTweak(labelTCS+","+c.partitionSel)).Informer()
	_, _ = csInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*unstructured.Unstructured)
			n, ok2 := newObj.(*unstructured.Unstructured)
			if !ok1 || !ok2 {
				return
			}
			if o.GetGeneration() != n.GetGeneration() || !reflect.DeepEqual(o.Object["status"], n.Object["status"]) {
				c.enqueueOwner(n)
			}
		},
		DeleteFunc: func(obj interface{}) { c.enqueueOwner(obj) },
	})

	// ControllerConfiguration informer: re-evaluate everything when it changes (rule C-11).
	ccInformer := dynamicinformer.NewFilteredDynamicInformer(dyn, ccGVR, c.namespace, 0, cache.Indexers{},
		func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", controllerConfigName).String()
		}).Informer()
	_, _ = ccInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*unstructured.Unstructured)
			n, ok2 := newObj.(*unstructured.Unstructured)
			if !ok1 || !ok2 {
				return
			}
			if !reflect.DeepEqual(o.Object["spec"], n.Object["spec"]) {
				c.enqueueAll()
			}
		},
		AddFunc:    func(obj interface{}) { c.enqueueAll() },
		DeleteFunc: func(obj interface{}) { c.enqueueAll() },
	})

	for _, inf := range []cache.SharedIndexInformer{c.tcsInformer, psInformer, csInformer, ccInformer} {
		_ = inf.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
			log.Printf("watch error: %v", err)
		})
		go inf.Run(ctx.Done())
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c.processNext(ctx) {
			}
		}()
	}

	<-ctx.Done()
	log.Printf("shutting down")
	c.queue.ShutDown()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		log.Printf("workers did not stop in time")
	}
	return nil
}

func (c *Controller) readInstanceID(ctx context.Context) (string, bool, error) {
	cc, err := c.dyn.Resource(ccGVR).Namespace(c.namespace).Get(ctx, controllerConfigName, metav1.GetOptions{})
	if err != nil {
		return "", false, err
	}
	id, found, _ := unstructured.NestedString(cc.Object, "spec", "instanceID")
	if !found {
		return "", false, nil
	}
	return id, true, nil
}

// inPartition implements rules C-21/C-22 for a promoter object's labels.
func (c *Controller) inPartition(labels map[string]string) bool {
	v, ok := labels[labelInstanceID]
	if !c.hasInstance {
		return !ok
	}
	return ok && v == c.instanceID
}

func toUnstructured(obj interface{}) *unstructured.Unstructured {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	u, _ := obj.(*unstructured.Unstructured)
	return u
}

func (c *Controller) enqueueObj(obj interface{}) {
	u := toUnstructured(obj)
	if u == nil {
		return
	}
	c.queue.Add(u.GetNamespace() + "/" + u.GetName())
}

func (c *Controller) enqueueForPS(obj interface{}) {
	u := toUnstructured(obj)
	if u == nil {
		return
	}
	items, err := c.tcsInformer.GetIndexer().ByIndex(psIndex, u.GetNamespace()+"/"+u.GetName())
	if err != nil {
		return
	}
	for _, it := range items {
		c.enqueueObj(it)
	}
}

func (c *Controller) enqueueOwner(obj interface{}) {
	u := toUnstructured(obj)
	if u == nil {
		return
	}
	for _, ref := range u.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.Kind == "TimedCommitStatus" && ref.APIVersion == apiVersion {
			c.queue.Add(u.GetNamespace() + "/" + ref.Name)
		}
	}
}

func (c *Controller) enqueueAll() {
	for _, it := range c.tcsInformer.GetStore().List() {
		c.enqueueObj(it)
	}
}

func (c *Controller) processNext(ctx context.Context) bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)
	after, err := c.reconcile(ctx, key)
	if ctx.Err() != nil {
		return true
	}
	if err != nil {
		log.Printf("evaluating %s: %v", key, err)
		c.queue.AddRateLimited(key)
		return true
	}
	c.queue.Forget(key)
	if after > 0 {
		c.queue.AddAfter(key, after)
	}
	return true
}

func isNotFound(err error) bool { return apierrors.IsNotFound(err) }
