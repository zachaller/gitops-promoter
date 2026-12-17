/*
Copyright 2026.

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

package settings

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// unsetInstanceID is how a nil instance id is rendered in drift messages.
const unsetInstanceID = "<unset>"

// instanceIDState holds the process-wide instance id read once at startup.
var instanceIDState struct {
	mu           sync.RWMutex
	id           *string
	bootstrapped bool
}

// BootstrapControllerInstanceID reads spec.instanceID once via a direct API client and caches it.
// When the instance id has already been bootstrapped, it returns nil without touching cfg.
func BootstrapControllerInstanceID(ctx context.Context, cfg *rest.Config, namespace string) error {
	instanceIDState.mu.RLock()
	done := instanceIDState.bootstrapped
	instanceIDState.mu.RUnlock()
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

	var cc promoterv1alpha1.ControllerConfiguration
	if err := c.Get(ctx, client.ObjectKey{Name: ControllerConfigurationName, Namespace: namespace}, &cc); err != nil {
		return fmt.Errorf("failed to get ControllerConfiguration %q: %w", ControllerConfigurationName, err)
	}

	instanceIDState.mu.Lock()
	defer instanceIDState.mu.Unlock()
	if instanceIDState.bootstrapped {
		return nil
	}
	instanceIDState.id = cc.Spec.InstanceID
	instanceIDState.bootstrapped = true
	return nil
}

// ControllerInstanceID returns the bootstrapped instance id (nil when unset). It panics when called
// before BootstrapControllerInstanceID (or SetControllerInstanceIDForTest).
func ControllerInstanceID() *string {
	instanceIDState.mu.RLock()
	defer instanceIDState.mu.RUnlock()
	if !instanceIDState.bootstrapped {
		panic("settings.ControllerInstanceID called before settings.BootstrapControllerInstanceID")
	}
	return instanceIDState.id
}

// SetControllerInstanceIDForTest marks the instance id as bootstrapped with id and returns a func that
// restores the previous id and bootstrapped flag.
func SetControllerInstanceIDForTest(id *string) (restore func()) {
	instanceIDState.mu.Lock()
	prevID := instanceIDState.id
	prevBootstrapped := instanceIDState.bootstrapped
	instanceIDState.id = id
	instanceIDState.bootstrapped = true
	instanceIDState.mu.Unlock()

	return func() {
		instanceIDState.mu.Lock()
		defer instanceIDState.mu.Unlock()
		instanceIDState.id = prevID
		instanceIDState.bootstrapped = prevBootstrapped
	}
}

// ResetControllerInstanceIDForTest clears the bootstrap cache.
func ResetControllerInstanceIDForTest() {
	instanceIDState.mu.Lock()
	defer instanceIDState.mu.Unlock()
	instanceIDState.id = nil
	instanceIDState.bootstrapped = false
}

// DriftMessage formats a drift error message for cached vs live instance IDs.
func DriftMessage(cached, live *string) string {
	return fmt.Sprintf("ControllerConfiguration.spec.instanceID drifted since startup (cached %s, live %s)",
		renderInstanceID(cached), renderInstanceID(live))
}

func renderInstanceID(id *string) string {
	if id == nil {
		return unsetInstanceID
	}
	return *id
}

func instanceIDsEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// EnsureInstanceIDStable returns an error when the live ControllerConfiguration spec.instanceID differs
// from the instance id bootstrapped at startup.
func (m *Manager) EnsureInstanceIDStable(ctx context.Context) error {
	live, err := m.GetInstanceID(ctx)
	if err != nil {
		return fmt.Errorf("read live ControllerConfiguration instanceID: %w", err)
	}
	cached := ControllerInstanceID()
	if instanceIDsEqual(cached, live) {
		return nil
	}
	return errors.New(DriftMessage(cached, live))
}
