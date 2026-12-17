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

package controller

import (
	"context"
	"fmt"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// ControllerConfigurationReconciler reconciles a ControllerConfiguration object.
type ControllerConfigurationReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Shutdown is called (at most once per Reconcile) when instanceID drift is detected. May be nil.
	Shutdown context.CancelFunc
	// StartupInstanceID is spec.instanceID as read at process start; nil means "unset".
	StartupInstanceID *string
	// ControllerNamespace is the install namespace; only objects in it are watched.
	ControllerNamespace string
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=controllerconfigurations,resourceNames=promoter-controller-configuration,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=controllerconfigurations/status,resourceNames=promoter-controller-configuration,verbs=get;update;patch

// Reconcile applies spec.metrics and detects spec.instanceID drift since process start.
func (r *ControllerConfigurationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ControllerConfiguration")
	startTime := time.Now()

	// Registered before the status handler so that it runs after it (defers run LIFO): Shutdown
	// cancels the manager context, which would abort the status write.
	shutdown := false
	defer func() {
		if shutdown && r.Shutdown != nil {
			r.Shutdown()
		}
	}()

	var cc promoterv1alpha1.ControllerConfiguration
	// Status is applied via Server-Side Apply by the deferred handler. Never write status directly.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &cc, r.Client, r.Recorder, constants.ControllerConfigurationControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &cc); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ControllerConfiguration not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get ControllerConfiguration: %w", err)
	}

	previousReady = utils.RemoveReadyCondition(&cc)

	metrics.SetGitRepositoryLabels(cc.Spec.Metrics.Labels.GitRepository)

	if !ptr.Equal(r.StartupInstanceID, cc.Spec.InstanceID) {
		logger.Info("ControllerConfiguration spec.instanceID changed since startup; shutting down so the controller restarts with the new instance ID",
			"startupInstanceID", ptr.Deref(r.StartupInstanceID, ""),
			"startupInstanceIDSet", r.StartupInstanceID != nil,
			"instanceID", ptr.Deref(cc.Spec.InstanceID, ""),
			"instanceIDSet", cc.Spec.InstanceID != nil)
		shutdown = true
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ControllerConfigurationReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		Named("controllerconfiguration").
		For(&promoterv1alpha1.ControllerConfiguration{},
			builder.WithPredicates(predicate.And(
				predicate.GenerationChangedPredicate{},
				controllerConfigurationInstallNamespacePredicate(r.ControllerNamespace),
			))).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// controllerConfigurationInstallNamespacePredicate admits only objects whose namespace equals namespace.
func controllerConfigurationInstallNamespacePredicate(namespace string) predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == namespace
	})
}
