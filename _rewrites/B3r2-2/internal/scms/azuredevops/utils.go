package azuredevops

import (
	"context"
	"errors"
	"net/http"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// azureDevOpsHTTPStatusCode returns the HTTP status code carried by an Azure DevOps SDK error. It recognizes
// azuredevops.WrappedError both as a pointer and as a value. It returns (0, false) when err is nil or carries no
// status code.
func azureDevOpsHTTPStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var wrappedPtr *azuredevops.WrappedError
	if errors.As(err, &wrappedPtr) && wrappedPtr != nil && wrappedPtr.StatusCode != nil {
		return *wrappedPtr.StatusCode, true
	}
	var wrapped azuredevops.WrappedError
	if errors.As(err, &wrapped) && wrapped.StatusCode != nil {
		return *wrapped.StatusCode, true
	}
	return 0, false
}

// isAzureDevOpsNotFound reports whether err is an Azure DevOps SDK error with HTTP status 404.
func isAzureDevOpsNotFound(err error) bool {
	code, ok := azureDevOpsHTTPStatusCode(err)
	return ok && code == http.StatusNotFound
}

// statusCodeFor returns the status code to record for a call: the code carried by err when available, 500 for
// any other error and successCode otherwise.
func statusCodeFor(err error, successCode int) int {
	if err == nil {
		return successCode
	}
	if code, ok := azureDevOpsHTTPStatusCode(err); ok {
		return code
	}
	return http.StatusInternalServerError
}

// ApplyHTTPAuth sets the Authorization header of req for an Azure DevOps SCM provider. With workload identity it
// sends a Microsoft Entra ID bearer token; otherwise it sends the Personal Access Token from the secret with basic
// auth.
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

// derefString returns *s, or "" when s is nil.
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
