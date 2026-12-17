package demo

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fatih/color"
)

// ARGOCDURL is the Argo CD manifest URL template (%s = version).
const ARGOCDURL = "https://raw.githubusercontent.com/argoproj/argo-cd/%s/manifests/install-with-hydrator.yaml"

// PROMOTERURL is the GitOps Promoter release manifest URL template (%s = version): the controller
// plus the dashboard aggregation API with built-in serving certs.
const PROMOTERURL = "https://github.com/argoproj-labs/gitops-promoter/releases/download/%s/install-with-dashboard.yaml"

const (
	argoCDNamespace          = "argocd"
	promoterNamespace        = "promoter-system"
	argoCDExtensionPatchFile = "cmd/demo/config/argocd-extension.yaml"
	portForwardRetryDelay    = 2 * time.Second
)

//go:embed app/app.yaml
var appYAML []byte

//go:embed config/requeue-duration.yaml
var controllerConfigYAML []byte

//go:embed config/argocd_version
var argocd_version string //nolint:revive,staticcheck // name fixed by the spec

//go:embed config/promoter_version
var promoter_version string //nolint:revive,staticcheck // name fixed by the spec

// Installer handles cluster setup operations.
type Installer struct {
	ArgoCDURL   string
	PromoterURL string
}

// NewInstaller returns an Installer whose URLs are derived from the embedded version files.
func NewInstaller() (*Installer, error) {
	return &Installer{
		ArgoCDURL:   fmt.Sprintf(ARGOCDURL, strings.TrimSpace(argocd_version)),
		PromoterURL: fmt.Sprintf(PROMOTERURL, strings.TrimSpace(promoter_version)),
	}, nil
}

// SetupCluster installs and configures Argo CD and GitOps Promoter.
func (i *Installer) SetupCluster(ctx context.Context) error {
	if err := i.InstallArgoCD(ctx); err != nil {
		return fmt.Errorf("failed to install ArgoCD: %w", err)
	}
	if err := i.InstallGitOpsPromoter(ctx); err != nil {
		return fmt.Errorf("failed to install GitOps Promoter: %w", err)
	}
	if err := i.PatchArgoCD(ctx); err != nil {
		return fmt.Errorf("failed to patch ArgoCD: %w", err)
	}
	if err := i.PatchControllerConfiguration(ctx); err != nil {
		return fmt.Errorf("failed to patch controller configuration: %w", err)
	}
	return nil
}

// InstallArgoCD installs Argo CD (with the source hydrator) into the argocd namespace.
func (i *Installer) InstallArgoCD(ctx context.Context) error {
	color.Green("Installing Argo CD from %s", i.ArgoCDURL)
	if err := i.ensureNamespace(ctx, argoCDNamespace); err != nil {
		return err
	}
	return i.kubectlApplyURL(ctx, i.ArgoCDURL, argoCDNamespace, true, true)
}

// InstallGitOpsPromoter installs the GitOps Promoter release manifest (CRDs first).
func (i *Installer) InstallGitOpsPromoter(ctx context.Context) error {
	color.Green("Installing GitOps Promoter from %s", i.PromoterURL)
	if err := i.ensureNamespace(ctx, promoterNamespace); err != nil {
		return err
	}
	if err := i.installCRDsFromURL(ctx, i.PromoterURL); err != nil {
		return fmt.Errorf("failed to install CRDs: %w", err)
	}
	return i.kubectlApplyURL(ctx, i.PromoterURL, "", true, true)
}

// installCRDsFromURL downloads a multi-document manifest and applies only its CustomResourceDefinitions,
// so that the custom resources in the same manifest can be applied afterwards.
func (i *Installer) installCRDsFromURL(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to download manifest: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to download manifest: status %s", resp.Status)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read manifest: %w", err)
	}

	var crds []string
	for _, doc := range strings.Split(string(body), "\n---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		if strings.Contains(doc, "kind: CustomResourceDefinition") {
			crds = append(crds, doc)
		}
	}
	if len(crds) == 0 {
		return errors.New("no CRDs found in manifest")
	}

	cmd := exec.CommandContext(ctx, "kubectl", "apply", "--server-side", "-f", "-")
	cmd.Stdin = strings.NewReader(strings.Join(crds, "\n---\n"))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubectl apply CRDs failed: %w", err)
	}
	return nil
}

// PatchArgoCD patches the argocd-server deployment with the GitOps Promoter UI extension.
func (i *Installer) PatchArgoCD(ctx context.Context) error {
	if err := i.runKubectl(ctx, "patch", "deployment", "argocd-server", "-n", argoCDNamespace,
		"--patch-file", argoCDExtensionPatchFile); err != nil {
		return fmt.Errorf("kubectl patch failed: %w", err)
	}
	return nil
}

