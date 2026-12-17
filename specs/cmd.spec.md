---
specmd: 1
id: cmd
title: promoter binary (cobra root, controller / dashboard / apiserver / demo / version subcommands)
package: github.com/argoproj-labs/gitops-promoter/cmd
dir: cmd
implements:
  - cmd/main.go
generated: []
tests: []
depends_on:
  - api.v1alpha1
  - api.view.v1alpha1
  - cmd.demo
  - internal.apiserver
  - internal.cache
  - internal.certrotation
  - internal.controller--core
  - internal.metrics
  - internal.settings
  - internal.types.constants
  - internal.utils
  - internal.utils.gitpaths
  - internal.version
  - internal.webhookreceiver
  - internal.webserver
---

## Purpose

`package main` of the single GitOps Promoter binary (built as `bin/manager`, invoked as `promoter`). A cobra root
command configures logging and kubeconfig flags and dispatches to subcommands: `controller` (the operator:
a multicluster controller-runtime manager running every reconciler plus the SCM webhook receiver), `dashboard`
(the web UI server, [[internal.webserver]]), `apiserver` (the aggregated view API server, [[internal.apiserver]]),
`demo` ([[cmd.demo]]) and `version`. No Go tests cover this file; e2e tests and the deployment manifests under
`config/` invoke the binary with the flags below, so flag names, defaults and wiring are the contract.

## API

```go
package main

import (
	"context"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/certrotation"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

var (
	scheme   = utils.GetScheme()            // shared scheme for every manager/client
	setupLog = ctrl.Log.WithName("setup")
)

func main()                                                             // B1
func newCommand() *cobra.Command                                        // B2
func addKubectlFlags(flags *pflag.FlagSet) clientcmd.ClientConfig      // B3
func newControllerCommand(clientConfig clientcmd.ClientConfig) *cobra.Command // B10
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
) error                                                                 // B11–B19
func getStartupSettings(ctx context.Context, restCfg *rest.Config, controllerNamespace string) (promoterv1alpha1.ControllerScope, promoterv1alpha1.FeatureMode, error) // B20
func newDashboardCommand(clientConfig clientcmd.ClientConfig) *cobra.Command // B30
func waitForViewAPI(ctx context.Context, restConfig *rest.Config) error      // B31
func newAPIServerCommand(clientConfig clientcmd.ClientConfig) *cobra.Command // B40
func newVersionCommand() *cobra.Command                                      // B50
func ignoreCanceled(err error) error // nil when errors.Is(err, context.Canceled), else err
```

The file MUST blank-import `k8s.io/client-go/plugin/pkg/client/auth` (all client auth plugins) and keep the
kubebuilder scaffold markers `//+kubebuilder:scaffold:imports` (end of imports) and
`//+kubebuilder:scaffold:builder` (after the last reconciler registration).

## Behavior

### Root command

- **B1** `main` executes `newCommand()`; on error exits with status 1.
- **B2** `newCommand` builds the root command `Use: "promoter"`, `Short: "GitOps Promoter"`,
  `Version: version.Get().Version`, version template `version.CommandCLI + ": {{.Version}}\n"`
  (i.e. `gitops-promoter: <version>`). Logging: a `zap.Options{Development: true, Level: zapcore.InfoLevel,
  TimeEncoder: zapcore.RFC3339NanoTimeEncoder}` is bound to a temporary Go `flag.FlagSet` (`opts.BindFlags`) and every
  resulting flag is added to the root **persistent** flags (`AddGoFlag`) — so `--zap-devel`, `--zap-encoder`,
  `--zap-log-level`, `--zap-stacktrace-level`, `--zap-time-encoding` are accepted by every subcommand. A
  `PersistentPreRun` creates `zap.New(zap.UseFlagOptions(&opts))` and installs it with both `ctrl.SetLogger` and
  `klog.SetLogger`. Then `addKubectlFlags(cmd.PersistentFlags())` and subcommands, in this order: controller, dashboard,
  apiserver, `demo.NewDemoCommand()`, version. The root sets no `Long`, `Run`, `SilenceUsage` or `SilenceErrors`
  (cobra defaults: a RunE error prints `Error: <err>` and the usage).
