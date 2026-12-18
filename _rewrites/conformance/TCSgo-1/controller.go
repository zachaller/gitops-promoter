package main

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

const (
	defaultRequeue  = time.Hour
	maxPendingDelay = time.Minute
)

type Controller struct {
	dyn        dynamic.Interface
	kube       kubernetes.Interface
	namespace  string
	instanceID string // "" means no instance ID (the CRD forbids an empty value)
	queue      workqueue.TypedRateLimitingInterface[string]
	tcsIndexer cache.Indexer
}

type condition struct {
	Status  string
	Reason  string
	Message string
}

// instanceSelector returns the label selector of the objects this instance may see (C-21, C-22).
func (c *Controller) instanceSelector() string {
	if c.instanceID == "" {
		return "!" + labelInstanceID
	}
	return labelInstanceID + "=" + c.instanceID
}

func (c *Controller) visible(u *unstructured.Unstructured) bool {
	v, ok := u.GetLabels()[labelInstanceID]
	if c.instanceID == "" {
		return !ok
	}
	return ok && v == c.instanceID
}

// evalResult is what a successful evaluation produced.
type evalResult struct {
	envs     []interface{}
	children []*unstructured.Unstructured
	requeue  time.Duration
}

func (c *Controller) reconcile(ctx context.Context, key string) (time.Duration, error) {
	ns, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return 0, nil
	}
	t, err := c.dyn.Resource(gvrTCS).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil // TCS-1
	}
	if err != nil {
		return 0, err
	}
	if !c.visible(t) {
		return 0, nil // C-21 / C-22
	}

	res, evalErr := c.evaluate(ctx, t)
	var ready condition
	if evalErr != nil {
		ready = condition{Status: "False", Reason: "ReconciliationError", Message: "Reconciliation failed: " + evalErr.Error()}
	} else {
		ready = childReadiness(res.children)
	}
	var envs []interface{}
	setEnvs := evalErr == nil
	if setEnvs {
		envs = res.envs
	}
	if err := c.writeStatus(ctx, t, setEnvs, envs, ready); err != nil {
		if evalErr != nil {
			return 0, fmt.Errorf("%v; additionally failed to write status: %w", evalErr, err)
		}
		return 0, fmt.Errorf("failed to write status: %w", err)
	}
	if evalErr != nil {
		return 0, evalErr
	}
	return res.requeue, nil
}

