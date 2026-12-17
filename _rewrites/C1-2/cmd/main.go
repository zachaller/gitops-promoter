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

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	kubeconfigprovider "sigs.k8s.io/multicluster-runtime/providers/kubeconfig"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/cmd/demo"
	"github.com/argoproj-labs/gitops-promoter/internal/apiserver"
	promotercache "github.com/argoproj-labs/gitops-promoter/internal/cache"
	"github.com/argoproj-labs/gitops-promoter/internal/certrotation"
	"github.com/argoproj-labs/gitops-promoter/internal/controller"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
	"github.com/argoproj-labs/gitops-promoter/internal/version"
	"github.com/argoproj-labs/gitops-promoter/internal/webhookreceiver"
	"github.com/argoproj-labs/gitops-promoter/internal/webserver"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = utils.GetScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// viewGroupVersion is the group/version served by the dashboard aggregation apiserver.
const viewGroupVersion = "view.promoter.argoproj.io/v1alpha1"

// tlsCoverageNote is appended to every TLS flag help text.
const tlsCoverageNote = "Applies to the controller's metrics/webhook servers, Go HTTP clients built from " +
	"http.DefaultTransport, and mTLS clients. Does not apply to git subprocesses or the Kubernetes API client."

func main() {
	if err := newCommand().Execute(); err != nil {
		os.Exit(1)
	}
}

// newCommand builds the root `promoter` command.
func newCommand() *cobra.Command {
	opts := zap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
		TimeEncoder: zapcore.RFC3339NanoTimeEncoder,
	}

	cmd := &cobra.Command{
		Use:     "promoter",
		Short:   "GitOps Promoter",
		Version: version.Get().Version,
		PersistentPreRun: func(_ *cobra.Command, _ []string) {
			logger := zap.New(zap.UseFlagOptions(&opts))
			ctrl.SetLogger(logger)
			klog.SetLogger(logger)
		},
	}
	cmd.SetVersionTemplate(version.CommandCLI + ": {{.Version}}\n")

	goFlags := flag.NewFlagSet("zap", flag.ContinueOnError)
	opts.BindFlags(goFlags)
	goFlags.VisitAll(func(f *flag.Flag) {
		cmd.PersistentFlags().AddGoFlag(f)
	})

	clientConfig := addKubectlFlags(cmd.PersistentFlags())

	cmd.AddCommand(newControllerCommand(clientConfig))
	cmd.AddCommand(newDashboardCommand(clientConfig))
	cmd.AddCommand(newAPIServerCommand(clientConfig))
	cmd.AddCommand(demo.NewDemoCommand())
	cmd.AddCommand(newVersionCommand())

	return cmd
}

// addKubectlFlags registers the kubeconfig and standard kubectl override flags and returns
// the deferred client config built from them.
func addKubectlFlags(flags *pflag.FlagSet) clientcmd.ClientConfig {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	loadingRules.DefaultClientConfig = &clientcmd.DefaultClientConfig
	overrides := clientcmd.ConfigOverrides{}

	flags.StringVar(&loadingRules.ExplicitPath, "kubeconfig", "", "Path to a kube config. Only required if out-of-cluster")
	clientcmd.BindOverrideFlags(&overrides, flags, clientcmd.RecommendedConfigOverrideFlags(""))

	return clientcmd.NewInteractiveDeferredLoadingClientConfig(loadingRules, &overrides, os.Stdin)
}