- **B3** `addKubectlFlags`: default loading rules (`clientcmd.NewDefaultClientConfigLoadingRules()` with
  `DefaultClientConfig = &clientcmd.DefaultClientConfig`), a persistent `--kubeconfig` string flag (default `""`, help
  `Path to a kube config. Only required if out-of-cluster`) bound to `loadingRules.ExplicitPath`, plus all standard
  kubectl override flags via `clientcmd.BindOverrideFlags(&overrides, flags, clientcmd.RecommendedConfigOverrideFlags(""))`
  (`--namespace`, `--context`, `--cluster`, `--user`, `--server`, ...). Returns
  `clientcmd.NewInteractiveDeferredLoadingClientConfig(loadingRules, &overrides, os.Stdin)`.

### `controller` subcommand

- **B10** `Use: "controller"`, `Short: "GitOps Promoter controller"`, RunE → `runController(...)`. Flags (name, type,
  default, help verbatim):

  | Flag | Type | Default | Help |
  |---|---|---|---|
  | `metrics-bind-address` | string | `:9080` | `The address the metric endpoint binds to.` |
  | `health-probe-bind-address` | string | `:9081` | `The address the probe endpoint binds to.` |
  | `pprof-bind-address` | string | `""` | `The address the pprof endpoint binds to. If unset, pprof is disabled.` |
  | `leader-elect` | bool | false | `Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.` |
  | `metrics-secure` | bool | false | `If set the metrics endpoint is served securely` |
  | `enable-http2` | bool | false | `If set, HTTP/2 will be enabled for the metrics and webhook servers` |
  | `tls-min-version` | string | `""` | see B10a |
  | `tls-cipher-suites` | string slice | nil | see B10a |
  | `tls-curve-preferences` | int32 slice | nil | see B10a |

  Registration order is the table order, with the certrotation flags inserted as stated below. Both slice flags
  use `StringSliceVar`/`Int32SliceVar` with a nil default; pflag treats `[]` as a zero default only for string
  (and int) slices, so `--help` prints `(default [])` after the `tls-curve-preferences` help and nothing for
  `tls-cipher-suites`.

  plus the flags of `certrotation.NewOptions()` registered with its `AddFlags(cmd.Flags())` (e.g.
  `--apiserver-cert-rotation`; [[internal.certrotation]]), registered after `enable-http2` and before the TLS flags.
  The TLS flags fill `utils.TLSSettings{MinVersion, CipherSuites, CurvePreferences}`.
- **B10a** TLS flag help texts, with `coverageNote` = `Applies to the controller's metrics/webhook servers, Go HTTP clients
  built from http.DefaultTransport, and mTLS clients. Does not apply to git subprocesses or the Kubernetes API client.`:
  - `tls-min-version`: `Minimum TLS version. Possible values: VersionTLS12, VersionTLS13. VersionTLS10 and VersionTLS11 are rejected. <coverageNote> Empty uses Go defaults (TLS 1.2).`
  - `tls-cipher-suites`: `Comma-separated list of TLS 1.2 cipher suites. Possible values: <strings.Join(utils.ConfigurableTLSCipherNames(), ", ")>. TLS 1.3 suite names and insecure suites are rejected. <coverageNote> Has no effect when --tls-min-version is VersionTLS13 or higher.`
  - `tls-curve-preferences`: `Comma-separated list of numeric Go crypto/tls CurveID values. See https://pkg.go.dev/crypto/tls#CurveID. The list order is ignored; Go chooses using its own preference order. A non-empty list replaces Go's default set, so any omitted group is disabled, including the hybrid post-quantum groups (on Go 1.27: X25519MLKEM768=4588, SecP256r1MLKEM768=4587, SecP384r1MLKEM1024=4589). Hybrid groups are TLS 1.3-only, so keep a classical group when TLS 1.2 is still allowed. <coverageNote> Empty uses Go defaults.`
- **B11** `runController` startup, in order:
  1. controller namespace = `clientConfig.Namespace()` (error → log and `os.Exit(1)`); empty →
     return error `kubeconfig must set a default (install) namespace`;
  2. `apiserverCertRotation.Namespace = controllerNamespace`; `Validate()` error → `invalid apiserver cert rotation options: %w`;
  3. `utils.SetProcessTLSSettings(tlsSettings)` (error → log `invalid TLS settings`, exit 1; each returned warning logged
     at info), then `utils.ConfigureDefaultHTTPTransport()` (error → log, exit 1);
  4. a deferred recover logs `recovered from panic` with keys `panic` and `trace` (stack) and exits 1 (so panics are logged
     through the configured logger, e.g. as JSON).
