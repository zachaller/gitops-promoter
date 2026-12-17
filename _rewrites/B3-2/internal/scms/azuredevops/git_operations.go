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

// defaultAzureDevOpsDomain is the domain of Azure DevOps Services.
const defaultAzureDevOpsDomain = azureDevopsDomain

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

// NewAzdoGitAuthenticationProvider creates a GitAuthenticationProvider for Azure DevOps. It never fails and never
// requests a token: workload identity tokens are requested lazily.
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

// azureDevOpsDomain returns the configured Azure DevOps domain, or dev.azure.com when none is set.
func azureDevOpsDomain(scmProvider v1alpha1.GenericScmProvider) string {
	if azdo := azureDevOpsSpec(scmProvider); azdo != nil && azdo.Domain != "" {
		return azdo.Domain
	}
	return defaultAzureDevOpsDomain
}

// azureDevOpsOrganization returns the configured Azure DevOps organization.
func azureDevOpsOrganization(scmProvider v1alpha1.GenericScmProvider) string {
	if azdo := azureDevOpsSpec(scmProvider); azdo != nil {
		return azdo.Organization
	}
	return ""
}

// organizationURL returns https://<domain>/<organization>.
func organizationURL(scmProvider v1alpha1.GenericScmProvider) string {
	return fmt.Sprintf("https://%s/%s", azureDevOpsDomain(scmProvider), azureDevOpsOrganization(scmProvider))
}

// GetGitHttpsRepoUrl constructs the HTTPS clone URL of an Azure DevOps repository.
func (azdo GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string {
	var project, name string
	if gitRepository.Spec.AzureDevOps != nil {
		project = gitRepository.Spec.AzureDevOps.Project
		name = gitRepository.Spec.AzureDevOps.Name
	}
	return fmt.Sprintf("https://%s/%s/%s/_git/%s",
		azureDevOpsDomain(azdo.scmProvider),
		azureDevOpsOrganization(azdo.scmProvider),
		project,
		name,
	)
}

// GetToken returns the token used to authenticate git operations: a workload identity access token, or the
// Personal Access Token from the secret.
func (azdo GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if azdo.authType == AuthTypeWorkloadIdentity {
		return workloadIdentityTokenFunc(ctx, azdo.workloadIdentity)
	}
	if azdo.token == "" {
		return "", errors.New("azure DevOps Personal Access Token is empty - please check your secret configuration")
	}
	return azdo.token, nil
}

// GetGitHTTPHeader returns the HTTP header used to authenticate git over HTTPS. Personal Access Tokens use basic
// auth, so no header is returned for them; workload identity uses a bearer token scoped to the Azure DevOps domain.
func (azdo GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) {
	if azdo.authType != AuthTypeWorkloadIdentity {
		return "", "", nil
	}
	token, err := workloadIdentityTokenFunc(ctx, azdo.workloadIdentity)
	if err != nil {
		return "", "", err
	}
	return "https://" + azureDevOpsDomain(azdo.scmProvider) + "/", "Authorization: Bearer " + token, nil
}

// GetUser returns the user name used for git authentication.
func (azdo GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// GetClient returns an Azure DevOps connection to the organization URL of the SCM provider, along with the
// authentication provider describing how it authenticates. The org argument is ignored.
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

// createWorkloadIdentityConnection creates a connection authenticated with a Microsoft Entra ID bearer token obtained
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
