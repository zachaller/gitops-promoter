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
	// workloadIdentityCredentials caches workload identity credentials per "<tenantID>/<clientID>", so that each
	// credential's internal token cache survives across reconciles.
	workloadIdentityCredentials = map[string]azcore.TokenCredential{}
	// workloadIdentityCredentialsMu guards workloadIdentityCredentials.
	workloadIdentityCredentialsMu sync.Mutex
)

// workloadIdentityTokenFunc obtains a Microsoft Entra ID access token for Azure DevOps using workload identity.
// Every workload identity token request goes through this variable so tests can replace it.
var workloadIdentityTokenFunc = getWorkloadIdentityToken

// getWorkloadIdentityToken returns an Azure DevOps access token obtained with Azure workload identity.
func getWorkloadIdentityToken(ctx context.Context, wi *v1alpha1.AzureWorkloadIdentity) (string, error) {
	cred, err := workloadIdentityCredential(wi)
	if err != nil {
		return "", err
	}

	token, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{azureDevOpsScope}})
	if err != nil {
		return "", fmt.Errorf("failed to get Azure DevOps access token using workload identity: %w", err)
	}
	return token.Token, nil
}

// workloadIdentityCredential returns the cached workload identity credential for the given identity, creating and
// caching it on first use.
func workloadIdentityCredential(wi *v1alpha1.AzureWorkloadIdentity) (azcore.TokenCredential, error) {
	var clientID, tenantID string
	if wi != nil {
		clientID = wi.ClientID
		tenantID = wi.TenantID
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
		return nil, fmt.Errorf("failed to create Azure workload identity credential: %w", err)
	}
	workloadIdentityCredentials[key] = cred
	return cred, nil
}