// PatchControllerConfiguration shortens the requeue durations of the controller configuration for the demo.
func (i *Installer) PatchControllerConfiguration(ctx context.Context) error {
	if err := i.runKubectl(ctx, "patch", "controllerconfiguration", "promoter-controller-configuration",
		"-n", promoterNamespace, "--type", "merge", "--patch", string(controllerConfigYAML)); err != nil {
		return fmt.Errorf("failed to patch controller configuration: %w", err)
	}
	return nil
}

// ApplyBaseApp applies the Argo CD Application that points at the demo repository.
func (i *Installer) ApplyBaseApp(ctx context.Context, githubUser string, repoName string) error {
	manifest := strings.ReplaceAll(string(appYAML), "<GITHUB_ORG_USERNAME>", githubUser)
	manifest = strings.ReplaceAll(manifest, "<REPO_NAME>", repoName)
	return i.kubectlApplyManifest(ctx, manifest, argoCDNamespace)
}

// RefreshApp requests a hard refresh of an Argo CD Application.
func (i *Installer) RefreshApp(ctx context.Context, appName string) error {
	if err := i.runKubectl(ctx, "annotate", "application", appName, "-n", argoCDNamespace,
		"argocd.argoproj.io/refresh=hard", "--overwrite"); err != nil {
		return fmt.Errorf("failed to refresh app %s: %w", appName, err)
	}
	return nil
}

// PortForward port-forwards the Argo CD UI and blocks until SIGINT or SIGTERM.
func (i *Installer) PortForward(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	green := color.New(color.FgGreen)
	_, _ = green.Println()
	_, _ = green.Println("ArgoCD UI:         https://localhost:8000")

	password, err := i.getArgoCDPassword(ctx)
	if err != nil {
		_, _ = color.New(color.FgRed).Printf("Failed to get the Argo CD admin password: %v\n", err)
	} else {
		_, _ = green.Println("ArgoCD username:   admin")
		_, _ = green.Printf("ArgoCD password:   %s\n", password)
	}
	_, _ = green.Println()
	_, _ = green.Println("Press Ctrl+C to stop port-forwarding.")

	go i.runPortForwardWithRetry(ctx, "argocd-server", argoCDNamespace, "8000:443")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case <-sigCh:
	case <-ctx.Done():
	}

	cancel()
	_, _ = green.Println("Stopping port-forward.")
	return nil
}

// runPortForwardWithRetry runs kubectl port-forward until ctx is cancelled, restarting it after failures.
func (i *Installer) runPortForwardWithRetry(ctx context.Context, svc, namespace, ports string) {
	for {
		if ctx.Err() != nil {
			return
		}

		cmd := exec.CommandContext(ctx, "kubectl", "port-forward", "svc/"+svc, "-n", namespace, ports)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err := cmd.Run()

		if ctx.Err() != nil {
			return
		}
		if err != nil {
			setupLog.Info("port-forward failed, retrying", "service", svc, "namespace", namespace, "error", err.Error())
			select {
			case <-ctx.Done():
				return
			case <-time.After(portForwardRetryDelay):
			}
		}
	}
}

// ensureNamespace creates namespace if it does not exist. An empty namespace is a no-op.
func (i *Installer) ensureNamespace(ctx context.Context, namespace string) error {
	if namespace == "" {
		return nil
	}

	check := exec.CommandContext(ctx, "kubectl", "get", "namespace", namespace)
	if err := check.Run(); err == nil {
		return nil
	}

	if err := i.runKubectl(ctx, "create", "namespace", namespace); err != nil {
		return fmt.Errorf("failed to create namespace %s: %w", namespace, err)
	}
	return nil
}

// runKubectl runs kubectl with args, inheriting stdout and stderr.
func (i *Installer) runKubectl(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubectl %s failed: %w", strings.Join(args, " "), err)
	}
	return nil
}

// kubectlApplyURL applies the manifest at url.
func (i *Installer) kubectlApplyURL(ctx context.Context, url, namespace string, serverSide, forceConflicts bool) error {
	args := []string{"apply"}
	if serverSide {
		args = append(args, "--server-side")
	}
	if forceConflicts {
		args = append(args, "--force-conflicts")
	}
	if namespace != "" {
		args = append(args, "-n", namespace)
	}
	args = append(args, "-f", url)
	return i.runKubectl(ctx, args...)
}

// kubectlApplyManifest pipes manifest to kubectl apply.
func (i *Installer) kubectlApplyManifest(ctx context.Context, manifest, namespace string) error {
	args := []string{"apply", "-f", "-"}
	if namespace != "" {
		args = append(args, "-n", namespace)
	}

	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = strings.NewReader(manifest)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubectl %s failed: %w", strings.Join(args, " "), err)
	}
	return nil
}

// getArgoCDPassword returns the initial Argo CD admin password.
func (i *Installer) getArgoCDPassword(ctx context.Context) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "kubectl", "-n", argoCDNamespace, "get", "secret", "argocd-initial-admin-secret",
		"-o", "go-template={{.data.password | base64decode}}")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to get argocd-initial-admin-secret: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