// newControllerCommand builds the `controller` subcommand.
func newControllerCommand(clientConfig clientcmd.ClientConfig) *cobra.Command {
	var (
		metricsAddr          string
		probeAddr            string
		pprofAddr            string
		enableLeaderElection bool
		secureMetrics        bool
		enableHTTP2          bool
		tlsSettings          utils.TLSSettings
	)
	apiserverCertRotation := certrotation.NewOptions()

	cmd := &cobra.Command{
		Use:   "controller",
		Short: "GitOps Promoter controller",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runController(
				metricsAddr,
				probeAddr,
				pprofAddr,
				enableLeaderElection,
				secureMetrics,
				enableHTTP2,
				&apiserverCertRotation,
				tlsSettings,
				clientConfig,
			)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&metricsAddr, "metrics-bind-address", ":9080", "The address the metric endpoint binds to.")
	flags.StringVar(&probeAddr, "health-probe-bind-address", ":9081", "The address the probe endpoint binds to.")
	flags.StringVar(&pprofAddr, "pprof-bind-address", "", "The address the pprof endpoint binds to. If unset, pprof is disabled.")
	flags.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flags.BoolVar(&secureMetrics, "metrics-secure", false, "If set the metrics endpoint is served securely")
	flags.BoolVar(&enableHTTP2, "enable-http2", false, "If set, HTTP/2 will be enabled for the metrics and webhook servers")
	apiserverCertRotation.AddFlags(flags)
	flags.StringVar(&tlsSettings.MinVersion, "tls-min-version", "",
		"Minimum TLS version. Possible values: VersionTLS12, VersionTLS13. VersionTLS10 and VersionTLS11 are rejected. "+
			tlsCoverageNote+" Empty uses Go defaults (TLS 1.2).")
	flags.StringSliceVar(&tlsSettings.CipherSuites, "tls-cipher-suites", nil,
		"Comma-separated list of TLS 1.2 cipher suites. Possible values: "+
			strings.Join(utils.ConfigurableTLSCipherNames(), ", ")+
			". TLS 1.3 suite names and insecure suites are rejected. "+
			tlsCoverageNote+" Has no effect when --tls-min-version is VersionTLS13 or higher.")
	flags.Int32SliceVar(&tlsSettings.CurvePreferences, "tls-curve-preferences", nil,
		"Comma-separated list of numeric Go crypto/tls CurveID values. See https://pkg.go.dev/crypto/tls#CurveID. "+
			"The list order is ignored; Go chooses using its own preference order. "+
			"A non-empty list replaces Go's default set, so any omitted group is disabled, including the hybrid "+
			"post-quantum groups (on Go 1.27: X25519MLKEM768=4588, SecP256r1MLKEM768=4587, SecP384r1MLKEM1024=4589). "+
			"Hybrid groups are TLS 1.3-only, so keep a classical group when TLS 1.2 is still allowed. "+
			tlsCoverageNote+" Empty uses Go defaults.")

	return cmd
}

