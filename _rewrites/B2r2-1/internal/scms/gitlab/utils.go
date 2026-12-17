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

// GetClient creates a GitLab client authenticated with the token stored in secret.Data["token"]. A non-empty
// domain sends API requests to https://<domain>/api/v4; otherwise the SDK default (gitlab.com) is used.
func GetClient(secret v1.Secret, domain string) (*gitlab.Client, error) {
	token := string(secret.Data["token"])
	if token == "" {
		return nil, fmt.Errorf("secret %q is missing required data key 'token'", secret.Name)
	}

	// Use http.DefaultTransport (read now) so that the process-wide CA pool applies to GitLab API calls.
	options := []gitlab.ClientOptionFunc{
		gitlab.WithHTTPClient(&http.Client{Transport: http.DefaultTransport}),
	}
	if domain != "" {
		options = append(options, gitlab.WithBaseURL(fmt.Sprintf("https://%s/api/v4", domain)))
	}

	client, err := gitlab.NewClient(token, options...)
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

// ApplyHTTPAuth sets the GitLab Private-Token header on an arbitrary HTTP request.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	token := string(secret.Data["token"])
	if token == "" {
		return errors.New("non-empty token required in secret for GitLab SCM auth")
	}
	req.Header.Set("Private-Token", token)
	return nil
}

// logGitLabRateLimitsIfAvailable logs the GitLab rate limit headers of a response, when present.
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
	logger.V(4).Info("gitlab rate limits",
		"scmProvider", scmProvider,
		"limit", limit,
		"remaining", remaining,
		"reset", reset)
}

// mergedTargetSHA returns the SHA the target branch points at after the merge request was merged.
func mergedTargetSHA(mr *gitlab.MergeRequest) string {
	if mr == nil {
		return ""
	}
	if mr.MergeCommitSHA != "" {
		return mr.MergeCommitSHA
	}
	return mr.SquashCommitSHA
}
