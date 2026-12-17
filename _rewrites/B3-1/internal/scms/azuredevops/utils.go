package azuredevops

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// azureDevOpsHTTPStatusCode extracts the HTTP status code from an Azure DevOps SDK error. It recognizes both
// *azuredevops.WrappedError and azuredevops.WrappedError anywhere in the error chain. It returns (0, false) when
// err is nil, is not a WrappedError, or carries no status code.
func azureDevOpsHTTPStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}

	var wrappedPtr *azuredevops.WrappedError
	if errors.As(err, &wrappedPtr) && wrappedPtr != nil {
		if wrappedPtr.StatusCode != nil {
			return *wrappedPtr.StatusCode, true
		}
		return 0, false
	}

	var wrappedVal azuredevops.WrappedError
	if errors.As(err, &wrappedVal) {
		if wrappedVal.StatusCode != nil {
			return *wrappedVal.StatusCode, true
		}
	}

	return 0, false
}

// isAzureDevOpsNotFound reports whether err is an Azure DevOps SDK error with HTTP status 404.
func isAzureDevOpsNotFound(err error) bool {
	code, ok := azureDevOpsHTTPStatusCode(err)
	return ok && code == http.StatusNotFound
}

// statusCodeOrDefault returns the HTTP status code carried by err when available, 500 for any other error and
// success when err is nil. It is used for metrics only.
func statusCodeOrDefault(err error, success int) int {
	if code, ok := azureDevOpsHTTPStatusCode(err); ok {
		return code
	}
	if err != nil {
		return http.StatusInternalServerError
	}
	return success
}

// statusCodeOrInternalError returns 500 when err is non-nil and success otherwise. It is used for metrics only.
func statusCodeOrInternalError(err error, success int) int {
	if err != nil {
		return http.StatusInternalServerError
	}
	return success
}

// organizationURL returns the Azure DevOps organization URL for the SCM provider.
func organizationURL(scmProvider v1alpha1.GenericScmProvider) string {
	spec := scmProvider.GetSpec().AzureDevOps
	if spec == nil {
		return "https://" + azureDevopsDomain
	}
	domain := spec.Domain
	if domain == "" {
		domain = azureDevopsDomain
	}
	return fmt.Sprintf("https://%s/%s", domain, spec.Organization)
}

// ApplyHTTPAuth sets the Authorization header used to call Azure DevOps on req. With workload identity it is a
// Microsoft Entra ID bearer token; otherwise it is basic auth with the Personal Access Token from the secret.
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
	req.Header.Set("Authorization", azuredevops.CreateBasicAuthHeaderValue("", token))
	return nil
}
