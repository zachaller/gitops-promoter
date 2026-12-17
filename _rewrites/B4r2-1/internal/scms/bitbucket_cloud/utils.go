package bitbucket_cloud

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"

	"github.com/ktrysmt/go-bitbucket"
	v1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// BitbucketBaseURL is the base URL for Bitbucket Cloud
const BitbucketBaseURL = "https://bitbucket.org"

// Bitbucket build states.
const (
	buildStateSuccessful = "SUCCESSFUL"
	buildStateInProgress = "INPROGRESS"
	buildStateFailed     = "FAILED"
)

// webBaseURL returns the base URL for web and git links: Bitbucket Cloud itself when no domain is set,
// else https://<domain>.
func webBaseURL(domain string) string {
	if domain == "" {
		return BitbucketBaseURL
	}
	return "https://" + domain
}

// apiBaseURL returns the REST API base URL for a domain override.
func apiBaseURL(domain string) string {
	return "https://" + domain + "/2.0"
}

// domainFromScmProvider returns the Bitbucket Cloud domain override of the SCM provider, or "" when there is none.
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

// createCommitURL returns the web URL of a commit.
func createCommitURL(domain string, repo *v1alpha1.GitRepository, sha string) string {
	owner, name := "", ""
	if repo != nil && repo.Spec.BitbucketCloud != nil {
		owner = repo.Spec.BitbucketCloud.Owner
		name = repo.Spec.BitbucketCloud.Name
	}
	return fmt.Sprintf("%s/%s/%s/commits/%s", webBaseURL(domain), owner, name, sha)
}

// ApplyHTTPAuth applies Bitbucket Cloud bearer authentication to the HTTP request.
func ApplyHTTPAuth(secret v1.Secret, req *http.Request) error {
	token := string(secret.Data["token"])
	if token == "" {
		return errors.New("non-empty token required in secret for Bitbucket Cloud SCM auth")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// GetClient creates a Bitbucket Cloud client authenticated with the secret's OAuth bearer token. A non-empty
// domain sends API calls to https://<domain>/2.0.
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
	// A client without a transport uses http.DefaultTransport as it is at request time.
	client.HttpClient = &http.Client{}
	return client, nil
}

// parseErrorStatusCode returns the HTTP status code carried by a Bitbucket SDK error, defaultStatusCode for a nil
// error, and 500 for any other error.
func parseErrorStatusCode(err error, defaultStatusCode int) int {
	if err == nil {
		return defaultStatusCode
	}
	var unexpectedErr *bitbucket.UnexpectedResponseStatusError
	if errors.As(err, &unexpectedErr) && unexpectedErr != nil && unexpectedErr.StatusCode != 0 {
		return unexpectedErr.StatusCode
	}
	return http.StatusInternalServerError
}

// wrapSDKError wraps an SDK error with a prefix, including the response body when the SDK reports one.
func wrapSDKError(prefix string, err error) error {
	var unexpectedErr *bitbucket.UnexpectedResponseStatusError
	if errors.As(err, &unexpectedErr) && unexpectedErr != nil {
		return fmt.Errorf("%s: %w", prefix, unexpectedErr.ErrorWithBody())
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// phaseToBuildState maps a commit status phase to a Bitbucket build state.
func phaseToBuildState(phase v1alpha1.CommitStatusPhase) string {
	switch phase {
	case v1alpha1.CommitPhaseSuccess:
		return buildStateSuccessful
	case v1alpha1.CommitPhasePending:
		return buildStateInProgress
	default:
		return buildStateFailed
	}
}

// buildStateToPhase maps a Bitbucket build state to a commit status phase.
func buildStateToPhase(buildState string) v1alpha1.CommitStatusPhase {
	switch buildState {
	case buildStateSuccessful:
		return v1alpha1.CommitPhaseSuccess
	case buildStateInProgress:
		return v1alpha1.CommitPhasePending
	default:
		return v1alpha1.CommitPhaseFailure
	}
}

// isFullGitCommitHash reports whether s is a full SHA-1 (40) or SHA-256 (64) lowercase hex commit hash.
func isFullGitCommitHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// mergeCommitHash returns payload["merge_commit"]["hash"], or "" when it is missing or not a string.
func mergeCommitHash(payload any) string {
	m, ok := payload.(map[string]any)
	if !ok {
		return ""
	}
	mergeCommit, ok := m["merge_commit"].(map[string]any)
	if !ok {
		return ""
	}
	hash, ok := mergeCommit["hash"].(string)
	if !ok {
		return ""
	}
	return hash
}
