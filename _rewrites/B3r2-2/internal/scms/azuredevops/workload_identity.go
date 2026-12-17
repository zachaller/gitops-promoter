package azuredevops

import (
	"context"
	"fmt"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// azureDevOpsScope is the Microsoft Entra ID scope of the Azure DevOps resource.
const azureDevOpsScope = "499b84ac-1321-427f-aa17-267ca6975798/.default"

var (
	// workloadIdentityCredentials caches credentials per "<tenantID>/<clientID>" so that their internal token
	// caches survive across reconciles.
	workloadIdentityCredentials   = map[string]azcore.TokenCredential{}
	workloadIdentityCredentialsMu sync.Mutex
)

// workloadIdentityTokenFunc is the indirection every workload identity token request goes through. Tests replace it.
var workloadIdentityTokenFunc = getWorkloadIdentityToken

// getWorkloadIdentityToken returns a Microsoft Entra ID access token for Azure DevOps, obtained through Azure
// workload identity.
func getWorkloadIdentityToken(ctx context.Context, wi *v1alpha1.AzureWorkloadIdentity) (string, error) {
	cred, err := workloadIdentityCredential(wi)
	if err != nil {
		return "", fmt.Errorf("failed to create Azure workload identity credential: %w", err)
	}

	token, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{azureDevOpsScope}})
	if err != nil {
		return "", fmt.Errorf("failed to get Azure DevOps access token using workload identity: %w", err)
	}
	return token.Token, nil
}

// workloadIdentityCredential returns the cached workload identity credential for wi, creating it when needed.
func workloadIdentityCredential(wi *v1alpha1.AzureWorkloadIdentity) (azcore.TokenCredential, error) {
	var clientID, tenantID string
	if wi != nil {
		clientID, tenantID = wi.ClientID, wi.TenantID
	}
	key := tenantID + "/" + clientID

	workloadIdentityCredentialsMu.Lock()
	defer workloadIdentityCredentialsMu.Unlock()

	if cred, ok := workloadIdentityCredentials[key]; ok {
		return cred, nil
	}

	cred, err := azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
		ClientID: clientID,
		TenantID: tenantID,
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller
	}
	workloadIdentityCredentials[key] = cred
	return cred, nil
}
