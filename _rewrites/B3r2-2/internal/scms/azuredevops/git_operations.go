package azuredevops

import (
	"context"
	"errors"
	"fmt"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// azureDevOpsTokenSecretKey is the Secret data key holding the Personal Access Token.
const azureDevOpsTokenSecretKey = "token"

var (
	_ scms.GitOperationsProvider = GitAuthenticationProvider{}
	_ scms.GitHTTPHeaderProvider = GitAuthenticationProvider{}
)

// GitAuthenticationProvider implements scms.GitOperationsProvider and scms.GitHTTPHeaderProvider for Azure DevOps.
type GitAuthenticationProvider struct {
	scmProvider      v1alpha1.GenericScmProvider
	workloadIdentity *v1alpha1.AzureWorkloadIdentity
	token            string
	authType         AuthType
}

// AuthType represents the authentication method.
type AuthType int

const (
	// AuthTypePAT indicates Personal Access Token authentication
	AuthTypePAT AuthType = iota
	// AuthTypeWorkloadIdentity indicates Azure workload identity authentication
	AuthTypeWorkloadIdentity
)

// NewAzdoGitAuthenticationProvider creates a GitAuthenticationProvider for Azure DevOps. It never fails and does not
// request a token: workload identity tokens are requested lazily.
func NewAzdoGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) (GitAuthenticationProvider, error) {
	if wi := workloadIdentityConfig(scmProvider); wi != nil {
		return GitAuthenticationProvider{
			scmProvider:      scmProvider,
			workloadIdentity: wi,
			authType:         AuthTypeWorkloadIdentity,
		}, nil
	}

	var token string
	if secret != nil {
		token = string(secret.Data[azureDevOpsTokenSecretKey])
	}
	return GitAuthenticationProvider{
		scmProvider: scmProvider,
		token:       token,
		authType:    AuthTypePAT,
	}, nil
}

// workloadIdentityConfig returns the workload identity configuration of the SCM provider, or nil when none is set.
func workloadIdentityConfig(scmProvider v1alpha1.GenericScmProvider) *v1alpha1.AzureWorkloadIdentity {
	if scmProvider == nil {
		return nil
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.AzureDevOps == nil {
		return nil
	}
	return spec.AzureDevOps.WorkloadIdentity
}

// azureDevOpsSpec returns the Azure DevOps configuration of the SCM provider, or nil.
func azureDevOpsSpec(scmProvider v1alpha1.GenericScmProvider) *v1alpha1.ClusterAzureDevOps {
	if scmProvider == nil {
		return nil
	}
	spec := scmProvider.GetSpec()
	if spec == nil {
		return nil
	}
	return spec.AzureDevOps
}

// domainOrDefault returns the configured domain, or dev.azure.com when none is set.
func domainOrDefault(scmProvider v1alpha1.GenericScmProvider) string {
	if spec := azureDevOpsSpec(scmProvider); spec != nil && spec.Domain != "" {
		return spec.Domain
	}
	return azureDevopsDomain
}

// organization returns the configured organization, or "".
func organization(scmProvider v1alpha1.GenericScmProvider) string {
	if spec := azureDevOpsSpec(scmProvider); spec != nil {
		return spec.Organization
	}
	return ""
}

// organizationURL returns https://<domain>/<organization>, defaulting the domain to dev.azure.com.
func organizationURL(scmProvider v1alpha1.GenericScmProvider) string {
	return fmt.Sprintf("https://%s/%s", domainOrDefault(scmProvider), organization(scmProvider))
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of an Azure DevOps repository.
func (azdo GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string {
	var project, name string
	if gitRepository.Spec.AzureDevOps != nil {
		project = gitRepository.Spec.AzureDevOps.Project
		name = gitRepository.Spec.AzureDevOps.Name
	}
	return fmt.Sprintf("https://%s/%s/%s/_git/%s", domainOrDefault(azdo.scmProvider), organization(azdo.scmProvider), project, name)
}

// GetToken returns the token used to authenticate git: a Microsoft Entra ID token with workload identity, or the
// Personal Access Token.
func (azdo GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if azdo.authType == AuthTypeWorkloadIdentity {
		return workloadIdentityTokenFunc(ctx, azdo.workloadIdentity)
	}
	if azdo.token == "" {
		return "", errors.New("azure DevOps Personal Access Token is empty - please check your secret configuration")
	}
	return azdo.token, nil
}

// GetGitHTTPHeader returns a bearer Authorization header scoped to the Azure DevOps domain when workload identity is
// used. With a Personal Access Token no header is returned and git uses basic auth.
func (azdo GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) {
	if azdo.authType != AuthTypeWorkloadIdentity {
		return "", "", nil
	}
	token, err := workloadIdentityTokenFunc(ctx, azdo.workloadIdentity)
	if err != nil {
		return "", "", err
	}
	return "https://" + domainOrDefault(azdo.scmProvider) + "/", "Authorization: Bearer " + token, nil
}

// GetUser returns the user name for git authentication.
func (azdo GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// GetClient returns a connection to the Azure DevOps organization URL of the SCM provider, and the git
// authentication provider that matches it. The org argument is ignored.
func GetClient(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*azuredevops.Connection, *GitAuthenticationProvider, error) {
	orgURL := organizationURL(scmProvider)

	if wi := workloadIdentityConfig(scmProvider); wi != nil {
		conn, provider, err := createWorkloadIdentityConnection(ctx, scmProvider, wi, orgURL)
		if err != nil {
			return nil, nil, err
		}
		return conn, &provider, nil
	}

	conn, provider, err := createPATConnection(scmProvider, secret, orgURL)
	if err != nil {
		return nil, nil, err
	}
	return conn, &provider, nil
}

// createPATConnection creates a connection authenticated with the Personal Access Token from the secret.
func createPATConnection(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, organizationUrl string) (*azuredevops.Connection, GitAuthenticationProvider, error) {
	token := string(secret.Data[azureDevOpsTokenSecretKey])
	if token == "" {
		return nil, GitAuthenticationProvider{}, errors.New("azure DevOps token not found in secret")
	}

	conn := azuredevops.NewPatConnection(organizationUrl, token)
	return conn, GitAuthenticationProvider{
		scmProvider: scmProvider,
		token:       token,
		authType:    AuthTypePAT,
	}, nil
}

// createWorkloadIdentityConnection creates a connection authenticated with a Microsoft Entra ID token obtained
// through Azure workload identity.
func createWorkloadIdentityConnection(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, wi *v1alpha1.AzureWorkloadIdentity, organizationUrl string) (*azuredevops.Connection, GitAuthenticationProvider, error) {
	token, err := workloadIdentityTokenFunc(ctx, wi)
	if err != nil {
		return nil, GitAuthenticationProvider{}, err
	}

	conn := azuredevops.NewAnonymousConnection(organizationUrl)
	conn.AuthorizationString = "Bearer " + token
	return conn, GitAuthenticationProvider{
		scmProvider:      scmProvider,
		workloadIdentity: wi,
		authType:         AuthTypeWorkloadIdentity,
	}, nil
}
