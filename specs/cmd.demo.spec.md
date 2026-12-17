---
specmd: 1
id: cmd.demo
title: "`promoter demo` — interactive local demo installer"
package: github.com/argoproj-labs/gitops-promoter/cmd/demo
dir: cmd/demo
implements:
  - cmd/demo/cluster_safety.go
  - cmd/demo/copy_app.go
  - cmd/demo/demo.go
  - cmd/demo/install.go
  - cmd/demo/k8s.go
  - cmd/demo/promoter_crds.go
  - cmd/demo/prompt.go
generated: []
tests: []
depends_on: []
---

## Purpose

The `demo` subcommand of the `promoter` binary ([[cmd]]). It interactively sets up a demo of GitOps Promoter on
a **local** Kubernetes cluster: installs Argo CD (with the hydrator) and GitOps Promoter via `kubectl`, creates a
GitHub repository with the user's personal access token, uploads embedded promotion manifests and a Helm guestbook
app, creates the Kubernetes Secrets the demo needs, and finally port-forwards the Argo CD UI. It has no tests and
talks to real external systems; the non-Go assets in the directory (`app/`, `config/`, `manifests/`,
`helm-guestbook/`, `secrets/`) are **not** part of the rewrite and stay in place — the rewrite embeds them as below.

## API

