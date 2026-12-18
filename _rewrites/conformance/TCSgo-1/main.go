package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/workqueue"
)

const (
	group              = "promoter.argoproj.io"
	version            = "v1alpha1"
	apiVersion         = group + "/" + version
	controllerConfName = "promoter-controller-configuration"
	labelInstanceID    = "promoter.argoproj.io/instance-id"
	labelTCS           = "promoter.argoproj.io/timed-commit-status"
	labelEnvironment   = "promoter.argoproj.io/environment"
	labelCommitStatus  = "promoter.argoproj.io/commit-status"
	fieldManager       = "promoter.argoproj.io/timedcommitstatus-controller"
	psIndex            = "byPromotionStrategy"
	workers            = 4
)

var (
	gvrTCS = schema.GroupVersionResource{Group: group, Version: version, Resource: "timedcommitstatuses"}
	gvrPS  = schema.GroupVersionResource{Group: group, Version: version, Resource: "promotionstrategies"}
	gvrCS  = schema.GroupVersionResource{Group: group, Version: version, Resource: "commitstatuses"}
	gvrCC  = schema.GroupVersionResource{Group: group, Version: version, Resource: "controllerconfigurations"}
)

func main() {
	os.Exit(run())
}

func run() int {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// C-1, C-2: kubeconfig from KUBECONFIG, namespace from the current context.
	if os.Getenv("KUBECONFIG") == "" {
		log.Print("KUBECONFIG is not set")
		return 1
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
	raw, err := loader.RawConfig()
	if err != nil {
		log.Printf("cannot load kubeconfig: %v", err)
		return 1
	}
	kctx := raw.Contexts[raw.CurrentContext]
	if kctx == nil || kctx.Namespace == "" {
		log.Printf("the current kubeconfig context %q sets no namespace", raw.CurrentContext)
		return 1
	}
	namespace := kctx.Namespace
	restCfg, err := loader.ClientConfig()
	if err != nil {
		log.Printf("cannot build client config: %v", err)
		return 1
	}
	restCfg.QPS = 100
	restCfg.Burst = 200
	restCfg.UserAgent = "timedcommitstatus-controller"

	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		log.Printf("cannot create dynamic client: %v", err)
		return 1
	}
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		log.Printf("cannot create clientset: %v", err)
		return 1
	}

	// C-20: read the instance ID once at start-up.
	var instanceID string
	var cc *unstructured.Unstructured
	for attempt := 0; ; attempt++ {
		cc, err = dyn.Resource(gvrCC).Namespace(namespace).Get(ctx, controllerConfName, metav1.GetOptions{})
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return 0
		}
		if attempt >= 60 {
			log.Printf("cannot read ControllerConfiguration %s/%s: %v", namespace, controllerConfName, err)
			return 1
		}
		log.Printf("waiting for ControllerConfiguration %s/%s: %v", namespace, controllerConfName, err)
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(time.Second):
		}
	}
	instanceID, _, _ = unstructured.NestedString(cc.Object, "spec", "instanceID")
	log.Printf("starting: namespace=%q instanceID=%q", namespace, instanceID)

	c := &Controller{
		dyn:        dyn,
		kube:       kube,
		namespace:  namespace,
		instanceID: instanceID,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](500*time.Millisecond, 5*time.Minute),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "timedcommitstatus"}),
	}

	instanceSel := c.instanceSelector()
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 0, metav1.NamespaceAll,
		func(o *metav1.ListOptions) { o.LabelSelector = instanceSel })
	csFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 0, metav1.NamespaceAll,
		func(o *metav1.ListOptions) { o.LabelSelector = labelTCS + "," + instanceSel })
	ccFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 0, namespace,
		func(o *metav1.ListOptions) { o.FieldSelector = "metadata.name=" + controllerConfName })

	tcsInf := factory.ForResource(gvrTCS).Informer()
	if err := tcsInf.AddIndexers(cache.Indexers{psIndex: func(obj interface{}) ([]string, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return nil, nil
		}
		ps, _, _ := unstructured.NestedString(u.Object, "spec", "promotionStrategyRef", "name")
		return []string{u.GetNamespace() + "/" + ps}, nil
	}}); err != nil {
		log.Printf("cannot add indexer: %v", err)
		return 1
	}
	c.tcsIndexer = tcsInf.GetIndexer()
	_, _ = tcsInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) { c.enqueueObj(obj) },
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*unstructured.Unstructured)
			n, ok2 := newObj.(*unstructured.Unstructured)
			if !ok1 || !ok2 {
				return
			}
			// TCS-40: react to generation changes (status writes do not change it).
			if o.GetGeneration() != n.GetGeneration() || o.GetLabels()[labelInstanceID] != n.GetLabels()[labelInstanceID] {
				c.enqueueObj(n)
			}
		},
	})

	psInf := factory.ForResource(gvrPS).Informer()
	psHandler := func(obj interface{}) {
		if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = d.Obj
		}
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return
		}
		c.enqueueForPS(u.GetNamespace(), u.GetName())
	}
	_, _ = psInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: psHandler,
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*unstructured.Unstructured)
			n, ok2 := newObj.(*unstructured.Unstructured)
			if !ok1 || !ok2 {
				return
			}
			if psRelevantChange(o, n) {
				psHandler(n)
			}
		},
		DeleteFunc: psHandler,
	})

	csInf := csFactory.ForResource(gvrCS).Informer()
	csHandler := func(obj interface{}) {
		if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = d.Obj
		}
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return
		}
		for _, ref := range u.GetOwnerReferences() {
			if ref.Controller != nil && *ref.Controller && ref.Kind == "TimedCommitStatus" && ref.APIVersion == apiVersion {
				c.queue.Add(u.GetNamespace() + "/" + ref.Name)
			}
		}
	}
	_, _ = csInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    csHandler,
		UpdateFunc: func(_, n interface{}) { csHandler(n) },
		DeleteFunc: csHandler,
	})

	ccInf := ccFactory.ForResource(gvrCC).Informer()
	_, _ = ccInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(interface{}) { c.enqueueAll() },
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*unstructured.Unstructured)
			n, ok2 := newObj.(*unstructured.Unstructured)
			if ok1 && ok2 && o.GetResourceVersion() == n.GetResourceVersion() {
				return
			}
			c.enqueueAll()
		},
		DeleteFunc: func(interface{}) { c.enqueueAll() },
	})

	factory.Start(ctx.Done())
	csFactory.Start(ctx.Done())
	ccFactory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), tcsInf.HasSynced, psInf.HasSynced, csInf.HasSynced, ccInf.HasSynced) {
		if ctx.Err() != nil {
			return 0
		}
		log.Print("caches did not sync")
		return 1
	}
	log.Print("caches synced, starting workers")

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c.processNext(ctx) {
			}
		}()
	}

	<-ctx.Done()
	log.Print("shutting down")
	c.queue.ShutDown()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		log.Print("workers did not stop in time")
	}
	factory.Shutdown()
	csFactory.Shutdown()
	ccFactory.Shutdown()
	return 0
}