- **B12** TLS options for metrics and webhook servers: `[]func(*tls.Config){utils.ApplyProcessTLSConfig}` plus, unless
  `enable-http2`, a function that logs `disabling http/2` and sets `NextProtos = []string{"http/1.1"}`.
  `webhookServer = webhook.NewServer(webhook.Options{TLSOpts: tlsOpts})`.
- **B13** Multicluster provider: `kubeconfigprovider.New(kubeconfigprovider.Options{Namespace: controllerNamespace,
  KubeconfigSecretLabel: constants.KubeconfigSecretLabel, KubeconfigSecretKey: constants.KubeconfigSecretKey,
  ClusterOptions: [func setting Scheme = scheme and Cache = promotercache.ProviderClusterCacheOptions()]})`
  (`sigs.k8s.io/multicluster-runtime/providers/kubeconfig`).
- **B14** `restConfig = ctrl.GetConfigOrDie()` (not `clientConfig.ClientConfig()`: the `--kubeconfig` and override
  flags of B3 only feed the controller namespace in B11, while the REST config comes from controller-runtime's own
  lookup, `KUBECONFIG`/in-cluster/`~/.kube/config`), `processSignalsCtx = ctrl.SetupSignalHandler()`. Then
  `settings.BootstrapControllerInstanceID(processSignalsCtx, restConfig, controllerNamespace)` (error →
  `bootstrap controller instance ID: %w`); `instanceID = settings.ControllerInstanceID()` (logged). Then
  `getStartupSettings` (error → `read startup config: %w`); `clusterScmProviderEnabled = mode != FeatureModeDisabled`.
- **B15** Host cache options: `promotercache.WithArgoCDApplicationIfInstalled(promotercache.OptionsForInstanceID(instanceID,
  controllerNamespace), restConfig)` (error → `build instance-id cache options: %w`). If scope ==
  `promoterv1alpha1.ControllerScopeNamespace`, set `cacheOpts.DefaultNamespaces = {controllerNamespace: {}}`.
- **B16** `runCtx, shutdown := context.WithCancel(processSignalsCtx)`. Manager:
  `mcmanager.New(restConfig, provider, ctrl.Options{Scheme: scheme, Client: promotercache.ClientOptions(), Cache: cacheOpts,
  Metrics: metricsserver.Options{BindAddress: metricsAddr, SecureServing: secureMetrics, TLSOpts: tlsOpts,
  FilterProvider: metrics.ScrapeLogFilterProvider()}, WebhookServer: webhookServer, HealthProbeBindAddress: probeAddr,
  PprofBindAddress: pprofAddr, LeaderElection: enableLeaderElection, LeaderElectionID: "b21a50c7.argoproj.io"})`.
  Error or nil manager → panic. `localManager = mcMgr.GetLocalManager()`.