func (c *Controller) evaluate(ctx context.Context, t *unstructured.Unstructured) (*evalResult, error) {
	ns := t.GetNamespace()

	// TCS-2 / C-25: instance ID drift check, against the current ControllerConfiguration.
	cc, err := c.dyn.Resource(gvrCC).Namespace(c.namespace).Get(ctx, controllerConfName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get ControllerConfiguration %q in namespace %q: %w", controllerConfName, c.namespace, err)
	}
	curID, _, _ := unstructured.NestedString(cc.Object, "spec", "instanceID")
	if curID != c.instanceID {
		return nil, fmt.Errorf("instance ID drift: ControllerConfiguration %q spec.instanceID is %q but this controller started with %q; restart the controller",
			controllerConfName, curID, c.instanceID)
	}
	requeue := defaultRequeue
	if s, found, _ := unstructured.NestedString(cc.Object, "spec", "timedCommitStatus", "workQueue", "requeueDuration"); found {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			requeue = d
		}
	}

	// TCS-3: the PromotionStrategy.
	psName, _, _ := unstructured.NestedString(t.Object, "spec", "promotionStrategyRef", "name")
	ps, err := c.dyn.Resource(gvrPS).Namespace(ns).Get(ctx, psName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get PromotionStrategy %q: %w", psName, err)
	}
	if err != nil || !c.visible(ps) {
		return nil, fmt.Errorf("PromotionStrategy %q not found in namespace %q", psName, ns)
	}
	gitRepo, _, _ := unstructured.NestedString(ps.Object, "spec", "gitRepositoryRef", "name")

	type activeInfo struct {
		sha        string
		commitTime string
		hasTime    bool
	}
	psEnvs := map[string]activeInfo{}
	psStatusEnvs, _, _ := unstructured.NestedSlice(ps.Object, "status", "environments")
	for _, e := range psStatusEnvs {
		m, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		b, _ := m["branch"].(string)
		if _, dup := psEnvs[b]; dup {
			continue
		}
		sha, _, _ := unstructured.NestedString(m, "active", "hydrated", "sha")
		ct, found, _ := unstructured.NestedString(m, "active", "hydrated", "commitTime")
		psEnvs[b] = activeInfo{sha: sha, commitTime: ct, hasTime: found && ct != ""}
	}

	// Phases before this evaluation (TCS-4.6).
	prevPhase := map[string]string{}
	prevEnvs, _, _ := unstructured.NestedSlice(t.Object, "status", "environments")
	for _, e := range prevEnvs {
		if m, ok := e.(map[string]interface{}); ok {
			b, _ := m["branch"].(string)
			p, _ := m["phase"].(string)
			prevPhase[b] = p
		}
	}

	key, _, _ := unstructured.NestedString(t.Object, "spec", "key")
	if key == "" {
		key = "timer"
	}
	publishTo, hasPublishTo, _ := unstructured.NestedFieldCopy(t.Object, "spec", "publishTo")

	specEnvs, _, _ := unstructured.NestedSlice(t.Object, "spec", "environments")
	res := &evalResult{envs: []interface{}{}}
	written := map[string]bool{}
	seenBranch := map[string]bool{}
	var minRemaining time.Duration = -1
	now := time.Now()

	for _, e := range specEnvs {
		m, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		branch, _ := m["branch"].(string)
		durStr, _ := m["duration"].(string)
		if seenBranch[branch] {
			continue // status.environments is a map keyed by branch; first entry wins
		}
		seenBranch[branch] = true

		info, ok := psEnvs[branch]
		if !ok || info.sha == "" || !info.hasTime {
			continue // TCS-4.1
		}
		dur, err := time.ParseDuration(durStr)
		if err != nil {
			return nil, fmt.Errorf("invalid duration %q for environment %q: %w", durStr, branch, err)
		}
		commitTime, err := time.Parse(time.RFC3339Nano, info.commitTime)
		if err != nil {
			return nil, fmt.Errorf("invalid commitTime %q in PromotionStrategy %q for environment %q: %w", info.commitTime, psName, branch, err)
		}
		elapsed := now.Sub(commitTime)
		phase := "pending"
		if elapsed >= dur {
			phase = "success"
		}
		remaining := dur - elapsed
		if remaining < 0 {
			remaining = 0
		}
		if phase == "pending" && remaining > 0 && (minRemaining < 0 || remaining < minRemaining) {
			minRemaining = remaining
		}
		res.envs = append(res.envs, map[string]interface{}{
			"branch":                  branch,
			"sha":                     info.sha,
			"commitTime":              info.commitTime,
			"requiredDuration":        dur.String(),
			"phase":                   phase,
			"atMostDurationRemaining": remaining.String(),
		})

		// TCS-20 / TCS-21.
		var description string
		if phase == "success" {
			description = fmt.Sprintf("Time-based gate requirement met for %s environment", branch)
		} else {
			description = fmt.Sprintf("Waiting for %s duration gate to complete on %s environment", dur.String(), branch)
		}
		csName := SafeName(t.GetName() + "-" + branch + "-timed")
		labels := map[string]interface{}{
			labelTCS:          SafeLabel(t.GetName()),
			labelEnvironment:  SafeLabel(branch),
			labelCommitStatus: key,
		}
		if c.instanceID != "" {
			labels[labelInstanceID] = c.instanceID
		}
		spec := map[string]interface{}{
			"gitRepositoryRef": map[string]interface{}{"name": gitRepo},
			"name":             key + "/" + branch,
			"sha":              info.sha,
			"phase":            phase,
			"description":      description,
		}
		if hasPublishTo {
			if publishTo == nil {
				publishTo = []interface{}{}
			}
			spec["publishTo"] = publishTo
		}
		cs := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": apiVersion,
			"kind":       "CommitStatus",
			"metadata": map[string]interface{}{
				"name":      csName,
				"namespace": ns,
				"labels":    labels,
				"ownerReferences": []interface{}{map[string]interface{}{
					"apiVersion":         apiVersion,
					"kind":               "TimedCommitStatus",
					"name":               t.GetName(),
					"uid":                string(t.GetUID()),
					"controller":         true,
					"blockOwnerDeletion": true,
				}},
			},
			"spec": spec,
		}}
		out, err := c.dyn.Resource(gvrCS).Namespace(ns).Apply(ctx, csName, cs, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
		if err != nil {
			return nil, fmt.Errorf("failed to create or update CommitStatus %q for environment %q: %w", csName, branch, err)
		}
		res.children = append(res.children, out)
		written[csName] = true

		// TCS-4.6 / TCS-30.
		old, had := prevPhase[branch]
		if !had || old == "" {
			old = "<none>"
		}
		if old != phase {
			c.event(ctx, t, corev1.EventTypeNormal, "CommitStatusPhaseChanged",
				fmt.Sprintf("Commit status %q for environment branch %s changed from %s to %s", key, branch, old, phase))
		}
	}

	// TCS-5 / TCS-25: orphans.
	list, err := c.dyn.Resource(gvrCS).Namespace(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labelTCS + "=" + SafeLabel(t.GetName()) + "," + c.instanceSelector(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list CommitStatuses: %w", err)
	}
	for i := range list.Items {
		cs := &list.Items[i]
		if written[cs.GetName()] || cs.GetLabels()[labelTCS] != SafeLabel(t.GetName()) {
			continue
		}
		ctrl := metav1.GetControllerOfNoCopy(cs)
		if ctrl == nil || ctrl.UID != t.GetUID() {
			continue
		}
		uid := cs.GetUID()
		err := c.dyn.Resource(gvrCS).Namespace(ns).Delete(ctx, cs.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to delete orphaned CommitStatus %q: %w", cs.GetName(), err)
		}
		c.event(ctx, t, corev1.EventTypeNormal, "OrphanedCommitStatusDeleted", "Deleted orphaned CommitStatus "+cs.GetName())
	}

	// TCS-42.
	res.requeue = requeue
	if minRemaining > 0 {
		d := minRemaining + 100*time.Millisecond
		if d > maxPendingDelay {
			d = maxPendingDelay
		}
		if d < res.requeue {
			res.requeue = d
		}
	}
	return res, nil
}

