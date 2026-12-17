package settings

import (
	"context"
	"fmt"
	"sync"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// instanceIDState holds the process-wide controller instance id read once at startup.
var (
	instanceIDMu           sync.RWMutex
	instanceIDBootstrapped bool
	controllerInstanceID   *string
)

// BootstrapControllerInstanceID reads spec.instanceID once via a direct API client and caches it.
// When already bootstrapped it returns nil without using cfg.
func BootstrapControllerInstanceID(ctx context.Context, cfg *rest.Config, namespace string) error {
	instanceIDMu.RLock()
	done := instanceIDBootstrapped
	instanceIDMu.RUnlock()
	if done {
		return nil
	}

	scheme := runtime.NewScheme()
	if err := promoterv1alpha1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("failed to create bootstrap client: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("failed to create bootstrap client: %w", err)
	}

	cc := &promoterv1alpha1.ControllerConfiguration{}
	key := client.ObjectKey{Name: ControllerConfigurationName, Namespace: namespace}
	if err := c.Get(ctx, key, cc); err != nil {
		return fmt.Errorf("failed to get ControllerConfiguration %q: %w", ControllerConfigurationName, err)
	}

	var id *string
	if cc.Spec.InstanceID != nil {
		v := *cc.Spec.InstanceID
		id = &v
	}

	instanceIDMu.Lock()
	defer instanceIDMu.Unlock()
	if instanceIDBootstrapped {
		return nil
	}
	controllerInstanceID = id
	instanceIDBootstrapped = true
	return nil
}

// ControllerInstanceID returns the bootstrapped instance id (nil when unset). It panics when called
// before BootstrapControllerInstanceID.
func ControllerInstanceID() *string {
	instanceIDMu.RLock()
	defer instanceIDMu.RUnlock()
	if !instanceIDBootstrapped {
		panic("settings.ControllerInstanceID called before settings.BootstrapControllerInstanceID")
	}
	return controllerInstanceID
}

// SetControllerInstanceIDForTest marks the instance id as bootstrapped with id and returns a func that
// restores the previous state.
func SetControllerInstanceIDForTest(id *string) (restore func()) {
	instanceIDMu.Lock()
	prevID := controllerInstanceID
	prevBootstrapped := instanceIDBootstrapped
	controllerInstanceID = id
	instanceIDBootstrapped = true
	instanceIDMu.Unlock()

	return func() {
		instanceIDMu.Lock()
		defer instanceIDMu.Unlock()
		controllerInstanceID = prevID
		instanceIDBootstrapped = prevBootstrapped
	}
}

// ResetControllerInstanceIDForTest clears the bootstrap cache.
func ResetControllerInstanceIDForTest() {
	instanceIDMu.Lock()
	defer instanceIDMu.Unlock()
	controllerInstanceID = nil
	instanceIDBootstrapped = false
}

// DriftMessage formats a drift error message for cached vs live instance IDs.
func DriftMessage(cached, live *string) string {
	return fmt.Sprintf("ControllerConfiguration.spec.instanceID drifted since startup (cached %s, live %s)",
		renderInstanceID(cached), renderInstanceID(live))
}

func renderInstanceID(id *string) string {
	if id == nil {
		return "<unset>"
	}
	return *id
}
