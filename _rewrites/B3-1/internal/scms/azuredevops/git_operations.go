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

var _ scms.GitOperationsProvider = GitAuthenticationProvider{}

var _ scms.GitHTTPHeaderProvider = GitAuthenticationProvider{}

// GitAuthenticationProvider provides git authentication for Azure DevOps, with either a Personal Access Token or
// Azure workload identity.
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

// NewAzdoGitAuthenticationProvider creates a git authentication provider for Azure DevOps. It never fails and
// never requests a token: workload identity tokens are requested lazily.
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

// workloadIdentityConfig returns the workload identity configuration of the SCM provider, or nil when there is none.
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

// azureDevOpsDomain returns the configured Azure DevOps domain, or dev.azure.com when none is set.
func (azdo GitAuthenticationProvider) azureDevOpsDomain() string {
	if azdo.scmProvider != nil {
		if spec := azdo.scmProvider.GetSpec(); spec != nil && spec.AzureDevOps != nil && spec.AzureDevOps.Domain != "" {
			return spec.AzureDevOps.Domain
		}
	}
	return azureDevopsDomain
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of the repository.
func (azdo GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string {
	var organization string
	if azdo.scmProvider != nil {
		if spec := azdo.scmProvider.GetSpec(); spec != nil && spec.AzureDevOps != nil {
			organization = spec.AzureDevOps.Organization
		}
	}
	var project, name string
	if gitRepository.Spec.AzureDevOps != nil {
		project = gitRepository.Spec.AzureDevOps.Project
		name = gitRepository.Spec.AzureDevOps.Name
	}
	return fmt.Sprintf("https://%s/%s/%s/_git/%s", azdo.azureDevOpsDomain(), organization, project, name)
}

// GetToken returns the token used to authenticate git operations.
func (azdo GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if azdo.authType == AuthTypeWorkloadIdentity {
		return workloadIdentityTokenFunc(ctx, azdo.workloadIdentity)
	}
	if azdo.token == "" {
		return "", errors.New("azure DevOps Personal Access Token is empty - please check your secret configuration")
	}
	return azdo.token, nil
}

// GetGitHTTPHeader returns the bearer token header used for git over HTTPS with workload identity. With a Personal
// Access Token no header is used and git authenticates with basic auth.
func (azdo GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) {
	if azdo.authType != AuthTypeWorkloadIdentity {
		return "", "", nil
	}
	token, err := workloadIdentityTokenFunc(ctx, azdo.workloadIdentity)
	if err != nil {
		return "", "", err
	}
	return "https://" + azdo.azureDevOpsDomain() + "/", "Authorization: Bearer " + token, nil
}

// GetUser returns the git user name, which Azure DevOps ignores.
func (azdo GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// GetClient returns a connection to the Azure DevOps organization of the SCM provider and the matching git
// authentication provider. The org argument is ignored; the organization comes from the SCM provider spec.
func GetClient(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*azuredevops.Connection, *GitAuthenticationProvider, error) {
	orgURL := organizationURL(scmProvider)

	if wi := workloadIdentityConfig(scmProvider); wi != nil {
		connection, provider, err := createWorkloadIdentityConnection(ctx, scmProvider, wi, orgURL)
		if err != nil {
			return nil, nil, err
		}
		return connection, &provider, nil
	}

	connection, provider, err := createPATConnection(scmProvider, secret, orgURL)
	if err != nil {
		return nil, nil, err
	}
	return connection, &provider, nil
}

// createPATConnection creates a connection authenticated with the Personal Access Token from the secret.
func createPATConnection(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, organizationUrl string) (*azuredevops.Connection, GitAuthenticationProvider, error) {
	token := string(secret.Data[azureDevOpsTokenSecretKey])
	if token == "" {
		return nil, GitAuthenticationProvider{}, errors.New("azure DevOps token not found in secret")
	}

	connection := azuredevops.NewPatConnection(organizationUrl, token)
	return connection, GitAuthenticationProvider{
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

	connection := azuredevops.NewAnonymousConnection(organizationUrl)
	connection.AuthorizationString = "Bearer " + token
	return connection, GitAuthenticationProvider{
		scmProvider:      scmProvider,
		workloadIdentity: wi,
		authType:         AuthTypeWorkloadIdentity,
	}, nil
}