- **B17** On `localManager`, in this order (any setup error panics with `unable to create <Kind> controller: %w` or
  similar):
  1. if `apiserverCertRotation.Enabled`: `certrotation.AddToManager(localManager, apiserverCertRotation)`;
  2. `localManager.Add(metrics.NewResourceCountRunnable(localManager.GetCache(), clusterScmProviderEnabled))`;
  3. `settingsMgr = settings.NewManager(localManager.GetClient(), localManager.GetAPIReader(),
     settings.ManagerConfig{ControllerNamespace: controllerNamespace})`;
  4. reconcilers, each `SetupWithManager(runCtx, localManager)` unless noted, with `Client`, `Scheme`,
     `Recorder: localManager.GetEventRecorder("<Kind>")` and `SettingsMgr: settingsMgr`, plus the extra fields shown:

  | # | Reconciler ([[internal.controller--core]] package) | Extra fields |
  |---|---|---|
  | a | `PullRequestReconciler` (kept as `prReconciler`) | — |
  | b | `ChangeTransferPolicyHistoryReconciler` (`ctphReconciler`) | — |
  | c | `ChangeTransferPolicyReconciler` (`ctpReconciler`) | `EnqueuePR: prReconciler.GetEnqueueFunc()`, `EnqueueCTPH: ctphReconciler.GetEnqueueFunc()` |
  | d | `RestoreActiveCommitReconciler` | — |
  | e | `CommitStatusReconciler` | — |
  | f | `PromotionStrategyReconciler` | `RESTMapper: localManager.GetRESTMapper()`, `EnqueueCTP: ctpReconciler.GetEnqueueFunc()` |
  | g | `ScmProviderReconciler` | — |
  | h | `GitRepositoryReconciler` | — |
  | i | `ArgoCDCommitStatusReconciler` | fields are only `Manager: mcMgr`, `SettingsMgr`, `KubeConfigProvider: provider`, `Recorder`; set up with `SetupWithManager(runCtx, mcMgr)` |
  | j | `ControllerConfigurationReconciler` | no SettingsMgr; `ControllerNamespace`, `StartupInstanceID: instanceID`, `Shutdown: shutdown` |
  | k | `ClusterScmProviderReconciler` — **only when** `clusterScmProviderEnabled` | — |
  | l | `TimedCommitStatusReconciler` | — |
  | m | `GitCommitStatusReconciler` | — |
  | n | `WebRequestCommitStatusReconciler` | — |
  | o | `DependentsSuccessfulCommitStatusReconciler` | — |
  | p | `ScheduledCommitStatusReconciler` | — |

  CTPH is set up before CTP so the CTP controller can enqueue history rebuilds. Only the
  PromotionStrategy reconciler and the webhook receiver (B18) get the CTP enqueue function; the
  CommitStatus and gate reconcilers have no `EnqueueCTP` field (CTPs watch CommitStatuses themselves).
  5. `AddHealthzCheck("healthz", healthz.Ping)` and `AddReadyzCheck("readyz", healthz.Ping)`.
- **B18** Run: `whr = webhookreceiver.NewWebhookReceiver(localManager, webhookreceiver.EnqueueFunc(ctpReconciler.GetEnqueueFunc()))`;
  errgroup `g, ctx := errgroup.WithContext(runCtx)`; `provider.SetupWithManager(ctx, mcMgr)` (error → panic); run
  `mcMgr.Start(ctx)` and `whr.Start(ctx, fmt.Sprintf(":%d", constants.WebhookReceiverPort))` (port 3333) in the group, each
  error passed through `ignoreCanceled`. If the group returns an error, log it and call `shutdown()`.
- **B19** After the group ends (always): log `Cleaning up cloned directories` and `os.RemoveAll` every path in
  `gitpaths.GetValues()` (errors logged). Then return `controller startup failed: %w` if the group failed, else nil.
- **B20** `getStartupSettings` builds a direct (uncached) `client.New(restCfg, {Scheme: scheme})` (error →
  `create kubernetes client for bootstrap: %w`) and `settings.NewManager(c, c, {ControllerNamespace})`, then with a 15 s
  timeout reads `GetScopeDirect` and `GetClusterScmProviderModeDirect` (either error →
  `bootstrap read of ControllerConfiguration: %w`).

### `dashboard` subcommand

- **B30** `Use: "dashboard"`, `Short: "GitOps Promoter dashboard"`, flag `--port`/`-p` int default `8080`
  (`Port to run the dashboard on`). RunE:
  1. `clientConfig.ClientConfig()` (error → `failed to get client config: %w`);
  2. `ctrl.NewManager(restConfig, ctrl.Options{Scheme: scheme, Client: promotercache.ClientOptions(),
     Metrics: metricsserver.Options{BindAddress: ":9082", FilterProvider: metrics.ScrapeLogFilterProvider()}})`
     (error → `failed to create manager: %w`);
  3. `viewv1alpha1.AddToScheme(mgr.GetScheme())` (error → `failed to register dashboard scheme: %w`);
  4. `ctx, shutdown := context.WithCancel(ctrl.SetupSignalHandler())`;
  5. `ws := webserver.NewWebServer(mgr)`; `ws.SetupWithManager(mgr)` (error → `failed to set up WebServer controller: %w`);
  6. `waitForViewAPI(ctx, restConfig)` (error → `dashboard aggregation API did not become available: %w`) — the manager
     cache MUST NOT start before the view group is discoverable;
  7. start `mgr.Start(ctx)` in a goroutine; on error log, send it on a buffered channel and `shutdown()`;
  8. `ws.StartDashboard(ctx, fmt.Sprintf(":%d", port))` (error → `dashboard server failed: %w`); afterwards, if the manager
     reported an error return `dashboard manager exited: %w`, else nil.