// runController runs the GitOps Promoter operator until the process is signalled or a component fails.
//
//nolint:gocyclo,funlen,maintidx // linear startup wiring
func runController(
	metricsAddr string,
	probeAddr string,
	pprofAddr string,
	enableLeaderElection bool,
	secureMetrics bool,
	enableHTTP2 bool,
	apiserverCertRotation *certrotation.Options,
	tlsSettings utils.TLSSettings,
	clientConfig clientcmd.ClientConfig,
) error {
	controllerNamespace, _, err := clientConfig.Namespace()
	if err != nil {
		setupLog.Error(err, "failed to get namespace")
		os.Exit(1)
	}
	if controllerNamespace == "" {
		return errors.New("kubeconfig must set a default (install) namespace")
	}

	apiserverCertRotation.Namespace = controllerNamespace
	if err := apiserverCertRotation.Validate(); err != nil {
		return fmt.Errorf("invalid apiserver cert rotation options: %w", err)
	}

	warnings, err := utils.SetProcessTLSSettings(tlsSettings)
	if err != nil {
		setupLog.Error(err, "invalid TLS settings")
		os.Exit(1)
	}
	for _, warning := range warnings {
		setupLog.Info(warning)
	}
	if err := utils.ConfigureDefaultHTTPTransport(); err != nil {
		setupLog.Error(err, "failed to configure default HTTP transport")
		os.Exit(1)
	}

	defer func() {
		if r := recover(); r != nil {
			setupLog.Error(nil, "recovered from panic", "panic", r, "trace", string(debug.Stack()))
			os.Exit(1)
		}
	}()

	// TLS options shared by the metrics and webhook servers.
	tlsOpts := []func(*tls.Config){utils.ApplyProcessTLSConfig}
	if !enableHTTP2 {
		// If HTTP/2 is enabled, the server is vulnerable to the HTTP/2 Stream Cancellation and
		// Rapid Reset CVEs, so it is disabled unless explicitly requested.
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			setupLog.Info("disabling http/2")
			c.NextProtos = []string{"http/1.1"}
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: tlsOpts,
	})

	provider := kubeconfigprovider.New(kubeconfigprovider.Options{
		Namespace:             controllerNamespace,
		KubeconfigSecretLabel: constants.KubeconfigSecretLabel,
		KubeconfigSecretKey:   constants.KubeconfigSecretKey,
		ClusterOptions: []cluster.Option{
			func(clusterOptions *cluster.Options) {
				clusterOptions.Scheme = scheme
				clusterOptions.Cache = promotercache.ProviderClusterCacheOptions()
			},
		},
	})

	restConfig := ctrl.GetConfigOrDie()
	processSignalsCtx := ctrl.SetupSignalHandler()

	if err := settings.BootstrapControllerInstanceID(processSignalsCtx, restConfig, controllerNamespace); err != nil {
		return fmt.Errorf("bootstrap controller instance ID: %w", err)
	}
	instanceID := settings.ControllerInstanceID()
	if instanceID != nil {
		setupLog.Info("controller instance ID", "instanceID", *instanceID)
	} else {
		setupLog.Info("controller instance ID not set")
	}

	scope, clusterScmProviderMode, err := getStartupSettings(processSignalsCtx, restConfig, controllerNamespace)
	if err != nil {
		return fmt.Errorf("read startup config: %w", err)
	}
	clusterScmProviderEnabled := clusterScmProviderMode != promoterv1alpha1.FeatureModeDisabled

	cacheOpts, err := promotercache.WithArgoCDApplicationIfInstalled(
		promotercache.OptionsForInstanceID(instanceID, controllerNamespace), restConfig)
	if err != nil {
		return fmt.Errorf("build instance-id cache options: %w", err)
	}
	if scope == promoterv1alpha1.ControllerScopeNamespace {
		setupLog.Info("restricting cache to controller namespace", "namespace", controllerNamespace)
		cacheOpts.DefaultNamespaces = map[string]cache.Config{controllerNamespace: {}}
	}

	runCtx, shutdown := context.WithCancel(processSignalsCtx)
	defer shutdown()

	mcMgr, err := mcmanager.New(restConfig, provider, ctrl.Options{
		Scheme: scheme,
		Client: promotercache.ClientOptions(),
		Cache:  cacheOpts,
		Metrics: metricsserver.Options{
			BindAddress:    metricsAddr,
			SecureServing:  secureMetrics,
			TLSOpts:        tlsOpts,
			FilterProvider: metrics.ScrapeLogFilterProvider(),
		},
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		PprofBindAddress:       pprofAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "b21a50c7.argoproj.io",
	})
	if err != nil {
		panic(fmt.Errorf("unable to start manager: %w", err))
	}
	if mcMgr == nil {
		panic("unable to start manager: manager is nil")
	}

	localManager := mcMgr.GetLocalManager()

	if apiserverCertRotation.Enabled {
		if err := certrotation.AddToManager(localManager, apiserverCertRotation); err != nil {
			panic(fmt.Errorf("unable to set up apiserver cert rotation: %w", err))
		}
	}

	if err := localManager.Add(metrics.NewResourceCountRunnable(localManager.GetCache(), clusterScmProviderEnabled)); err != nil {
		panic(fmt.Errorf("unable to add resource count metrics runnable: %w", err))
	}

	settingsMgr := settings.NewManager(localManager.GetClient(), localManager.GetAPIReader(), settings.ManagerConfig{
		ControllerNamespace: controllerNamespace,
	})

	// PullRequest is set up before ChangeTransferPolicy so the CTP controller can enqueue PR reconciles.
	prReconciler := &controller.PullRequestReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("PullRequest"),
		SettingsMgr: settingsMgr,
	}
	if err := prReconciler.SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create PullRequest controller: %w", err))
	}

	// ChangeTransferPolicyHistory is set up before ChangeTransferPolicy so the CTP controller can
	// enqueue history rebuilds.
	ctphReconciler := &controller.ChangeTransferPolicyHistoryReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("ChangeTransferPolicyHistory"),
		SettingsMgr: settingsMgr,
	}
	if err := ctphReconciler.SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create ChangeTransferPolicyHistory controller: %w", err))
	}

	ctpReconciler := &controller.ChangeTransferPolicyReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("ChangeTransferPolicy"),
		SettingsMgr: settingsMgr,
		EnqueuePR:   prReconciler.GetEnqueueFunc(),
		EnqueueCTPH: ctphReconciler.GetEnqueueFunc(),
	}
	if err := ctpReconciler.SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create ChangeTransferPolicy controller: %w", err))
	}

	if err := (&controller.RestoreActiveCommitReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("RestoreActiveCommit"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create RestoreActiveCommit controller: %w", err))
	}

	if err := (&controller.CommitStatusReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("CommitStatus"),
		SettingsMgr: settingsMgr,
		EnqueueCTP:  ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create CommitStatus controller: %w", err))
	}

	if err := (&controller.PromotionStrategyReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		RESTMapper:  localManager.GetRESTMapper(),
		Recorder:    localManager.GetEventRecorder("PromotionStrategy"),
		SettingsMgr: settingsMgr,
		EnqueueCTP:  ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create PromotionStrategy controller: %w", err))
	}

	if err := (&controller.ScmProviderReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("ScmProvider"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create ScmProvider controller: %w", err))
	}

	if err := (&controller.GitRepositoryReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("GitRepository"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create GitRepository controller: %w", err))
	}

	if err := (&controller.ArgoCDCommitStatusReconciler{
		Manager:            mcMgr,
		SettingsMgr:        settingsMgr,
		KubeConfigProvider: provider,
		Recorder:           localManager.GetEventRecorder("ArgoCDCommitStatus"),
	}).SetupWithManager(runCtx, mcMgr); err != nil {
		panic(fmt.Errorf("unable to create ArgoCDCommitStatus controller: %w", err))
	}

	if err := (&controller.ControllerConfigurationReconciler{
		Client:              localManager.GetClient(),
		Scheme:              localManager.GetScheme(),
		Recorder:            localManager.GetEventRecorder("ControllerConfiguration"),
		ControllerNamespace: controllerNamespace,
		StartupInstanceID:   instanceID,
		Shutdown:            shutdown,
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create ControllerConfiguration controller: %w", err))
	}

	if clusterScmProviderEnabled {
		if err := (&controller.ClusterScmProviderReconciler{
			Client:      localManager.GetClient(),
			Scheme:      localManager.GetScheme(),
			Recorder:    localManager.GetEventRecorder("ClusterScmProvider"),
			SettingsMgr: settingsMgr,
		}).SetupWithManager(runCtx, localManager); err != nil {
			panic(fmt.Errorf("unable to create ClusterScmProvider controller: %w", err))
		}
	} else {
		setupLog.Info("ClusterScmProvider support is disabled; not starting its controller")
	}

	if err := (&controller.TimedCommitStatusReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("TimedCommitStatus"),
		SettingsMgr: settingsMgr,
		EnqueueCTP:  ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create TimedCommitStatus controller: %w", err))
	}

	if err := (&controller.GitCommitStatusReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("GitCommitStatus"),
		SettingsMgr: settingsMgr,
		EnqueueCTP:  ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create GitCommitStatus controller: %w", err))
	}

	if err := (&controller.WebRequestCommitStatusReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("WebRequestCommitStatus"),
		SettingsMgr: settingsMgr,
		EnqueueCTP:  ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create WebRequestCommitStatus controller: %w", err))
	}

	if err := (&controller.DependentsSuccessfulCommitStatusReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("DependentsSuccessfulCommitStatus"),
		SettingsMgr: settingsMgr,
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create DependentsSuccessfulCommitStatus controller: %w", err))
	}

	if err := (&controller.ScheduledCommitStatusReconciler{
		Client:      localManager.GetClient(),
		Scheme:      localManager.GetScheme(),
		Recorder:    localManager.GetEventRecorder("ScheduledCommitStatus"),
		SettingsMgr: settingsMgr,
		EnqueueCTP:  ctpReconciler.GetEnqueueFunc(),
	}).SetupWithManager(runCtx, localManager); err != nil {
		panic(fmt.Errorf("unable to create ScheduledCommitStatus controller: %w", err))
	}
	//+kubebuilder:scaffold:builder

	if err := localManager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		panic(fmt.Errorf("unable to set up health check: %w", err))
	}
	if err := localManager.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		panic(fmt.Errorf("unable to set up ready check: %w", err))
	}

	whr := webhookreceiver.NewWebhookReceiver(localManager, webhookreceiver.EnqueueFunc(ctpReconciler.GetEnqueueFunc()))

	g, ctx := errgroup.WithContext(runCtx)

	if err := provider.SetupWithManager(ctx, mcMgr); err != nil {
		panic(fmt.Errorf("unable to set up kubeconfig provider: %w", err))
	}

	g.Go(func() error {
		setupLog.Info("starting manager")
		return ignoreCanceled(mcMgr.Start(ctx))
	})
	g.Go(func() error {
		setupLog.Info("starting webhook receiver", "port", constants.WebhookReceiverPort)
		return ignoreCanceled(whr.Start(ctx, fmt.Sprintf(":%d", constants.WebhookReceiverPort)))
	})

	groupErr := g.Wait()
	if groupErr != nil {
		setupLog.Error(groupErr, "controller exited with error")
		shutdown()
	}

	setupLog.Info("Cleaning up cloned directories")
	for _, path := range gitpaths.GetValues() {
		if err := os.RemoveAll(path); err != nil {
			setupLog.Error(err, "failed to remove cloned directory", "path", path)
		}
	}

	if groupErr != nil {
		return fmt.Errorf("controller startup failed: %w", groupErr)
	}
	return nil
}

// getStartupSettings reads the controller scope and ClusterScmProvider mode from the
// ControllerConfiguration with a direct (uncached) client, before any manager cache exists.
func getStartupSettings(ctx context.Context, restCfg *rest.Config, controllerNamespace string) (promoterv1alpha1.ControllerScope, promoterv1alpha1.FeatureMode, error) {
	c, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return "", "", fmt.Errorf("create kubernetes client for bootstrap: %w", err)
	}
	settingsMgr := settings.NewManager(c, c, settings.ManagerConfig{ControllerNamespace: controllerNamespace})

	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	scope, err := settingsMgr.GetScopeDirect(readCtx)
	if err != nil {
		return "", "", fmt.Errorf("bootstrap read of ControllerConfiguration: %w", err)
	}
	mode, err := settingsMgr.GetClusterScmProviderModeDirect(readCtx)
	if err != nil {
		return "", "", fmt.Errorf("bootstrap read of ControllerConfiguration: %w", err)
	}
	return scope, mode, nil
}