// childReadiness implements rule C-33 for the CommitStatuses written by an evaluation.
func childReadiness(children []*unstructured.Unstructured) condition {
	sorted := append([]*unstructured.Unstructured(nil), children...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].GetName() < sorted[j].GetName() })
	const reason = "CommitStatusesNotReady"
	for _, ch := range sorted {
		conds, _, _ := unstructured.NestedSlice(ch.Object, "status", "conditions")
		var ready map[string]interface{}
		for _, cd := range conds {
			if m, ok := cd.(map[string]interface{}); ok && m["type"] == "Ready" {
				ready = m
				break
			}
		}
		if ready == nil {
			return condition{Status: "Unknown", Reason: reason, Message: fmt.Sprintf("CommitStatus %q Ready condition is missing", ch.GetName())}
		}
		if toInt64(ready["observedGeneration"]) != ch.GetGeneration() {
			return condition{Status: "Unknown", Reason: reason, Message: fmt.Sprintf("CommitStatus %q Ready condition is not up to date", ch.GetName())}
		}
		st, _ := ready["status"].(string)
		if st != "True" {
			if st != "False" {
				st = "Unknown"
			}
			r, _ := ready["reason"].(string)
			msg, _ := ready["message"].(string)
			return condition{Status: st, Reason: reason, Message: fmt.Sprintf("CommitStatus %q is not Ready because %q: %s", ch.GetName(), r, msg)}
		}
	}
	return condition{Status: "True", Reason: "ReconciliationSuccess", Message: "Reconciliation successful"}
}

func toInt64(v interface{}) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return -1
	}
}

