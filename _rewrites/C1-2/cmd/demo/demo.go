// Package demo implements the `promoter demo` subcommand, which interactively sets up a
// GitOps Promoter demo on a local Kubernetes cluster.
package demo

import (
	"context"
	"fmt"
	"strings"

	"github.com/fatih/color"
	"github.com/google/go-github/v93/github"
	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
	ctrl "sigs.k8s.io/controller-runtime"
)

var setupLog = ctrl.Log.WithName("setup")

const (
	demoNamespace        = "helm-guestbook-ps"
	demoAppName          = "helm-guestbook-ps"
	demoGitHubSecretName = "github-demo-secret"
	defaultRepoName      = "gitops-promoter-examples"
	helmGuestbookDir     = "helm-guestbook"
)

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

// NewDemoCommand returns the `demo` cobra command.
func NewDemoCommand() *cobra.Command {
	var repoName string

	cmd := &cobra.Command{
		Use:          "demo",
		Short:        "Setup a new gitops-promoter demo repository",
		Long:         "This command will guide you through setting up a demo environment for GitOps Promoter.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDemo(cmd, repoName)
		},
	}

	cmd.Flags().StringVar(&repoName, "repo-name", defaultRepoName, "Name of the repository to create")

	return cmd
}

// runDemo performs every demo setup step in order.
func runDemo(cmd *cobra.Command, repoName string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	green := color.New(color.FgGreen)

	installer, err := NewInstaller()
	if err != nil {
		return err
	}

	prompter := NewInteractivePrompter()
	prompter.PrintCLIInformation()

	if err := validateClusterSafety(); err != nil {
		return err
	}

	credentials, err := prompter.GetCredentials()
	if err != nil {
		return fmt.Errorf("failed to prompt for credentials: %w", err)
	}

	httpClient := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: credentials.Token}))
	client, err := github.NewClient(github.WithHTTPClient(httpClient))
	if err != nil {
		return fmt.Errorf("failed to create GitHub client: %w", err)
	}

	user, _, err := client.Users.Get(ctx, "")
	if err != nil {
		return fmt.Errorf("failed to get current user: %w", err)
	}
	username := user.GetLogin()
	_, _ = green.Printf("✓ Authenticated to GitHub as %s\n", username)

	_, _ = green.Println("Setting up the cluster (Argo CD and GitOps Promoter)...")
	if err := installer.SetupCluster(ctx); err != nil {
		return fmt.Errorf("failed to setup cluster: %w", err)
	}
	_, _ = green.Println("✓ Cluster setup complete")

	repo, _, err := client.Repositories.Create(ctx, "", github.CreateRepositoryRequest{
		Name:        repoName,
		Description: github.Ptr("GitOps Promoter demo repository"),
		Private:     github.Ptr(true),
		AutoInit:    github.Ptr(true),
	})
	if err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("failed to create repository: %w", err)
		}
		_, _ = green.Printf("Repository %s/%s already exists, reusing it\n", username, repoName)
		repo, _, err = client.Repositories.Get(ctx, username, repoName)
		if err != nil {
			return fmt.Errorf("failed to get existing repository: %w", err)
		}
	} else {
		_, _ = green.Printf("✓ Created repository %s\n", repo.GetHTMLURL())
	}

	_, _ = green.Println("Uploading promotion manifests...")
	if err := UploadManifests(ctx, client, repo, Replacements{
		RepoName: repoName,
		Username: username,
		AppID:    credentials.AppID,
	}); err != nil {
		return fmt.Errorf("failed to upload manifests: %w", err)
	}
	_, _ = green.Println("✓ Manifests uploaded")

	k8sClient, err := createK8sClient()
	if err != nil {
		return fmt.Errorf("failed to create k8s client: %w", err)
	}

	if err := CreateNamespace(ctx, k8sClient, demoNamespace); err != nil {
		return fmt.Errorf("failed to create namespace: %w", err)
	}

	if err := CreateOrUpdateSecret(ctx, k8sClient, demoNamespace, demoGitHubSecretName,
		map[string]string{"githubAppPrivateKey": credentials.PrivateKey}, map[string]string{}); err != nil {
		return fmt.Errorf("failed to create promotion strategy github app secret: %w", err)
	}
	_, _ = green.Println("✓ Promotion strategy GitHub App secret created")

	if err := CreateRepoSecrets(ctx, k8sClient, credentials, username, repoName); err != nil {
		return err
	}
	_, _ = green.Println("✓ Argo CD repository secrets created")

	if err := installer.ApplyBaseApp(ctx, username, repoName); err != nil {
		return err
	}
	_, _ = green.Println("✓ Argo CD application applied")

	_, _ = green.Println("Copying the helm-guestbook app to the repository...")
	if err := CopyEmbeddedDirToRepo(ctx, client, username, repoName, helmGuestbookDir); err != nil {
		return fmt.Errorf("failed to copy directory: %w", err)
	}

	if err := installer.PatchControllerConfiguration(ctx); err != nil {
		return err
	}
	if err := installer.RefreshApp(ctx, demoAppName); err != nil {
		return err
	}

	_, _ = green.Println("✓ Demo setup complete")
	return installer.PortForward(ctx)
}