// newDashboardCommand builds the `dashboard` subcommand.
func newDashboardCommand(clientConfig clientcmd.ClientConfig) *cobra.Command {
	var port int

	cmd := &cobra.Command{
		Use:   "dashboard",
		Short: "GitOps Promoter dashboard",
		RunE: func(_ *cobra.Command, _ []string) error {
			restConfig, err := clientConfig.ClientConfig()
			if err != nil {
				return fmt.Errorf("failed to get client config: %w", err)
			}

			mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
				Scheme: scheme,
				Client: promotercache.ClientOptions(),
				Metrics: metricsserver.Options{
					BindAddress:    ":9082",
					FilterProvider: metrics.ScrapeLogFilterProvider(),
				},
			})
			if err != nil {
				return fmt.Errorf("failed to create manager: %w", err)
			}

			if err := viewv1alpha1.AddToScheme(mgr.GetScheme()); err != nil {
				return fmt.Errorf("failed to register dashboard scheme: %w", err)
			}

			ctx, shutdown := context.WithCancel(ctrl.SetupSignalHandler())
			defer shutdown()

			ws := webserver.NewWebServer(mgr)
			if err := ws.SetupWithManager(mgr); err != nil {
				return fmt.Errorf("failed to set up WebServer controller: %w", err)
			}

			// The manager cache must not start before the view group is discoverable.
			if err := waitForViewAPI(ctx, restConfig); err != nil {
				return fmt.Errorf("dashboard aggregation API did not become available: %w", err)
			}

			mgrErr := make(chan error, 1)
			go func() {
				if err := mgr.Start(ctx); err != nil {
					setupLog.Error(err, "dashboard manager exited with error")
					mgrErr <- err
					shutdown()
				}
			}()

			if err := ws.StartDashboard(ctx, fmt.Sprintf(":%d", port)); err != nil {
				return fmt.Errorf("dashboard server failed: %w", err)
			}

			select {
			case err := <-mgrErr:
				return fmt.Errorf("dashboard manager exited: %w", err)
			default:
				return nil
			}
		},
	}

	cmd.Flags().IntVarP(&port, "port", "p", 8080, "Port to run the dashboard on")

	return cmd
}

