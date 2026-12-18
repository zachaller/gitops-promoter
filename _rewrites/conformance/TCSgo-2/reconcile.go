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
	"k8s.io/apimachinery/pkg/util/json"
)

const (
	phasePending = "pending"
	phaseSuccess = "success"

	defaultRequeue = time.Hour
	maxPendingWait = time.Minute
)

type envStatus struct {
	Branch                  string `json:"branch"`
	Sha                     string `json:"sha"`
	CommitTime              string `json:"commitTime"`
	RequiredDuration        string `json:"requiredDuration"`
	Phase                   string `json:"phase"`
	AtMostDurationRemaining string `json:"atMostDurationRemaining"`
}

type evalResult struct {
	envs     []envStatus
	children []*unstructured.Unstructured
	// soonest re-evaluation needed for a pending environment (0 = none)
	pendingAfter time.Duration
	requeue      time.Duration
}

// psHydrated extracts what rule TCS-41 watches in a PromotionStrategy status.
func psHydrated(u *unstructured.Unstructured) map[string]interface{} {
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

func (c *Controller) reconcile(ctx context.Context, key string) (time.Duration, error) {
	ns, name, ok := strings.Cut(key, "/")
	if !ok {
		return 0, nil
	}
	tcs, err := c.dyn.Resource(tcsGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if isNotFound(err) {
			return 0, nil // TCS-1
		}
		return 0, err
	}
	if !c.inPartition(tcs.GetLabels()) {
		return 0, nil // C-21/C-22: treat as nonexistent
	}

	prevReady := findCondition(tcs, "Ready")
	prevPhases := map[string]string{}
	prevEnvs, _, _ := unstructured.NestedSlice(tcs.Object, "status", "environments")
	for _, e := range prevEnvs {
		if m, ok := e.(map[string]interface{}); ok {
			b, _ := m["branch"].(string)
			p, _ := m["phase"].(string)
			prevPhases[b] = p
		}
	}

	res, evalErr := c.evaluate(ctx, tcs, prevPhases)

	// Build the Ready condition.
	var ready metav1.Condition
	if evalErr != nil {
		ready = metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "ReconciliationError",
			Message: "Reconciliation failed: " + evalErr.Error()}
	} else {
		ready = childReadiness(res.children)
	}
	ready.ObservedGeneration = tcs.GetGeneration()
	now := metav1.NewTime(time.Now())
	ready.LastTransitionTime = now
	if prevReady != nil && prevReady.Status == ready.Status && !prevReady.LastTransitionTime.IsZero() {
		ready.LastTransitionTime = prevReady.LastTransitionTime
	}

	// C-36: keep other condition types.
	conds := []interface{}{}
	oldConds, _, _ := unstructured.NestedSlice(tcs.Object, "status", "conditions")
	for _, oc := range oldConds {
		if m, ok := oc.(map[string]interface{}); ok && m["type"] != "Ready" {
			conds = append(conds, m)
		}
	}
	conds = append(conds, map[string]interface{}{
		"type":               ready.Type,
		"status":             string(ready.Status),
		"reason":             ready.Reason,
		"message":            ready.Message,
		"observedGeneration": ready.ObservedGeneration,
		"lastTransitionTime": ready.LastTransitionTime.UTC().Format(time.RFC3339),
	})

	status := map[string]interface{}{
		"observedGeneration": tcs.GetGeneration(),
		"conditions":         conds,
	}
	if c.hasInstance {
		status["instanceID"] = c.instanceID
	} else {
		status["instanceID"] = nil
	}
	if evalErr == nil {
		if len(res.envs) == 0 {
			status["environments"] = nil
		} else {
			status["environments"] = res.envs
		}
	}
	patch, err := json.Marshal(map[string]interface{}{"status": status})
	if err != nil {
		return 0, err
	}
	_, err = c.dyn.Resource(tcsGVR).Namespace(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	if err != nil {
		if isNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("writing status: %w", err)
	}

	// C-42: Ready transition event.
	if prevReady == nil || prevReady.Status != ready.Status || prevReady.Reason != ready.Reason {
		typ := corev1.EventTypeNormal
		if ready.Status == metav1.ConditionFalse {
			typ = corev1.EventTypeWarning
		}
		c.emitEvent(ctx, tcs, typ, ready.Reason, ready.Message)
	}

	if evalErr != nil {
		return 0, evalErr
	}
	if res.pendingAfter > 0 {
		return res.pendingAfter, nil
	}
	return res.requeue, nil
}

func findCondition(u *unstructured.Unstructured, typ string) *metav1.Condition {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, oc := range conds {
		m, ok := oc.(map[string]interface{})
		if !ok || m["type"] != typ {
			continue
		}
		cond := &metav1.Condition{Type: typ}
		s, _ := m["status"].(string)
		cond.Status = metav1.ConditionStatus(s)
		cond.Reason, _ = m["reason"].(string)
		cond.Message, _ = m["message"].(string)
		switch g := m["observedGeneration"].(type) {
		case int64:
			cond.ObservedGeneration = g
		case float64:
			cond.ObservedGeneration = int64(g)
		}
		if lt, ok := m["lastTransitionTime"].(string); ok {
			if t, err := time.Parse(time.RFC3339, lt); err == nil {
				cond.LastTransitionTime = metav1.NewTime(t)
			}
		}
		return cond
	}
	return nil
}

// childReadiness implements rule C-33 with the TCS-6 parameters.
func childReadiness(children []*unstructured.Unstructured) metav1.Condition {
	sorted := append([]*unstructured.Unstructured(nil), children...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].GetName() < sorted[j].GetName() })
	const reason = "CommitStatusesNotReady"
	for _, ch := range sorted {
		rc := findCondition(ch, "Ready")
		if rc == nil {
			return metav1.Condition{Type: "Ready", Status: metav1.ConditionUnknown, Reason: reason,
				Message: fmt.Sprintf("CommitStatus %q Ready condition is missing", ch.GetName())}
		}
		if rc.ObservedGeneration != ch.GetGeneration() {
			return metav1.Condition{Type: "Ready", Status: metav1.ConditionUnknown, Reason: reason,
				Message: fmt.Sprintf("CommitStatus %q Ready condition is not up to date", ch.GetName())}
		}
		if rc.Status != metav1.ConditionTrue {
			st := rc.Status
			if st != metav1.ConditionFalse {
				st = metav1.ConditionUnknown
			}
			return metav1.Condition{Type: "Ready", Status: st, Reason: reason,
				Message: fmt.Sprintf("CommitStatus %q is not Ready because %q: %s", ch.GetName(), rc.Reason, rc.Message)}
		}
	}
	return metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ReconciliationSuccess",
		Message: "Reconciliation successful"}
}