// writeStatus writes the TCS status (C-30..C-34) and emits the Ready transition Event (C-42).
func (c *Controller) writeStatus(ctx context.Context, t *unstructured.Unstructured, setEnvs bool, envs []interface{}, ready condition) error {
	generation := t.GetGeneration()
	obj := t.DeepCopy()
	for attempt := 0; ; attempt++ {
		oldStatus, _, _ := unstructured.NestedMap(obj.Object, "status")
		if oldStatus == nil {
			oldStatus = map[string]interface{}{}
		}
		status := deepCopyMap(oldStatus)
		if setEnvs {
			if len(envs) == 0 {
				delete(status, "environments")
			} else {
				status["environments"] = envs
			}
		}
		status["observedGeneration"] = generation
		if c.instanceID != "" {
			status["instanceID"] = c.instanceID
		} else {
			delete(status, "instanceID")
		}

		conds, _, _ := unstructured.NestedSlice(oldStatus, "conditions")
		var prev map[string]interface{}
		newConds := make([]interface{}, 0, len(conds)+1)
		for _, cd := range conds {
			m, ok := cd.(map[string]interface{})
			if !ok {
				continue
			}
			if m["type"] == "Ready" {
				if prev == nil {
					prev = m
				}
				continue
			}
			newConds = append(newConds, m)
		}
		ltt := metav1.Now().UTC().Format(time.RFC3339)
		if prev != nil && prev["status"] == ready.Status {
			if s, ok := prev["lastTransitionTime"].(string); ok && s != "" {
				ltt = s
			}
		}
		newConds = append(newConds, map[string]interface{}{
			"type":               "Ready",
			"status":             ready.Status,
			"reason":             ready.Reason,
			"message":            truncate(ready.Message, 32768),
			"observedGeneration": generation,
			"lastTransitionTime": ltt,
		})
		status["conditions"] = newConds

		if reflect.DeepEqual(normalize(status), normalize(oldStatus)) {
			return nil
		}
		obj.Object["status"] = status
		_, err := c.dyn.Resource(gvrTCS).Namespace(obj.GetNamespace()).UpdateStatus(ctx, obj, metav1.UpdateOptions{FieldManager: fieldManager})
		if err == nil {
			var prevStatus, prevReason string
			if prev != nil {
				prevStatus, _ = prev["status"].(string)
				prevReason, _ = prev["reason"].(string)
			}
			if prev == nil || prevStatus != ready.Status || prevReason != ready.Reason {
				typ := corev1.EventTypeNormal
				if ready.Status == "False" {
					typ = corev1.EventTypeWarning
				}
				c.event(ctx, obj, typ, ready.Reason, ready.Message)
			}
			return nil
		}
		if !apierrors.IsConflict(err) || attempt >= 10 {
			return err
		}
		fresh, gerr := c.dyn.Resource(gvrTCS).Namespace(obj.GetNamespace()).Get(ctx, obj.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(gerr) {
			return nil
		}
		if gerr != nil {
			return gerr
		}
		if fresh.GetUID() != t.GetUID() || !c.visible(fresh) {
			return nil
		}
		obj = fresh
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func deepCopyMap(m map[string]interface{}) map[string]interface{} {
	return runtimeDeepCopy(m).(map[string]interface{})
}

func runtimeDeepCopy(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, vv := range x {
			out[k] = runtimeDeepCopy(vv)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, vv := range x {
			out[i] = runtimeDeepCopy(vv)
		}
		return out
	default:
		return x
	}
}

// normalize makes values comparable regardless of numeric representation.
func normalize(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, vv := range x {
			out[k] = normalize(vv)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, vv := range x {
			out[i] = normalize(vv)
		}
		return out
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case float64:
		if x == float64(int64(x)) {
			return int64(x)
		}
		return x
	default:
		return x
	}
}

// event records a core/v1 Event about obj (C-40). Best effort.
func (c *Controller) event(ctx context.Context, obj *unstructured.Unstructured, typ, reason, message string) {
	now := metav1.Now()
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: eventNamePrefix(obj.GetName()),
			Namespace:    obj.GetNamespace(),
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion:      obj.GetAPIVersion(),
			Kind:            obj.GetKind(),
			Name:            obj.GetName(),
			Namespace:       obj.GetNamespace(),
			UID:             types.UID(obj.GetUID()),
			ResourceVersion: obj.GetResourceVersion(),
		},
		Reason:         reason,
		Message:        message,
		Type:           typ,
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
		Source:         corev1.EventSource{Component: "timedcommitstatus-controller"},
	}
	ectx := ctx
	if ectx.Err() != nil {
		var cancel context.CancelFunc
		ectx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	if _, err := c.kube.CoreV1().Events(obj.GetNamespace()).Create(ectx, ev, metav1.CreateOptions{}); err != nil {
		log.Printf("failed to record event %s for %s/%s: %v", reason, obj.GetNamespace(), obj.GetName(), err)
	}
}

func eventNamePrefix(name string) string {
	p := strings.TrimRight(name, ".-")
	if len(p) > 200 {
		p = p[:200]
	}
	return p + "."
}