// waitForViewAPI blocks until the dashboard aggregation API group version is discoverable.
func waitForViewAPI(ctx context.Context, restConfig *rest.Config) error {
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("failed to create discovery client: %w", err)
	}

	err = wait.PollUntilContextCancel(ctx, 2*time.Second, true, func(_ context.Context) (bool, error) {
		if _, err := discoveryClient.ServerResourcesForGroupVersion(viewGroupVersion); err != nil {
			setupLog.Info("waiting for dashboard aggregation API", "groupVersion", viewGroupVersion, "error", err.Error())
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("failed waiting for group version %q: %w", viewGroupVersion, err)
	}
	return nil
}

// newAPIServerCommand builds the `apiserver` subcommand.
func newAPIServerCommand(clientConfig clientcmd.ClientConfig) *cobra.Command {
	opts := apiserver.NewOptions()

	cmd := &cobra.Command{
		Use:   "apiserver",
		Short: "GitOps Promoter dashboard aggregation API server",
		Long: "Runs the dashboard aggregation layer: an extension apiserver that serves a read-only, " +
			"server-computed PromotionStrategyDetails bundle. Register it with the kube-aggregator via an APIService.",
		RunE: func(_ *cobra.Command, _ []string) error {
			restConfig, err := clientConfig.ClientConfig()
			if err != nil {
				return fmt.Errorf("failed to get client config: %w", err)
			}

			ctx := ctrl.SetupSignalHandler()

			namespace, _, err := clientConfig.Namespace()
			if err != nil {
				return fmt.Errorf("failed to get namespace: %w", err)
			}

			scope, mode, err := getStartupSettings(ctx, restConfig, namespace)
			if err != nil {
				return fmt.Errorf("read startup config: %w", err)
			}
			opts.ClusterScmProviderMode = mode
			if scope == promoterv1alpha1.ControllerScopeNamespace {
				opts.Namespace = namespace
			}

			if err := apiserver.Run(ctx, restConfig, opts); err != nil {
				return fmt.Errorf("apiserver exited with error: %w", err)
			}
			return nil
		},
	}

	opts.AddFlags(cmd.Flags())

	return cmd
}

// newVersionCommand builds the `version` subcommand.
func newVersionCommand() *cobra.Command {
	var short bool

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, _ []string) {
			v := version.Get()
			out := cmd.OutOrStdout()
			if short {
				_, _ = fmt.Fprintln(out, v.Version)
				return
			}
			_, _ = fmt.Fprintf(out, "%s: %s\n  BuildDate: %s\n  GoVersion: %s\n  Compiler: %s\n  Platform: %s\n",
				version.CommandCLI, v.Version, v.BuildDate, v.GoVersion, v.Compiler, v.Platform)
		},
	}

	cmd.Flags().BoolVar(&short, "short", false, "Print just the version number")

	return cmd
}

// ignoreCanceled returns nil when err is (or wraps) context.Canceled, otherwise err.
func ignoreCanceled(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
