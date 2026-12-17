package azuredevops

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// azureDevOpsHTTPStatusCode returns the HTTP status code carried by an Azure DevOps SDK error. It recognizes both
// *azuredevops.WrappedError and azuredevops.WrappedError anywhere in the error chain. It returns (0, false) when the
// error is nil, is not a WrappedError, or carries no status code.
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
	if errors.As(err, &wrappedVal) && wrappedVal.StatusCode != nil {
		return *wrappedVal.StatusCode, true
	}

	return 0, false
}

// isAzureDevOpsNotFound reports whether err is an Azure DevOps SDK error with HTTP status 404.
func isAzureDevOpsNotFound(err error) bool {
	code, ok := azureDevOpsHTTPStatusCode(err)
	return ok && code == http.StatusNotFound
}

// ApplyHTTPAuth applies Azure DevOps authentication to the HTTP request. With workload identity configured on the
// SCM provider it sets a bearer token obtained from Microsoft Entra ID; otherwise it uses HTTP Basic auth with the
// Personal Access Token from the secret.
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