```go
package demo

import (
	"context"
	"embed"
	"io"

	"github.com/google/go-github/v93/github"
	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
)

var setupLog = ctrl.Log.WithName("setup")

// ---- demo.go ----

// ArgoCDConfig holds ArgoCD configuration.
type ArgoCDConfig struct {
	Upstream string `yaml:"upstream"`
}

// GitOpsPromoterConfig holds GitOps Promoter configuration.
type GitOpsPromoterConfig struct {
	Upstream string `yaml:"upstream"`
}

// Config is the structure of config/config.yaml (currently unused at run time).
type Config struct {
	ArgoCD         ArgoCDConfig         `yaml:"argocd"`
	GitOpsPromoter GitOpsPromoterConfig `yaml:"gitops-promoter"`
}

// NewDemoCommand returns the `demo` cobra command (B1–B2).
func NewDemoCommand() *cobra.Command

// ---- prompt.go ----

// Credentials holds all user-provided authentication info.
type Credentials struct {
	Token          string
	AppID          string
	PrivateKey     string
	PrivateKeyPath string
}

// InteractivePrompter prompts the user for credentials via the terminal.
type InteractivePrompter struct {
	reader io.Reader
	writer io.Writer
}

func NewInteractivePrompter() *InteractivePrompter                        // reader os.Stdin, writer os.Stdout
func (p *InteractivePrompter) GetCredentials() (*Credentials, error)      // B10
func (p *InteractivePrompter) PrintCLIInformation()                       // B11
func (p *InteractivePrompter) prompt(message string) (string, error)      // B12
func (p *InteractivePrompter) promptHidden(message string) (string, error) // B12

// PEMValidator validates PEM private-key files.
type PEMValidator struct{}

func (v *PEMValidator) Validate(path string) error // B13

func printTokenInformation() // B11
func printAppIDInformation() // B11

// ---- cluster_safety.go ----

const allowRemoteEnvVar = "GITOPS_PROMOTER_DEMO_ALLOW_REMOTE"

// localClusterPatterns are case-insensitive substrings identifying a local dev cluster (B20).
var localClusterPatterns = []string{
	"kind-", "minikube", "docker-desktop", "docker-for-desktop", "rancher-desktop",
	"k3d-", "colima", "localhost", "127.0.0.1",
}

type clusterInfo struct {
	context string
	isLocal bool
}

func detectCluster() (*clusterInfo, error)          // B20
func matchesLocalPattern(s string) bool              // B20
func validateClusterSafety() error                   // B21
func handleNonLocalCluster(context string) error     // B21

// ---- install.go ----

// ARGOCDURL is the Argo CD manifest URL template (%s = version).
const ARGOCDURL = "https://raw.githubusercontent.com/argoproj/argo-cd/%s/manifests/install-with-hydrator.yaml"

// PROMOTERURL is the GitOps Promoter release manifest URL template (%s = version): the controller
// plus the dashboard aggregation API with built-in serving certs.
const PROMOTERURL = "https://github.com/argoproj-labs/gitops-promoter/releases/download/%s/install-with-dashboard.yaml"

//go:embed app/app.yaml
var appYAML []byte

//go:embed config/requeue-duration.yaml
var controllerConfigYAML []byte

//go:embed config/argocd_version
var argocd_version string

//go:embed config/promoter_version
var promoter_version string

// Installer handles cluster setup operations.
type Installer struct {
	ArgoCDURL   string
	PromoterURL string
}

func NewInstaller() (*Installer, error)                                            // B30
func (i *Installer) SetupCluster(ctx context.Context) error                        // B31
func (i *Installer) InstallArgoCD(ctx context.Context) error                       // B32
func (i *Installer) InstallGitOpsPromoter(ctx context.Context) error               // B33
func (i *Installer) installCRDsFromURL(ctx context.Context, url string) error      // B34
func (i *Installer) PatchArgoCD(ctx context.Context) error                         // B35
func (i *Installer) PatchControllerConfiguration(ctx context.Context) error        // B36
func (i *Installer) ApplyBaseApp(ctx context.Context, githubUser string, repoName string) error // B37
func (i *Installer) RefreshApp(ctx context.Context, appName string) error          // B38
func (i *Installer) PortForward(ctx context.Context) error                         // B39
func (i *Installer) runPortForwardWithRetry(ctx context.Context, svc, namespace, ports string) // B39
func (i *Installer) ensureNamespace(ctx context.Context, namespace string) error   // B40
func (i *Installer) runKubectl(ctx context.Context, args ...string) error          // B40
func (i *Installer) kubectlApplyURL(ctx context.Context, url, namespace string, serverSide, forceConflicts bool) error // B40
func (i *Installer) kubectlApplyManifest(ctx context.Context, manifest, namespace string) error // B40
func (i *Installer) getArgoCDPassword(ctx context.Context) (string, error)         // B39

// ---- promoter_crds.go ----

//go:embed manifests/*.yaml
var manifestsFS embed.FS

// Replacements holds the placeholder values substituted into the embedded manifests (B50).
type Replacements struct {
	RepoName   string
	Username   string
	AppID      string
	PrivateKey string
}

func UploadManifests(ctx context.Context, client *github.Client, repo *github.Repository, replacements Replacements) error // B50

// ---- copy_app.go ----

//go:embed all:helm-guestbook
var helmGuestbookFS embed.FS

func CopyEmbeddedDirToRepo(ctx context.Context, client *github.Client, destOwner, destRepo, destPath string) error // B51

// ---- k8s.go ----

func CreateRepoSecrets(ctx context.Context, k8sClient kubernetes.Interface, credentials *Credentials, username, repoName string) error // B60
func CreateOrUpdateSecret(ctx context.Context, clientset kubernetes.Interface, namespace, name string, data map[string]string, labels map[string]string) error // B61
func CreateNamespace(ctx context.Context, clientset kubernetes.Interface, namespace string) error // B62
func getKubeConfig() (*rest.Config, error)            // B63
func createK8sClient() (kubernetes.Interface, error)  // B63
```

## Behavior

### Command

- **B1** `NewDemoCommand` returns `Use: "demo"`, `Short: "Setup a new gitops-promoter demo repository"`,
  `Long: "This command will guide you through setting up a demo environment for GitOps Promoter."`,
  `SilenceUsage: true`, and flag `--repo-name` (string, default `gitops-promoter-examples`, help
  `Name of the repository to create`).
