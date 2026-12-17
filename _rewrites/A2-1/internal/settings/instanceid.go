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

// controllerInstanceID holds the process-wide instance id read once at startup.
var controllerInstanceID struct {
	mu           sync.RWMutex
	id           *string
	bootstrapped bool
}

// BootstrapControllerInstanceID reads spec.instanceID once via a direct API client and caches it.
// When already bootstrapped it returns nil without touching cfg.
func BootstrapControllerInstanceID(ctx context.Context, cfg *rest.Config, namespace string) error {
	controllerInstanceID.mu.RLock()
	done := controllerInstanceID.bootstrapped
	controllerInstanceID.mu.RUnlock()
	if done {
		return nil
	}

	scheme := runtime.NewScheme()
	if err := promoterv1alpha1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("failed to add promoter types to bootstrap scheme: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("failed to create bootstrap client: %w", err)
	}

	cc := &promoterv1alpha1.ControllerConfiguration{}
	if err := c.Get(ctx, client.ObjectKey{Name: ControllerConfigurationName, Namespace: namespace}, cc); err != nil {
		return fmt.Errorf("failed to get ControllerConfiguration %q: %w", ControllerConfigurationName, err)
	}

	controllerInstanceID.mu.Lock()
	defer controllerInstanceID.mu.Unlock()
	if !controllerInstanceID.bootstrapped {
		controllerInstanceID.id = cc.Spec.InstanceID
		controllerInstanceID.bootstrapped = true
	}
	return nil
}

// ControllerInstanceID returns the bootstrapped instance id (nil when unset). It panics when called
// before BootstrapControllerInstanceID.
func ControllerInstanceID() *string {
	controllerInstanceID.mu.RLock()
	defer controllerInstanceID.mu.RUnlock()
	if !controllerInstanceID.bootstrapped {
		panic("settings.ControllerInstanceID called before settings.BootstrapControllerInstanceID")
	}
	return controllerInstanceID.id
}

// SetControllerInstanceIDForTest marks the instance id as bootstrapped with id and returns a func
// restoring the previous state.
func SetControllerInstanceIDForTest(id *string) (restore func()) {
	controllerInstanceID.mu.Lock()
	prevID := controllerInstanceID.id
	prevBootstrapped := controllerInstanceID.bootstrapped
	controllerInstanceID.id = id
	controllerInstanceID.bootstrapped = true
	controllerInstanceID.mu.Unlock()

	return func() {
		controllerInstanceID.mu.Lock()
		defer controllerInstanceID.mu.Unlock()
		controllerInstanceID.id = prevID
		controllerInstanceID.bootstrapped = prevBootstrapped
	}
}

// ResetControllerInstanceIDForTest clears the bootstrap cache.
func ResetControllerInstanceIDForTest() {
	controllerInstanceID.mu.Lock()
	defer controllerInstanceID.mu.Unlock()
	controllerInstanceID.id = nil
	controllerInstanceID.bootstrapped = false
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
