package azuredevops

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// azureDevOpsHTTPStatusCode returns the HTTP status code carried by an Azure DevOps SDK error. The SDK returns
// azuredevops.WrappedError both as a pointer and as a value, so both are recognized. It returns (0, false) when
// err carries no status code, including for a nil error.
func azureDevOpsHTTPStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var ptr *azuredevops.WrappedError
	if errors.As(err, &ptr) && ptr != nil && ptr.StatusCode != nil {
		return *ptr.StatusCode, true
	}
	var val azuredevops.WrappedError
	if errors.As(err, &val) && val.StatusCode != nil {
		return *val.StatusCode, true
	}
	return 0, false
}

// isAzureDevOpsNotFound reports whether err is an Azure DevOps API error with HTTP status 404.
func isAzureDevOpsNotFound(err error) bool {
	code, ok := azureDevOpsHTTPStatusCode(err)
	return ok && code == http.StatusNotFound
}

// statusCodeFor returns the status code to record for an SCM call: the one carried by err when available,
// failureCode for any other error, and successCode when err is nil.
func statusCodeFor(err error, successCode, failureCode int) int {
	if err == nil {
		return successCode
	}
	if code, ok := azureDevOpsHTTPStatusCode(err); ok {
		return code
	}
	return failureCode
}

// ApplyHTTPAuth sets the Authorization header Azure DevOps expects on req. With workload identity it sends an
// Entra ID bearer token; otherwise it sends the Personal Access Token from the secret as basic auth.
func ApplyHTTPAuth(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, req *http.Request) error {
	if wi := workloadIdentityConfig(scmProvider); wi != nil {
		token, err := workloadIdentityTokenFunc(ctx, wi)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}

	token := string(secret.Data[azureDevOpsTokenSecretKey])
	if token == "" {
		return errors.New("non-empty token required in secret for Azure DevOps SCM auth")
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(":"+token)))
	return nil
}

// organizationURL returns the Azure DevOps organization URL of the SCM provider.
func organizationURL(scmProvider v1alpha1.GenericScmProvider) string {
	azdo := scmProvider.GetSpec().AzureDevOps
	if azdo == nil {
		return ""
	}
	return fmt.Sprintf("https://%s/%s", domainOf(scmProvider), azdo.Organization)
}

// domainOf returns the Azure DevOps domain of the SCM provider, defaulting to dev.azure.com.
func domainOf(scmProvider v1alpha1.GenericScmProvider) string {
	azdo := scmProvider.GetSpec().AzureDevOps
	if azdo != nil && azdo.Domain != "" {
		return azdo.Domain
	}
	return azureDevopsDomain
}