- **B2** RunE, in order (each error returned, wrapped as shown):
  1. `NewInstaller()`;
  2. `NewInteractivePrompter()`, `PrintCLIInformation()`, `validateClusterSafety()` (returned as-is);
  3. `GetCredentials()` → `failed to prompt for credentials: %w`;
  4. GitHub client `github.NewClient(github.WithHTTPClient(oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))))`
     → `failed to create GitHub client: %w`; `Users.Get(ctx, "")` → `failed to get current user: %w`; username = login;
  5. `installer.SetupCluster(ctx)` → `failed to setup cluster: %w`;
  6. `Repositories.Create(ctx, "", CreateRepositoryRequest{Name: repoName, Description: "GitOps Promoter demo repository",
     Private: true, AutoInit: true})`; if the error text contains `already exists`, fetch it with
     `Repositories.Get(ctx, username, repoName)` (error → `failed to get existing repository: %w`), else
     `failed to create repository: %w`;
  7. `UploadManifests(ctx, client, repo, Replacements{RepoName, Username, AppID})` → `failed to upload manifests: %w`;
  8. `createK8sClient()` → `failed to create k8s client: %w`; `CreateNamespace(..., "helm-guestbook-ps")` →
     `failed to create namespace: %w`; `CreateOrUpdateSecret(ctx, c, "helm-guestbook-ps", "github-demo-secret",
     {"githubAppPrivateKey": privateKey}, {})` → `failed to create promotion strategy github app secret: %w`;
  9. `CreateRepoSecrets(ctx, c, credentials, username, repoName)` (as-is);
  10. `installer.ApplyBaseApp(ctx, username, repoName)`;
  11. `CopyEmbeddedDirToRepo(ctx, client, username, repoName, "helm-guestbook")` → `failed to copy directory: %w`;
  12. `installer.PatchControllerConfiguration(ctx)`; `installer.RefreshApp(ctx, "helm-guestbook-ps")`;
      `installer.PortForward(ctx)`.
  Progress lines are printed in green with `github.com/fatih/color`.

### Prompting

- **B10** `GetCredentials`: prompt `Press Enter to continue...` (result ignored); `printTokenInformation()`; hidden prompt
  `Enter your GitHub personal access token: ` (error → `failed to read token: %w`); `printAppIDInformation()`; prompt
  `Enter your GitHub application ID: ` (error → `failed to read app ID: %w`), echo `Application ID: <id>\n`; prompt
  `Enter path to your GitHub App private key (.pem): ` (error → `failed to read private key path: %w`); validate with
  `PEMValidator` (error → `invalid private key file: %w`); read the file (error → `failed to read private key: %w`). Return
  `Credentials{Token, AppID, PrivateKey: <file contents>, PrivateKeyPath}`.
- **B11** `PrintCLIInformation` prints (cyan) a banner titled `GitOps Promoter Demo CLI` describing what the CLI will do;
  `printTokenInformation` (yellow) explains the PAT (all repositories, Administration and Contents read/write;
  `https://github.com/settings/tokens`); `printAppIDInformation` (yellow) explains creating a GitHub App with Contents,
  Pull requests and Commit statuses read/write and installing it (`https://github.com/settings/apps/new`).
- **B12** `prompt` writes the message to `writer`, reads one line from `reader`, returns it trimmed (read error →
  `failed to read input: %w`). `promptHidden` uses `survey.AskOne(&survey.Password{Message: message}, &out)` (error →
  `failed to read password: %w`).
- **B13** `PEMValidator.Validate(path)`: read the file (error → `failed to read file: %w`); `pem.Decode`; no block →
  `file does not contain valid PEM data`; block type `RSA PRIVATE KEY` → `x509.ParsePKCS1PrivateKey`, `PRIVATE KEY` →
  `ParsePKCS8PrivateKey`, `EC PRIVATE KEY` → `ParseECPrivateKey`, other → `unexpected PEM type: <type> (expected private key)`;
  parse error → `failed to parse private key: %w`.

### Cluster safety

- **B20** `detectCluster` loads the raw kubeconfig with default loading rules (non-interactive; error →
  `failed to load kubeconfig: %w`); empty current context → `no current context set`. The cluster is local when
  `matchesLocalPattern(currentContext)` or `matchesLocalPattern(server URL of that context's cluster)`.
  `matchesLocalPattern` lower-cases its input and reports whether it contains any of `localClusterPatterns`.
