package bitbucket_cloud

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/ktrysmt/go-bitbucket"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// BitbucketBaseURL is the base URL for Bitbucket Cloud
const BitbucketBaseURL = "https://bitbucket.org"

// webBaseURL returns the base URL of the Bitbucket web UI (and git remotes) for the given domain override.
// An empty domain means Bitbucket Cloud itself.
func webBaseURL(domain string) string {
	if domain == "" {
		return BitbucketBaseURL
	}
	return "https://" + domain
}

// apiBaseURL returns the REST API 2.0 base URL for the given domain override.
func apiBaseURL(domain string) string {
	return "https://" + domain + "/2.0"
}

// domainFromScmProvider returns the domain override configured on the SCM provider, or "" when none is set.
func domainFromScmProvider(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	if rv := reflect.ValueOf(scmProvider); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return ""
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.BitbucketCloud == nil {
		return ""
	}
	return spec.BitbucketCloud.Domain
}

// createCommitURL returns the web URL of a commit in the repository.
func createCommitURL(domain string, repo *v1alpha1.GitRepository, sha string) string {
	return fmt.Sprintf("%s/%s/%s/commits/%s", webBaseURL(domain), repo.Spec.BitbucketCloud.Owner, repo.Spec.BitbucketCloud.Name, sha)
}

// ApplyHTTPAuth applies Bitbucket Cloud bearer token authentication to the HTTP request.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	token := string(secret.Data["token"])
	if token == "" {
		return errors.New("non-empty token required in secret for Bitbucket Cloud SCM auth")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// GetClient creates a Bitbucket Cloud client authenticated with the token from the secret. A non-empty domain
// sends API calls to https://<domain>/2.0 instead of the Bitbucket Cloud API.
func GetClient(secret v1.Secret, domain string) (*bitbucket.Client, error) {
	token := string(secret.Data["token"])
	if token == "" {
		return nil, fmt.Errorf("secret %q is missing required data key 'token'", secret.Name)
	}

	var (
		client *bitbucket.Client
		err    error
	)
	if domain == "" {
		client, err = bitbucket.NewOAuthbearerToken(token)
	} else {
		client, err = bitbucket.NewOAuthbearerTokenWithBaseUrlStr(token, apiBaseURL(domain))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket client: %w", err)
	}
	return client, nil
}

// parseErrorStatusCode extracts the HTTP status code from an SDK error. A nil error yields defaultStatusCode.
func parseErrorStatusCode(err error, defaultStatusCode int) int {
	if err == nil {
		return defaultStatusCode
	}
	var unexpectedErr *bitbucket.UnexpectedResponseStatusError
	if !errors.As(err, &unexpectedErr) {
		return http.StatusInternalServerError
	}
	msg := unexpectedErr.Error()
	switch {
	case strings.HasPrefix(msg, "400"):
		return http.StatusBadRequest
	case strings.HasPrefix(msg, "401"):
		return http.StatusUnauthorized
	case strings.HasPrefix(msg, "404"):
		return http.StatusNotFound
	case strings.HasPrefix(msg, "409"):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

// sdkError returns the error to wrap for an SDK error: the error with the response body for unexpected statuses.
func sdkError(err error) error {
	var unexpectedErr *bitbucket.UnexpectedResponseStatusError
	if errors.As(err, &unexpectedErr) {
		return unexpectedErr.ErrorWithBody() //nolint:wrapcheck // callers wrap it with context
	}
	return err
}

// phaseToBuildState maps a commit status phase to a Bitbucket build state.
func phaseToBuildState(phase v1alpha1.CommitStatusPhase) string {
	switch phase {
	case v1alpha1.CommitPhaseSuccess:
		return "SUCCESSFUL"
	case v1alpha1.CommitPhasePending:
		return "INPROGRESS"
	default:
		return "FAILED"
	}
}

// buildStateToPhase maps a Bitbucket build state to a commit status phase.
func buildStateToPhase(buildState string) v1alpha1.CommitStatusPhase {
	switch buildState {
	case "SUCCESSFUL":
		return v1alpha1.CommitPhaseSuccess
	case "INPROGRESS":
		return v1alpha1.CommitPhasePending
	default:
		return v1alpha1.CommitPhaseFailure
	}
}

// isFullGitCommitHash reports whether s is a full lowercase hex SHA-1 (40) or SHA-256 (64) commit hash.
func isFullGitCommitHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// mergeCommitHash returns payload["merge_commit"]["hash"], or "" when it is absent or of an unexpected type.
func mergeCommitHash(payload any) string {
	m, ok := payload.(map[string]any)
	if !ok {
		return ""
	}
	mc, ok := m["merge_commit"].(map[string]any)
	if !ok {
		return ""
	}
	hash, ok := mc["hash"].(string)
	if !ok {
		return ""
	}
	return hash
}