- **B31** `waitForViewAPI` creates a discovery client (error → `failed to create discovery client: %w`) and polls
  `ServerResourcesForGroupVersion("view.promoter.argoproj.io/v1alpha1")` every 2 s, immediately first
  (`wait.PollUntilContextCancel(ctx, 2*time.Second, true, ...)`), treating errors as "not yet" (logged); failure →
  `failed waiting for group version %q: %w`.

### `apiserver` subcommand

- **B40** `Use: "apiserver"`, `Short: "GitOps Promoter dashboard aggregation API server"`, `Long: "Runs the dashboard
  aggregation layer: an extension apiserver that serves a read-only, server-computed PromotionStrategyDetails bundle.
  Register it with the kube-aggregator via an APIService."`. `opts := apiserver.NewOptions()` is created when the command is
  built and `opts.AddFlags(cmd.Flags())` registers the generic apiserver flags (`--secure-port`, `--tls-cert-file`,
  `--tls-private-key-file`, `--authentication-kubeconfig`, ...). RunE: client config (error →
  `failed to get client config: %w`); `ctx := ctrl.SetupSignalHandler()`; namespace from `clientConfig.Namespace()` (error →
  `failed to get namespace: %w`); `getStartupSettings(ctx, restConfig, namespace)` (error → `read startup config: %w`);
  `opts.ClusterScmProviderMode = mode`; if scope is `ControllerScopeNamespace`, `opts.Namespace = namespace`;
  `apiserver.Run(ctx, restConfig, opts)` (error → `apiserver exited with error: %w`).

### `version` subcommand

- **B50** `Use: "version"`, `Short: "Print version information"`, flag `--short` bool default false
  (`Print just the version number`). With `--short` print `v.Version` + newline to `cmd.OutOrStdout()`. Otherwise print
  exactly `"%s: %s\n  BuildDate: %s\n  GoVersion: %s\n  Compiler: %s\n  Platform: %s\n"` with `version.CommandCLI`,
  `Version`, `BuildDate`, `GoVersion`, `Compiler`, `Platform` from `version.Get()`.

## Literals

- **L1** Leader election ID `b21a50c7.argoproj.io`; dashboard metrics bind address `:9082`; webhook receiver port
  `constants.WebhookReceiverPort` (3333); health/ready check names `healthz`, `readyz`.
- **L2** Event recorder names equal the reconciled Kind (`PullRequest`, `ChangeTransferPolicyHistory`,
  `ChangeTransferPolicy`, `RestoreActiveCommit`, `CommitStatus`, `PromotionStrategy`, `ScmProvider`, `GitRepository`,
  `ArgoCDCommitStatus`, `ControllerConfiguration`, `ClusterScmProvider`, `TimedCommitStatus`, `GitCommitStatus`,
  `WebRequestCommitStatus`, `DependentsSuccessfulCommitStatus`, `ScheduledCommitStatus`).

## Side Effects

- **X1** `controller` removes all directories registered in `gitpaths` on exit.
- **X2** Fatal setup errors either `os.Exit(1)` (namespace lookup, TLS settings) or panic (manager/reconciler setup), as
  stated above.

## Freedom

- Log message wording; whether setup errors panic or return, beyond B11's explicit return errors.
- Helper decomposition (e.g. a struct instead of many parameters for `runController`), as long as the declared
  functions exist.

## Notes

- `TimedCommitStatus` setup failure panics with a plain string (`unable to create TimedCommitStatus controller`), unlike the
  others; either form is acceptable.
- Original behaviour: the controller's REST config ignores `--kubeconfig`, `--context`, `--server` and the other B3
  override flags (B14 uses `ctrl.GetConfigOrDie()`, whose own `kubeconfig` Go flag is never parsed under cobra), while the
  controller namespace does honour them. The dashboard and apiserver subcommands use `clientConfig.ClientConfig()` and
  honour them. Keep this split.
