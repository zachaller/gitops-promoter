package bitbucket_cloud

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/ktrysmt/go-bitbucket"
	corev1 "k8s.io/api/core/v1"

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

// webBaseURL returns the base URL used for web and git links. An empty domain means Bitbucket Cloud itself.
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

// domainFromScmProvider returns the Bitbucket Cloud domain override of the provider, or "" when none is configured.
func domainFromScmProvider(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	if v := reflect.ValueOf(scmProvider); v.Kind() == reflect.Ptr && v.IsNil() {
		return ""
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.BitbucketCloud == nil {
		return ""
	}
	return spec.BitbucketCloud.Domain
}

// createCommitURL builds the web URL of a commit.
func createCommitURL(domain string, repo *v1alpha1.GitRepository, sha string) string {
	owner, name := "", ""
	if repo != nil && repo.Spec.BitbucketCloud != nil {
		owner = repo.Spec.BitbucketCloud.Owner
		name = repo.Spec.BitbucketCloud.Name
	}
	return fmt.Sprintf("%s/%s/%s/commits/%s", webBaseURL(domain), owner, name, sha)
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

// parseErrorStatusCode derives an HTTP status code from an SDK error. The SDK does not return response metadata on
// success, so defaultStatusCode is used when err is nil.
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

// wrapSDKError wraps an SDK error with prefix, including the response body for unexpected status errors.
func wrapSDKError(prefix string, err error) error {
	var unexpectedErr *bitbucket.UnexpectedResponseStatusError
	if errors.As(err, &unexpectedErr) {
		return fmt.Errorf("%s: %w", prefix, unexpectedErr.ErrorWithBody())
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// phaseToBuildState maps a CommitStatus phase to a Bitbucket build state.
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

// buildStateToPhase maps a Bitbucket build state to a CommitStatus phase.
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

// isFullGitCommitHash reports whether s is a full lowercase SHA-1 (40) or SHA-256 (64) hex commit hash.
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

// mergeCommitHash returns payload["merge_commit"]["hash"], or "" when it is missing or of the wrong type.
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
