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

const (
	// clientTimeout bounds every request to the Bitbucket DataCenter REST API.
	clientTimeout = 30 * time.Second

	buildStateSuccessful = "SUCCESSFUL"
	buildStateInProgress = "INPROGRESS"
	buildStateFailed     = "FAILED"

	// mergeStrategyNoFastForward always creates a merge commit.
	mergeStrategyNoFastForward = "no-ff"
)

// Client is an HTTP client for the Bitbucket DataCenter/Server REST API.
type Client struct {
	httpClient *http.Client
	baseURL    string // "https://" + domain, no trailing slash
	authHeader string // full Authorization header value
}

// authHeaderFromSecret returns the Authorization header value for the secret: Bearer for a token, else Basic for a
// username and password pair, else "".
func authHeaderFromSecret(secret corev1.Secret) string {
	if token := string(secret.Data["token"]); token != "" {
		return "Bearer " + token
	}
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])
	if username != "" && password != "" {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	}
	return ""
}

// missingCredentialsError is returned when the secret holds neither a token nor a username and password.
func missingCredentialsError(secret corev1.Secret) error {
	return fmt.Errorf("secret %q must contain either 'token' or both 'username' and 'password'", secret.Name)
}

// GetClient creates a Bitbucket DataCenter REST client for the domain, authenticated with the secret.
func GetClient(domain string, secret corev1.Secret) (*Client, error) {
	authHeader := authHeaderFromSecret(secret)
	if authHeader == "" {
		return nil, missingCredentialsError(secret)
	}
	return &Client{
		httpClient: &http.Client{Timeout: clientTimeout},
		baseURL:    "https://" + domain,
		authHeader: authHeader,
	}, nil
}

// do sends one request and returns the status code and the full response body. Non-2xx statuses are not errors.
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
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("failed to read response body: %w", err)
	}
	return resp.StatusCode, respBody, nil
}

// ApplyHTTPAuth applies Bitbucket DataCenter authentication (Bearer token, or Basic username/password) to the request.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	authHeader := authHeaderFromSecret(secret)
	if authHeader == "" {
		return errors.New("token or username/password required in secret for Bitbucket DataCenter SCM auth")
	}
	req.Header.Set("Authorization", authHeader)
	return nil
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

// statusOr500 returns the status code, or 500 when no response was received.
func statusOr500(status int) int {
	if status == 0 {
		return http.StatusInternalServerError
	}
	return status
}

type pullRequestRefProject struct {
	Key string `json:"key"`
}

type pullRequestRefRepository struct {
	Project pullRequestRefProject `json:"project"`
	Slug    string                `json:"slug"`
}

type pullRequestRef struct {
	Repository pullRequestRefRepository `json:"repository"`
	ID         string                   `json:"id"` // "refs/heads/<branch>"
}

type pullRequestPayload struct {
	Version     *int           `json:"version,omitempty"` // nil on create, current version on update
	FromRef     pullRequestRef `json:"fromRef"`
	ToRef       pullRequestRef `json:"toRef"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Reviewers   []any          `json:"reviewers"` // always [] (not null)
	ID          int            `json:"id,omitempty"`
}

type mergeRequest struct {
	StrategyID string `json:"strategyId"`
	Message    string `json:"message,omitempty"`
}

// newPullRequestRef returns the ref of a branch in the given repository.
func newPullRequestRef(branch, projectKey, repoSlug string) pullRequestRef {
	return pullRequestRef{
		ID: "refs/heads/" + branch,
		Repository: pullRequestRefRepository{
			Slug:    repoSlug,
			Project: pullRequestRefProject{Key: projectKey},
		},
	}
}