- **B21** `validateClusterSafety`: detection error → `failed to check cluster: %w`; local → print green
  `✓ Local cluster detected: <context>` and return nil; else `handleNonLocalCluster`, which prints a red warning naming the
  context and the env var and returns `refusing to run on non-local cluster` unless `GITOPS_PROMOTER_DEMO_ALLOW_REMOTE` is
  exactly `true` (then prints a yellow override notice and returns nil).

### Installer

- **B30** `NewInstaller` returns `ArgoCDURL = fmt.Sprintf(ARGOCDURL, trim(argocd_version))` and
  `PromoterURL = fmt.Sprintf(PROMOTERURL, trim(promoter_version))` (versions come from the embedded
  `config/argocd_version` and `config/promoter_version` files, whitespace-trimmed); never errors.
- **B31** `SetupCluster`: `InstallArgoCD` (`failed to install ArgoCD: %w`), `InstallGitOpsPromoter`
  (`failed to install GitOps Promoter: %w`), `PatchArgoCD` (`failed to patch ArgoCD: %w`), `PatchControllerConfiguration`
  (`failed to patch controller configuration: %w`).
- **B32** `InstallArgoCD`: `ensureNamespace("argocd")`, then `kubectlApplyURL(ArgoCDURL, "argocd", serverSide=true, forceConflicts=true)`.
- **B33** `InstallGitOpsPromoter`: `ensureNamespace("promoter-system")`; `installCRDsFromURL(PromoterURL)` (error →
  `failed to install CRDs: %w`); `kubectlApplyURL(PromoterURL, "", true, true)`.
- **B34** `installCRDsFromURL`: HTTP GET with ctx via `http.DefaultClient` (request error → `failed to create request: %w`;
  transport error → `failed to download manifest: %w`; non-200 → `failed to download manifest: status <resp.Status>`;
  read error → `failed to read manifest: %w`). Split the body on `"\n---"`, trim each document, keep non-empty documents
  containing `kind: CustomResourceDefinition`; none → `no CRDs found in manifest`. Pipe them joined by `"\n---\n"` to
  `kubectl apply --server-side -f -` (stdout/stderr inherited); failure → `kubectl apply CRDs failed: %w`.
- **B35** `PatchArgoCD`: `kubectl patch deployment argocd-server -n argocd --patch-file cmd/demo/config/argocd-extension.yaml`
  (path relative to the working directory) → `kubectl patch failed: %w`.
- **B36** `PatchControllerConfiguration`: `kubectl patch controllerconfiguration promoter-controller-configuration -n promoter-system
  --type merge --patch <embedded config/requeue-duration.yaml>` → `failed to patch controller configuration: %w`.
- **B37** `ApplyBaseApp`: replace `<GITHUB_ORG_USERNAME>` and `<REPO_NAME>` in the embedded `app/app.yaml` and
  `kubectlApplyManifest(yaml, "argocd")`.
- **B38** `RefreshApp(name)`: `kubectl annotate application <name> -n argocd argocd.argoproj.io/refresh=hard --overwrite` →
  `failed to refresh app <name>: %w`.
- **B39** `PortForward`: print `ArgoCD UI:         https://localhost:8000`, the admin password from `getArgoCDPassword`
  (`kubectl -n argocd get secret argocd-initial-admin-secret -o go-template={{.data.password | base64decode}}`, trimmed;
  failure printed in red, not fatal), start `runPortForwardWithRetry(ctx, "argocd-server", "argocd", "8000:443")` in a
  goroutine, block until SIGINT/SIGTERM, cancel and return nil. The retry loop runs
  `kubectl port-forward svc/<svc> -n <ns> <ports>` until ctx is cancelled, sleeping 2 s after a failure.
