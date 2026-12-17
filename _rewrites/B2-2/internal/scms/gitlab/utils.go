package gitlab

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	gitlab "gitlab.com/gitlab-org/api/client-go"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

const (
	// tokenSecretKey is the key in the secret holding the GitLab access token.
	tokenSecretKey = "token"
	// apiPathSuffix is appended to a custom domain to form the API base URL.
	apiPathSuffix = "/api/v4"
	// privateTokenHeader is the header used to authenticate arbitrary GitLab API requests.
	privateTokenHeader = "Private-Token"
)

// GetClient creates a GitLab client from secret.Data["token"]. When domain is empty, the SDK default
// (https://gitlab.com/api/v4/) is used; otherwise the API is reached at https://<domain>/api/v4.
func GetClient(secret v1.Secret, domain string) (*gitlab.Client, error) {
	token := string(secret.Data[tokenSecretKey])
	if token == "" {
		return nil, fmt.Errorf("secret %q is missing required data key 'token'", secret.Name)
	}

	// Use http.DefaultTransport (read now, not at package init) so the process-wide CA pool applies.
	opts := []gitlab.ClientOptionFunc{
		gitlab.WithHTTPClient(&http.Client{Transport: http.DefaultTransport}),
	}
	if domain != "" {
		opts = append(opts, gitlab.WithBaseURL("https://"+domain+apiPathSuffix))
	}

	client, err := gitlab.NewClient(token, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create GitLab client: %w", err)
	}
	return client, nil
}

// FormatMergeRequestUrl builds the web URL of a merge request from the scheme and host of the client's base URL.
// The namespace may contain subgroups and is used verbatim.
func FormatMergeRequestUrl(client *gitlab.Client, gitlabRepo *v1alpha1.GitLabRepo, prID string) string {
	u := client.BaseURL()
	namespace, name := "", ""
	if gitlabRepo != nil {
		namespace, name = gitlabRepo.Namespace, gitlabRepo.Name
	}
	return fmt.Sprintf("%s://%s/%s/%s/-/merge_requests/%s", u.Scheme, u.Host, namespace, name, prID)
}

// ApplyHTTPAuth authenticates an arbitrary GitLab API request with the token from the secret.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	token := string(secret.Data[tokenSecretKey])
	if token == "" {
		return errors.New("non-empty token required in secret for GitLab SCM auth")
	}
	req.Header.Set(privateTokenHeader, token)
	return nil
}

// logGitLabRateLimitsIfAvailable logs GitLab's rate limit headers when the response carries them.
func logGitLabRateLimitsIfAvailable(logger logr.Logger, scmProvider string, resp *gitlab.Response) {
	if resp == nil || resp.Response == nil {
		return
	}
	limit := resp.Header.Get("Ratelimit-Limit")
	remaining := resp.Header.Get("Ratelimit-Remaining")
	reset := resp.Header.Get("Ratelimit-Reset")
	if limit == "" && remaining == "" && reset == "" {
		return
	}
	logger.V(4).Info("gitlab rate limit",
		"scmProvider", scmProvider,
		"limit", limit,
		"remaining", remaining,
		"reset", reset)
}
