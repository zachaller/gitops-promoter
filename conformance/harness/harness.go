// Package harness runs black-box conformance tests against an implementation of the GitOps Promoter
// controller that is started as a separate process. The implementation can be written in any language:
// the harness only talks to it through a Kubernetes API server (envtest: a real kube-apiserver and etcd,
// with the promoter CRDs installed) and observes what it writes there.
//
// Contract with the implementation (see conformance/specs/common.md):
//   - It is started as `bash -c "$CONFORMANCE_IMPL"` with KUBECONFIG pointing at a kubeconfig whose current
//     context sets the controller namespace (ControllerNamespace).
//   - It is stopped with SIGTERM.
//
// The harness plays the parts of the system the implementation under test does not provide: it writes
// PromotionStrategy status directly, and a stand-in CommitStatus controller marks CommitStatuses Ready.
package harness

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

const (
	// ControllerNamespace is the implementation's install namespace (the kubeconfig context namespace).
	ControllerNamespace = "promoter-system"
	// ControllerConfigurationName is the ControllerConfiguration the implementation reads.
	ControllerConfigurationName = "promoter-controller-configuration"
	// NotReadySha: the stand-in CommitStatus controller marks a CommitStatus with this spec.sha Ready=False.
	NotReadySha = "badbadbadbadbadbadbadbadbadbadbadbadbad0"
)

// Env is a running control plane plus the implementation under test.
type Env struct {
	Client     client.Client
	Scheme     *k8sruntime.Scheme
	Kubeconfig string
	LogDir     string

	testEnv *envtest.Environment
	cfg     *rest.Config

	mu      sync.Mutex
	impl    *exec.Cmd
	implLog *os.File
	implRun int
	exited  chan struct{}
	stopCS  context.CancelFunc
}

// RepoRoot is the gitops-promoter repository root (two levels above this file).
func RepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// Start starts envtest with the promoter CRDs, writes a kubeconfig, creates the controller namespace and
// a ControllerConfiguration (the shipped defaults, renamed, with the given overrides), and starts the
// stand-in CommitStatus controller. It does not start the implementation (see StartImpl).
func Start(logDir string, mutateConfig func(*promoterv1alpha1.ControllerConfiguration)) (*Env, error) {
	scheme := k8sruntime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(promoterv1alpha1.AddToScheme(scheme))

	root := RepoRoot()
	crdDir := os.Getenv("CONFORMANCE_CRD_DIR") // devcluster sets this; the suite uses the repository's CRDs
	if crdDir == "" {
		crdDir = filepath.Join(root, "config", "crd", "bases")
	}
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{crdDir},
		ErrorIfCRDPathMissing: true,
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		matches, _ := filepath.Glob(filepath.Join(root, "bin", "k8s", "*-linux-amd64"))
		if len(matches) > 0 {
			testEnv.BinaryAssetsDirectory = matches[0]
		}
	}
	cfg, err := testEnv.Start()
	if err != nil {
		return nil, fmt.Errorf("start envtest: %w", err)
	}
	e := &Env{Scheme: scheme, testEnv: testEnv, cfg: cfg, LogDir: logDir}
	if e.Client, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	if e.Kubeconfig, err = writeKubeconfig(cfg, filepath.Join(logDir, "kubeconfig")); err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err := e.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ControllerNamespace}}); err != nil {
		return nil, err
	}
	cc, err := ShippedControllerConfiguration()
	if err != nil {
		return nil, err
	}
	if mutateConfig != nil {
		mutateConfig(cc)
	}
	if err := e.Client.Create(ctx, cc); err != nil {
		return nil, fmt.Errorf("create ControllerConfiguration: %w", err)
	}
	csCtx, cancel := context.WithCancel(ctx)
	e.stopCS = cancel
	go e.runStandInCommitStatusController(csCtx)
	return e, nil
}

// ShippedControllerConfiguration loads config/config/controllerconfiguration.yaml, renamed and placed in
// the controller namespace.
func ShippedControllerConfiguration() (*promoterv1alpha1.ControllerConfiguration, error) {
	path := os.Getenv("CONFORMANCE_CONTROLLER_CONFIG") // devcluster sets this
	if path == "" {
		path = filepath.Join(RepoRoot(), "config", "config", "controllerconfiguration.yaml")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cc := &promoterv1alpha1.ControllerConfiguration{}
	if err := yaml.Unmarshal(data, cc); err != nil {
		return nil, err
	}
	cc.ObjectMeta = metav1.ObjectMeta{Name: ControllerConfigurationName, Namespace: ControllerNamespace}
	return cc, nil
}

func writeKubeconfig(cfg *rest.Config, path string) (string, error) {
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["admin"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken,
	}
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "admin", Namespace: ControllerNamespace}
	kc.CurrentContext = "envtest"
	return path, clientcmd.WriteToFile(*kc, path)
}

