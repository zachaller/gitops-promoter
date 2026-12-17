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

// Client is an HTTP client for the Bitbucket DataCenter/Server REST API.
type Client struct {
	httpClient *http.Client
	baseURL    string // "https://" + domain, no trailing slash
	authHeader string // full Authorization header value
}

// clientTimeout bounds every request made by Client.
const clientTimeout = 30 * time.Second

// missingCredentialsError is returned when a secret carries neither a token nor a username/password pair.
func missingCredentialsError(secretName string) error {
	return errors.New("secret \"" + secretName + "\" must contain either 'token' or both 'username' and 'password'")
}

// basicAuthHeader returns the HTTP Basic Authorization header value for the credentials.
func basicAuthHeader(username, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}

// GetClient creates a Bitbucket DataCenter client for the domain, authenticated with the secret's token (Bearer) or
// username and password (Basic).
func GetClient(domain string, secret corev1.Secret) (*Client, error) {
	var authHeader string
	token := string(secret.Data["token"])
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])
	switch {
	case token != "":
		authHeader = "Bearer " + token
	case username != "" && password != "":
		authHeader = basicAuthHeader(username, password)
	default:
		return nil, missingCredentialsError(secret.Name)
	}

	return &Client{
		httpClient: &http.Client{Timeout: clientTimeout},
		baseURL:    "https://" + domain,
		authHeader: authHeader,
	}, nil
}

// do sends one request to baseURL+path and returns the status code and the whole response body. Non-2xx statuses
// are not errors.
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

	httpClient := c.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: clientTimeout}
	}
	resp, err := httpClient.Do(req)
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

// ApplyHTTPAuth applies Bitbucket DataCenter authentication to the HTTP request: a Bearer token, or HTTP Basic auth
// with username and password.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	if token := string(secret.Data["token"]); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])
	if username != "" && password != "" {
		req.Header.Set("Authorization", basicAuthHeader(username, password))
		return nil
	}
	return errors.New("token or username/password required in secret for Bitbucket DataCenter SCM auth")
}

// phaseToBuildState maps a CommitStatus phase to a Bitbucket build state.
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

// statusForMetrics returns the status to record for a call: 500 when the request never got a response.
func statusForMetrics(status int) int {
	if status == 0 {
		return http.StatusInternalServerError
	}
	return status
}

// pullRequestRefProject identifies a project by key.
type pullRequestRefProject struct {
	Key string `json:"key"`
}

// pullRequestRefRepository identifies a repository by project and slug.
type pullRequestRefRepository struct {
	Project pullRequestRefProject `json:"project"`
	Slug    string                `json:"slug"`
}

// pullRequestRef is a branch reference in a pull request payload.
type pullRequestRef struct {
	Repository pullRequestRefRepository `json:"repository"`
	ID         string                   `json:"id"` // "refs/heads/<branch>"
}

// pullRequestPayload is the body of pull request create and update requests.
type pullRequestPayload struct {
	Version     *int           `json:"version,omitempty"` // nil on create, current version on update
	FromRef     pullRequestRef `json:"fromRef"`
	ToRef       pullRequestRef `json:"toRef"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Reviewers   []any          `json:"reviewers"` // always [] (not null)
	ID          int            `json:"id,omitempty"`
}

// mergeStrategyNoFastForward is the merge strategy used for every merge.
const mergeStrategyNoFastForward = "no-ff"

// mergeRequest is the body of a pull request merge request.
type mergeRequest struct {
	StrategyID string `json:"strategyId"`
	Message    string `json:"message,omitempty"`
}

// newPullRequestRef builds a branch reference in the given repository.
func newPullRequestRef(branch, projectKey, repoSlug string) pullRequestRef {
	return pullRequestRef{
		ID: "refs/heads/" + branch,
		Repository: pullRequestRefRepository{
			Slug:    repoSlug,
			Project: pullRequestRefProject{Key: projectKey},
		},
	}
}