type psEnv struct {
	sha        string
	commitTime string
	hasTime    bool
}

func (c *Controller) evaluate(ctx context.Context, tcs *unstructured.Unstructured, prevPhases map[string]string) (*evalResult, error) {
	ns := tcs.GetNamespace()
	res := &evalResult{requeue: defaultRequeue}

	// TCS-2 / C-25: instance-ID drift check.
	cc, err := c.dyn.Resource(ccGVR).Namespace(c.namespace).Get(ctx, controllerConfigName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get ControllerConfiguration %s/%s: %v", c.namespace, controllerConfigName, err)
	}
	curID, curHas, _ := unstructured.NestedString(cc.Object, "spec", "instanceID")
	if curHas != c.hasInstance || curID != c.instanceID {
		return nil, fmt.Errorf("instance ID drift: ControllerConfiguration %s/%s spec.instanceID is %s but this process started with %s; restart the controller",
			c.namespace, controllerConfigName, describeID(curID, curHas), describeID(c.instanceID, c.hasInstance))
	}
	if rq, found, _ := unstructured.NestedString(cc.Object, "spec", "timedCommitStatus", "workQueue", "requeueDuration"); found {
		if d, err := ParseDuration(rq); err == nil && d > 0 {
			res.requeue = d
		}
	}

	// TCS-3: PromotionStrategy.
	psName, _, _ := unstructured.NestedString(tcs.Object, "spec", "promotionStrategyRef", "name")
	ps, err := c.dyn.Resource(psGVR).Namespace(ns).Get(ctx, psName, metav1.GetOptions{})
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("PromotionStrategy %q not found in namespace %q", psName, ns)
		}
		return nil, fmt.Errorf("failed to get PromotionStrategy %q: %v", psName, err)
	}
	if !c.inPartition(ps.GetLabels()) {
		return nil, fmt.Errorf("PromotionStrategy %q not found in namespace %q", psName, ns)
	}
	gitRepo, _, _ := unstructured.NestedString(ps.Object, "spec", "gitRepositoryRef", "name")

	psEnvs := map[string]psEnv{}
	statusEnvs, _, _ := unstructured.NestedSlice(ps.Object, "status", "environments")
	for _, e := range statusEnvs {
		m, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		b, _ := m["branch"].(string)
		if _, dup := psEnvs[b]; dup {
			continue
		}
		sha, _, _ := unstructured.NestedString(m, "active", "hydrated", "sha")
		ct, hasCT, _ := unstructured.NestedString(m, "active", "hydrated", "commitTime")
		psEnvs[b] = psEnv{sha: sha, commitTime: ct, hasTime: hasCT && ct != ""}
	}

	key, _, _ := unstructured.NestedString(tcs.Object, "spec", "key")
	publishTo, hasPublishTo, _ := unstructured.NestedFieldCopy(tcs.Object, "spec", "publishTo")
	if publishTo == nil {
		hasPublishTo = false
	}

	specEnvs, _, _ := unstructured.NestedSlice(tcs.Object, "spec", "environments")
	written := map[string]bool{}
	seen := map[string]bool{}
	for _, e := range specEnvs {
		m, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		branch, _ := m["branch"].(string)
		durStr, _ := m["duration"].(string)
		if seen[branch] {
			continue // the status list is keyed by branch; keep the first entry
		}
		pe, ok := psEnvs[branch]
		if !ok || pe.sha == "" || !pe.hasTime {
			continue // TCS-4.1
		}
		seen[branch] = true
		d, err := ParseDuration(durStr)
		if err != nil {
			return nil, fmt.Errorf("invalid duration %q for environment branch %s: %v", durStr, branch, err)
		}
		commitTime, err := time.Parse(time.RFC3339Nano, pe.commitTime)
		if err != nil {
			return nil, fmt.Errorf("invalid commitTime %q for environment branch %s in PromotionStrategy %q: %v", pe.commitTime, branch, psName, err)
		}
		now := time.Now()
		elapsed := now.Sub(commitTime)
		phase := phasePending
		if elapsed >= d {
			phase = phaseSuccess
		}
		remaining := d - elapsed
		if remaining < 0 {
			remaining = 0
		}
		res.envs = append(res.envs, envStatus{
			Branch:                  branch,
			Sha:                     pe.sha,
			CommitTime:              pe.commitTime,
			RequiredDuration:        FormatDuration(d),
			Phase:                   phase,
			AtMostDurationRemaining: FormatDuration(remaining),
		})
		if phase == phasePending && remaining > 0 {
			wait := remaining + 50*time.Millisecond
			if wait > maxPendingWait {
				wait = maxPendingWait
			}
			if res.pendingAfter == 0 || wait < res.pendingAfter {
				res.pendingAfter = wait
			}
		}

		var desc string
		if phase == phaseSuccess {
			desc = fmt.Sprintf("Time-based gate requirement met for %s environment", branch)
		} else {
			desc = fmt.Sprintf("Waiting for %s duration gate to complete on %s environment", FormatDuration(d), branch)
		}
		cs, err := c.upsertCommitStatus(ctx, tcs, branch, key, gitRepo, pe.sha, phase, desc, publishTo, hasPublishTo)
		if err != nil {
			return nil, err
		}
		written[cs.GetName()] = true
		res.children = append(res.children, cs)

		// TCS-30
		old, had := prevPhases[branch]
		if !had || old == "" {
			old = "<none>"
		}
		if old != phase {
			c.emitEvent(ctx, tcs, corev1.EventTypeNormal, "CommitStatusPhaseChanged",
				fmt.Sprintf("Commit status %q for environment branch %s changed from %s to %s", key, branch, old, phase))
		}
	}

	// TCS-25: orphans.
	sel := labelTCS + "=" + SafeLabel(tcs.GetName()) + "," + c.partitionSel
	list, err := c.dyn.Resource(csGVR).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, fmt.Errorf("failed to list CommitStatuses: %v", err)
	}
	for i := range list.Items {
		cs := &list.Items[i]
		if written[cs.GetName()] {
			continue
		}
		if cs.GetLabels()[labelTCS] != SafeLabel(tcs.GetName()) {
			continue
		}
		owned := false
		for _, ref := range cs.GetOwnerReferences() {
			if ref.Controller != nil && *ref.Controller && ref.UID == tcs.GetUID() {
				owned = true
			}
		}
		if !owned {
			continue
		}
		err := c.dyn.Resource(csGVR).Namespace(ns).Delete(ctx, cs.GetName(), metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: ptr(cs.GetUID())},
		})
		if err != nil {
			if isNotFound(err) || apierrors.IsConflict(err) {
				continue
			}
			return nil, fmt.Errorf("failed to delete orphaned CommitStatus %s: %v", cs.GetName(), err)
		}
		c.emitEvent(ctx, tcs, corev1.EventTypeNormal, "OrphanedCommitStatusDeleted",
			fmt.Sprintf("Deleted orphaned CommitStatus %s", cs.GetName()))
	}

	return res, nil
}

