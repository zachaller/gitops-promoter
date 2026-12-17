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

// GetClient creates a GitLab client authenticated with the token stored in secret.Data["token"].
// When domain is empty the SDK default (gitlab.com) is used.
func GetClient(secret v1.Secret, domain string) (*gitlab.Client, error) {
	token := string(secret.Data["token"])
	if token == "" {
		return nil, fmt.Errorf("secret %q is missing required data key 'token'", secret.Name)
	}

	// http.DefaultTransport is read at call time so the process-wide CA pool applies.
	opts := []gitlab.ClientOptionFunc{
		gitlab.WithHTTPClient(&http.Client{Transport: http.DefaultTransport}),
	}
	if domain != "" {
		opts = append(opts, gitlab.WithBaseURL(fmt.Sprintf("https://%s/api/v4", domain)))
	}

	client, err := gitlab.NewClient(token, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create GitLab client: %w", err)
	}
	return client, nil
}

// FormatMergeRequestUrl builds the web URL of a merge request from the client's base URL.
func FormatMergeRequestUrl(client *gitlab.Client, gitlabRepo *v1alpha1.GitLabRepo, prID string) string {
	u := client.BaseURL()
	return fmt.Sprintf("%s://%s/%s/%s/-/merge_requests/%s", u.Scheme, u.Host, gitlabRepo.Namespace, gitlabRepo.Name, prID)
}

// ApplyHTTPAuth sets the Private-Token header on req from the token in secret.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	token := string(secret.Data["token"])
	if token == "" {
		return errors.New("non-empty token required in secret for GitLab SCM auth")
	}
	req.Header.Set("Private-Token", token)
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
	logger.V(4).Info("GitLab rate limits",
		"scmProvider", scmProvider,
		"limit", limit,
		"remaining", remaining,
		"reset", reset)
}