- **B40** Helpers: `ensureNamespace("")` → nil; otherwise `kubectl get namespace <ns>` succeeding means it exists, else
  `kubectl create namespace <ns>` (error → `failed to create namespace <ns>: %w`). `runKubectl` runs `kubectl <args>` with
  inherited stdout/stderr (error → `kubectl <args> failed: %w`). `kubectlApplyURL` builds
  `apply [--server-side] [--force-conflicts] [-n <ns>] -f <url>`. `kubectlApplyManifest` pipes the manifest to
  `kubectl apply -f - [-n <ns>]`.

### GitHub content

- **B50** `UploadManifests`: owner = `repo.GetOwner().GetLogin()`, name = `repo.GetName()`. For every file (not directory)
  in embedded `manifests/` (directory order), replace placeholders `<REPO_NAME>`, `<GITHUB_ORG_USERNAME>`, `<your-app-id>`,
  `<your-private-key>` with the Replacements fields, target path `helm-guestbook-promotion/<filename>`. If
  `GetContents` finds an existing file, `UpdateFile` with its SHA, else `CreateFile`; commit message `Add <filename>` in both
  cases. Errors → `failed to read manifests directory: %w`, `failed to read <file>: %w`, `failed to update <path>: %w`,
  `failed to create <path>: %w`.
  - **B50.1** In B50 and B51 the `GetContents` result is used only to decide update vs create: its error and
    response are discarded, so any lookup failure (404, auth, network) falls through to `CreateFile`.
- **B51** `CopyEmbeddedDirToRepo(ctx, client, owner, repo, destPath)`: walk embedded `helm-guestbook` (including dotfiles —
  `all:` embed), for every file compute `destPath + "/" + <path without "helm-guestbook/" prefix>`; update (message
  `Update <dest>`, with SHA) when it exists, else create (message `Add <dest>`); print `✓ <dest>`. Any error →
  `failed to walk embedded directory: %w` wrapping the per-file error.

### Kubernetes

- **B60** `CreateRepoSecrets` with `repoURL = https://github.com/<username>/<repoName>` creates/updates in namespace
  `argocd`: `repo-write-promoter` labelled `argocd.argoproj.io/secret-type: repository-write` with data
  `githubAppPrivateKey`, `githubAppID`, `type: git`, `url`; and `repo-read-promoter` labelled
  `argocd.argoproj.io/secret-type: repository` with `password` (the PAT), `username`, `type: git`, `url`. Errors →
  `failed to create repo write secret: %w` / `failed to create repo read secret: %w`.
- **B61** `CreateOrUpdateSecret` builds an `Opaque` Secret with `StringData = data` and the labels; if Get fails, Create
  (`failed to create secret: %w`); otherwise Update with the existing ResourceVersion (`failed to update secret: %w`).
- **B62** `CreateNamespace` creates the namespace; AlreadyExists → nil; other errors → `failed to create namespace <ns>: %w`.
- **B63** `getKubeConfig`: in-cluster config if available; else `$KUBECONFIG` or `~/.kube/config` via
  `clientcmd.BuildConfigFromFlags` (error → `failed to build config: %w`). `createK8sClient` wraps errors as
  `failed to get kube config: %w` / `failed to create clientset: %w`.

## Side Effects

- **X1** Runs `kubectl` subprocesses, creates a GitHub repository and files, creates Kubernetes namespaces and Secrets,
  downloads release manifests over HTTPS, and blocks on port-forwarding until interrupted.

## Freedom

- Colors, banner wording and log lines (beyond the prompts in B10).
- Order of placeholder replacement; internal helper names other than those listed.

## Notes

- `config/config.yaml` and the `Config` types are vestigial (URLs are now derived from the version files).
- Original behaviour: B2 step 7 never sets `Replacements.PrivateKey`, so `<your-private-key>` in the uploaded
  manifests is replaced by `""` (the key reaches the cluster only through the step 8 Secret and `CreateRepoSecrets`).
- Original behaviour: `PatchControllerConfiguration` runs twice, once inside `SetupCluster` (step 5) and again in step 12.
- `CreateOrUpdateSecret` logs with printf-style arguments through logr (a known quirk; harmless).