func describeID(id string, has bool) string {
	if !has {
		return "unset"
	}
	return fmt.Sprintf("%q", id)
}

func ptr[T any](v T) *T { return &v }

// upsertCommitStatus implements TCS-20/21/22 with a get-then-create-or-update.
func (c *Controller) upsertCommitStatus(ctx context.Context, tcs *unstructured.Unstructured, branch, key, gitRepo, sha, phase, desc string,
	publishTo interface{}, hasPublishTo bool) (*unstructured.Unstructured, error) {
	ns := tcs.GetNamespace()
	name := SafeName(tcs.GetName() + "-" + branch + "-timed")
	labels := map[string]string{
		labelTCS: SafeLabel(tcs.GetName()),
		labelEnv: SafeLabel(branch),
		labelKey: key,
	}
	if c.hasInstance {
		labels[labelInstanceID] = c.instanceID
	}
	owner := metav1.OwnerReference{
		APIVersion:         apiVersion,
		Kind:               "TimedCommitStatus",
		Name:               tcs.GetName(),
		UID:                tcs.GetUID(),
		Controller:         ptr(true),
		BlockOwnerDeletion: ptr(true),
	}
	apply := func(u *unstructured.Unstructured) {
		l := u.GetLabels()
		if l == nil {
			l = map[string]string{}
		}
		for k, v := range labels {
			l[k] = v
		}
		u.SetLabels(l)
		u.SetOwnerReferences([]metav1.OwnerReference{owner})
		spec, _, _ := unstructured.NestedMap(u.Object, "spec")
		if spec == nil {
			spec = map[string]interface{}{}
		}
		spec["gitRepositoryRef"] = map[string]interface{}{"name": gitRepo}
		spec["name"] = key + "/" + branch
		spec["sha"] = sha
		spec["phase"] = phase
		spec["description"] = desc
		if hasPublishTo {
			spec["publishTo"] = deepCopyJSON(publishTo)
		} else {
			delete(spec, "publishTo")
		}
		u.Object["spec"] = spec
	}

	client := c.dyn.Resource(csGVR).Namespace(ns)
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		existing, err := client.Get(ctx, name, metav1.GetOptions{})
		if err != nil && !isNotFound(err) {
			return nil, fmt.Errorf("failed to get CommitStatus %s: %v", name, err)
		}
		if isNotFound(err) {
			u := &unstructured.Unstructured{Object: map[string]interface{}{}}
			u.SetAPIVersion(apiVersion)
			u.SetKind("CommitStatus")
			u.SetName(name)
			u.SetNamespace(ns)
			apply(u)
			created, err := client.Create(ctx, u, metav1.CreateOptions{FieldManager: fieldManager})
			if err == nil {
				return created, nil
			}
			if apierrors.IsAlreadyExists(err) {
				lastErr = err
				continue
			}
			return nil, fmt.Errorf("failed to create CommitStatus %s: %v", name, err)
		}
		if !c.inPartition(existing.GetLabels()) {
			return nil, fmt.Errorf("CommitStatus %s already exists and belongs to another controller instance", name)
		}
		before := existing.DeepCopy()
		apply(existing)
		if reflect.DeepEqual(before.Object, existing.Object) {
			return existing, nil
		}
		updated, err := client.Update(ctx, existing, metav1.UpdateOptions{FieldManager: fieldManager})
		if err == nil {
			return updated, nil
		}
		if apierrors.IsConflict(err) {
			lastErr = err
			continue
		}
		return nil, fmt.Errorf("failed to update CommitStatus %s: %v", name, err)
	}
	return nil, fmt.Errorf("failed to write CommitStatus %s: %v", name, lastErr)
}

func deepCopyJSON(v interface{}) interface{} {
	switch t := v.(type) {
	case []interface{}:
		out := make([]interface{}, len(t))
		for i := range t {
			out[i] = deepCopyJSON(t[i])
		}
		return out
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, x := range t {
			out[k] = deepCopyJSON(x)
		}
		return out
	default:
		return v
	}
}

func (c *Controller) emitEvent(ctx context.Context, obj *unstructured.Unstructured, typ, reason, message string) {
	now := metav1.NewTime(time.Now())
	base := obj.GetName()
	if len(base) > 200 {
		base = base[:200]
	}
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s.%x", base, time.Now().UnixNano()),
			Namespace: obj.GetNamespace(),
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion:      apiVersion,
			Kind:            "TimedCommitStatus",
			Name:            obj.GetName(),
			Namespace:       obj.GetNamespace(),
			UID:             obj.GetUID(),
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
	if _, err := c.kube.CoreV1().Events(obj.GetNamespace()).Create(ctx, ev, metav1.CreateOptions{}); err != nil {
		log.Printf("emitting event %s on %s/%s: %v", reason, obj.GetNamespace(), obj.GetName(), err)
	}
}