// psRelevantChange reports whether a PromotionStrategy update can affect TCS evaluations (TCS-41).
func psRelevantChange(o, n *unstructured.Unstructured) bool {
	if o.GetGeneration() != n.GetGeneration() {
		return true
	}
	if o.GetLabels()[labelInstanceID] != n.GetLabels()[labelInstanceID] {
		return true
	}
	return fmt.Sprint(hydratedByBranch(o)) != fmt.Sprint(hydratedByBranch(n))
}

func hydratedByBranch(u *unstructured.Unstructured) map[string]interface{} {
	out := map[string]interface{}{}
	envs, _, _ := unstructured.NestedSlice(u.Object, "status", "environments")
	for _, e := range envs {
		m, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		b, _ := m["branch"].(string)
		h, _, _ := unstructured.NestedFieldNoCopy(m, "active", "hydrated")
		out[b] = h
	}
	return out
}

func (c *Controller) processNext(ctx context.Context) bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)
	rctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	requeue, err := c.reconcile(rctx, key)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("evaluation of %s failed: %v", key, err)
		}
		c.queue.AddRateLimited(key)
		return true
	}
	c.queue.Forget(key)
	if requeue > 0 {
		c.queue.AddAfter(key, requeue)
	}
	return true
}

func (c *Controller) enqueueObj(obj interface{}) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		c.queue.Add(u.GetNamespace() + "/" + u.GetName())
	}
}

func (c *Controller) enqueueForPS(ns, name string) {
	objs, err := c.tcsIndexer.ByIndex(psIndex, ns+"/"+name)
	if err != nil {
		return
	}
	for _, o := range objs {
		c.enqueueObj(o)
	}
}

func (c *Controller) enqueueAll() {
	for _, o := range c.tcsIndexer.List() {
		c.enqueueObj(o)
	}
}
