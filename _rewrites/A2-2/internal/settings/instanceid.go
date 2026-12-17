package settings

import (
	"context"
	"fmt"
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// controllerInstanceIDState holds the process-wide instance id read once at startup.
var (
	instanceIDMu           sync.RWMutex
	controllerInstanceID   *string
	instanceIDBootstrapped bool
)

// BootstrapControllerInstanceID reads spec.instanceID once via a direct API client and caches it.
// When already bootstrapped it returns nil immediately without using cfg.
func BootstrapControllerInstanceID(ctx context.Context, cfg *rest.Config, namespace string) error {
	instanceIDMu.RLock()
	done := instanceIDBootstrapped
	instanceIDMu.RUnlock()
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

	instanceIDMu.Lock()
	defer instanceIDMu.Unlock()
	if instanceIDBootstrapped {
		return nil
	}
	controllerInstanceID = copyStringPtr(cc.Spec.InstanceID)
	instanceIDBootstrapped = true
	return nil
}

// ControllerInstanceID returns the bootstrapped instance id (nil when unset). Panics before bootstrap.
func ControllerInstanceID() *string {
	instanceIDMu.RLock()
	defer instanceIDMu.RUnlock()
	if !instanceIDBootstrapped {
		panic("settings.ControllerInstanceID called before settings.BootstrapControllerInstanceID")
	}
	return controllerInstanceID
}

// SetControllerInstanceIDForTest marks bootstrapped with id and returns a restore func that puts back the
// previous id and bootstrapped flag.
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

func copyStringPtr(s *string) *string {
	if s == nil {
		return nil
	}
	v := *s
	return &v
}
