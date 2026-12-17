package bitbucket_datacenter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// clientTimeout bounds every request sent to Bitbucket DataCenter.
const clientTimeout = 30 * time.Second

// Client is an HTTP client for the Bitbucket DataCenter/Server REST API.
type Client struct {
	httpClient *http.Client
	baseURL    string // "https://" + domain, no trailing slash
	authHeader string // full Authorization header value
}

// authHeaderFromSecret returns the Authorization header value for the secret: Bearer for a token, Basic for a
// username and password. ok is false when the secret holds neither.
func authHeaderFromSecret(secret corev1.Secret) (string, bool) {
	if token := string(secret.Data["token"]); token != "" {
		return "Bearer " + token, true
	}
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])
	if username != "" && password != "" {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password)), true
	}
	return "", false
}

// missingCredentialsError is returned when a secret has neither a token nor a username and password.
func missingCredentialsError(secret corev1.Secret) error {
	return fmt.Errorf("secret %q must contain either 'token' or both 'username' and 'password'", secret.Name)
}

// GetClient creates a Bitbucket DataCenter REST client for the domain, authenticated with the secret.
func GetClient(domain string, secret corev1.Secret) (*Client, error) {
	authHeader, ok := authHeaderFromSecret(secret)
	if !ok {
		return nil, missingCredentialsError(secret)
	}
	return &Client{
		httpClient: &http.Client{Timeout: clientTimeout},
		baseURL:    "https://" + domain,
		authHeader: authHeader,
	}, nil
}

// do sends one request to baseURL+path and returns the status code and the whole response body. Non-2xx statuses
// are not errors: callers check the status code themselves.
func (c *Client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", c.authHeader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("failed to read response body: %w", err)
	}
	return resp.StatusCode, data, nil
}

// ApplyHTTPAuth applies Bitbucket DataCenter authentication to the HTTP request: Bearer for a token, otherwise
// HTTP Basic auth with the username and password.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	authHeader, ok := authHeaderFromSecret(secret)
	if !ok {
		return errors.New("token or username/password required in secret for Bitbucket DataCenter SCM auth")
	}
	req.Header.Set("Authorization", authHeader)
	return nil
}

// metricStatus returns the status code to record for a call: 500 when no response was received.
func metricStatus(status int) int {
	if status == 0 {
		return http.StatusInternalServerError
	}
	return status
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

// pullRequestRefProject identifies the project of a pull request ref's repository.
type pullRequestRefProject struct {
	Key string `json:"key"`
}

// pullRequestRefRepository identifies the repository of a pull request ref.
type pullRequestRefRepository struct {
	Project pullRequestRefProject `json:"project"`
	Slug    string                `json:"slug"`
}

// pullRequestRef is the source or target ref of a pull request.
type pullRequestRef struct {
	Repository pullRequestRefRepository `json:"repository"`
	ID         string                   `json:"id"` // "refs/heads/<branch>"
}

// pullRequestPayload is the request body to create or update a pull request.
type pullRequestPayload struct {
	Version     *int           `json:"version,omitempty"` // nil on create, current version on update
	FromRef     pullRequestRef `json:"fromRef"`
	ToRef       pullRequestRef `json:"toRef"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Reviewers   []any          `json:"reviewers"` // always [] (not null)
	ID          int            `json:"id,omitempty"`
}

// mergeStrategyNoFastForward is the merge strategy used for merges: always create a merge commit.
const mergeStrategyNoFastForward = "no-ff"

// mergeRequest is the request body of a merge.
type mergeRequest struct {
	StrategyID string `json:"strategyId"`
	Message    string `json:"message,omitempty"`
}

// newPullRequestRef returns the ref of branch in the repository projectKey/repoSlug.
func newPullRequestRef(branch, projectKey, repoSlug string) pullRequestRef {
	return pullRequestRef{
		ID: "refs/heads/" + branch,
		Repository: pullRequestRefRepository{
			Slug:    repoSlug,
			Project: pullRequestRefProject{Key: projectKey},
		},
	}
}
