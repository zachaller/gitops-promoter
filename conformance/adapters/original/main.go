// Command original runs only the repository's own TimedCommitStatus controller, wired the way
// cmd/main.go wires it, so the conformance suite can be calibrated against the original code:
//
//	CONFORMANCE_IMPL="go run ./conformance/adapters/original" go test ./conformance/timedcommitstatus/
package main

import (
	"errors"
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	promotercache "github.com/argoproj-labs/gitops-promoter/internal/cache"
	"github.com/argoproj-labs/gitops-promoter/internal/controller"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	ctx := ctrl.SetupSignalHandler()

	clientConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
	ns, _, err := clientConfig.Namespace()
	if err != nil {
		return fmt.Errorf("namespace: %w", err)
	}
	if ns == "" {
		return errors.New("kubeconfig must set a default namespace")
	}
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return fmt.Errorf("rest config: %w", err)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(promoterv1alpha1.AddToScheme(scheme))

	if err := settings.BootstrapControllerInstanceID(ctx, restConfig, ns); err != nil {
		return fmt.Errorf("bootstrap instance ID: %w", err)
	}
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Client:                 promotercache.ClientOptions(),
		Cache:                  promotercache.OptionsForInstanceID(settings.ControllerInstanceID(), ns),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	// cmd/main.go gets this index from the PromotionStrategy controller's setup; the TimedCommitStatus
	// PromotionStrategy watch depends on it.
	if err := controller.RegisterGatePromotionStrategyRefFieldIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("field index: %w", err)
	}
	settingsMgr := settings.NewManager(mgr.GetClient(), mgr.GetAPIReader(), settings.ManagerConfig{ControllerNamespace: ns})
	if err := (&controller.TimedCommitStatusReconciler{
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		Recorder:    mgr.GetEventRecorder("TimedCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(ctx, mgr); err != nil {
		return fmt.Errorf("setup: %w", err)
	}
	return mgr.Start(ctx)
}