// StartImpl starts the implementation under test ($CONFORMANCE_IMPL) and returns once it is running.
func (e *Env) StartImpl() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.impl != nil {
		return fmt.Errorf("implementation already running")
	}
	cmdline := os.Getenv("CONFORMANCE_IMPL")
	if cmdline == "" {
		return fmt.Errorf("CONFORMANCE_IMPL is not set (the command that starts the implementation under test)")
	}
	e.implRun++
	logf, err := os.Create(filepath.Join(e.LogDir, fmt.Sprintf("impl-%d.log", e.implRun)))
	if err != nil {
		return err
	}
	cmd := exec.Command("bash", "-c", cmdline)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+e.Kubeconfig)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return fmt.Errorf("start implementation: %w", err)
	}
	e.impl, e.implLog, e.exited = cmd, logf, make(chan struct{})
	exited := e.exited
	go func() { _ = cmd.Wait(); close(exited) }()
	return nil
}

// ImplExited reports whether the implementation process has exited.
func (e *Env) ImplExited() bool {
	e.mu.Lock()
	ch := e.exited
	e.mu.Unlock()
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// StopImpl sends SIGTERM to the implementation's process group and waits up to 15s (then SIGKILL).
func (e *Env) StopImpl() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.impl == nil {
		return
	}
	pgid := e.impl.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-e.exited:
	case <-time.After(15 * time.Second):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-e.exited
	}
	_ = e.implLog.Close()
	e.impl, e.implLog = nil, nil
}

// ImplLogTail returns the last n bytes of the current (or last) implementation log.
func (e *Env) ImplLogTail(n int) string {
	data, err := os.ReadFile(filepath.Join(e.LogDir, fmt.Sprintf("impl-%d.log", e.implRun)))
	if err != nil {
		return ""
	}
	if len(data) > n {
		data = data[len(data)-n:]
	}
	return string(data)
}

// Stop stops the implementation, the stand-in controller and the control plane.
func (e *Env) Stop() {
	e.StopImpl()
	if e.stopCS != nil {
		e.stopCS()
	}
	_ = e.testEnv.Stop()
}

// runStandInCommitStatusController marks every CommitStatus Ready=True for its current generation
// (Ready=False, reason TestNotReady, when spec.sha is NotReadySha), standing in for the CommitStatus
// controller, which is not part of the implementation under test.
func (e *Env) runStandInCommitStatusController(ctx context.Context) {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var list promoterv1alpha1.CommitStatusList
		if err := e.Client.List(ctx, &list); err != nil {
			continue
		}
		for i := range list.Items {
			cs := &list.Items[i]
			want := metav1.Condition{
				Type: "Ready", Status: metav1.ConditionTrue, Reason: "ReconciliationSuccess",
				Message: "stand-in CommitStatus controller", ObservedGeneration: cs.Generation,
			}
			if cs.Spec.Sha == NotReadySha {
				want.Status, want.Reason, want.Message = metav1.ConditionFalse, "TestNotReady", "stand-in: not ready"
			}
			cur := meta.FindStatusCondition(cs.Status.Conditions, "Ready")
			if cur != nil && cur.Status == want.Status && cur.ObservedGeneration == want.ObservedGeneration {
				continue
			}
			meta.SetStatusCondition(&cs.Status.Conditions, want)
			_ = e.Client.Status().Update(ctx, cs)
		}
	}
}

// EventsFor lists the core/v1 Events in ns whose involved object has the given name, as
// "<type> <reason>: <message>" lines (events.k8s.io/v1 Events are visible here too).
func (e *Env) EventsFor(ctx context.Context, ns, name string) ([]string, error) {
	var list corev1.EventList
	if err := e.Client.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	var out []string
	for _, ev := range list.Items {
		if ev.InvolvedObject.Name == name {
			out = append(out, fmt.Sprintf("%s %s: %s", ev.Type, ev.Reason, ev.Message))
		}
	}
	return out, nil
}

// ToYAML renders an object for failure messages.
func ToYAML(obj any) string {
	data, err := yaml.Marshal(obj)
	if err != nil {
		return fmt.Sprint(obj)
	}
	return string(bytes.TrimSpace(data))
}

// Indent prefixes each line.
func Indent(s string) string { return "    " + strings.ReplaceAll(s, "\n", "\n    ") }
