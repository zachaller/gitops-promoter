package scmserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AdminClient is a Go client of the admin HTTP API.
type AdminClient struct {
	http    *http.Client
	baseURL string
}

// NewAdminClient returns a client of the admin API at baseURL.
func NewAdminClient(baseURL string) *AdminClient {
	return &AdminClient{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 30 * time.Second}}
}

// do sends a JSON request and decodes the JSON answer into out (when non-nil and the response has a body).
func (c *AdminClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s %s: read response: %w", method, path, err)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return nil
}

func branchPath(branch string) string {
	parts := strings.Split(branch, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func repoPath(id int64) string { return "/api/repos/" + strconv.FormatInt(id, 10) }

// Info returns the server info.
func (c *AdminClient) Info(ctx context.Context) (ServerInfo, error) {
	var out ServerInfo
	err := c.do(ctx, http.MethodGet, "/api/info", nil, &out)
	return out, err
}

// CAPEM returns the PEM of the CA that signed the serving certificate.
func (c *AdminClient) CAPEM(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/ca.pem", nil)
	if err != nil {
		return nil, fmt.Errorf("get CA: %s", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get CA: %s", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("get CA: %s", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get CA: %s", resp.Status+": "+strings.TrimSpace(string(data)))
	}
	return data, nil
}

// Reset deletes all server state.
func (c *AdminClient) Reset(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/api/reset", nil, nil)
}

// AddCredential registers a credential.
func (c *AdminClient) AddCredential(ctx context.Context, cred Credential) error {
	return c.do(ctx, http.MethodPost, "/api/credentials", cred, nil)
}

// RegisterGitHubApp registers a GitHub App.
func (c *AdminClient) RegisterGitHubApp(ctx context.Context, req RegisterGitHubAppRequest) error {
	return c.do(ctx, http.MethodPost, "/api/github/apps", req, nil)
}

// CreateRepo creates a repository.
func (c *AdminClient) CreateRepo(ctx context.Context, req CreateRepoRequest) (RepoInfo, error) {
	var out RepoInfo
	err := c.do(ctx, http.MethodPost, "/api/repos", req, &out)
	return out, err
}

// Repo returns a repository with its branches.
func (c *AdminClient) Repo(ctx context.Context, id int64) (RepoInfo, error) {
	var out RepoInfo
	err := c.do(ctx, http.MethodGet, repoPath(id), nil, &out)
	return out, err
}

// DeleteRepo deletes a repository.
func (c *AdminClient) DeleteRepo(ctx context.Context, id int64) error {
	return c.do(ctx, http.MethodDelete, repoPath(id), nil, nil)
}

// Commit writes a commit.
func (c *AdminClient) Commit(ctx context.Context, repoID int64, req CommitRequest) (CommitResponse, error) {
	var out CommitResponse
	err := c.do(ctx, http.MethodPost, repoPath(repoID)+"/commits", req, &out)
	return out, err
}

// SetBranch points a branch at a commit.
func (c *AdminClient) SetBranch(ctx context.Context, repoID int64, branch string, req BranchRequest) (CommitResponse, error) {
	var out CommitResponse
	err := c.do(ctx, http.MethodPut, repoPath(repoID)+"/branches/"+branchPath(branch), req, &out)
	return out, err
}

// SetProtection sets the required statuses of a branch.
func (c *AdminClient) SetProtection(ctx context.Context, repoID int64, branch string, req ProtectionRequest) error {
	return c.do(ctx, http.MethodPut, repoPath(repoID)+"/protection/"+branchPath(branch), req, nil)
}

// PullRequests lists pull requests of a repository (0 = all) with the given state ("" = all).
func (c *AdminClient) PullRequests(ctx context.Context, repoID int64, state string) ([]PullRequestInfo, error) {
	q := url.Values{}
	q.Set("repo", strconv.FormatInt(repoID, 10))
	q.Set("state", state)
	var out []PullRequestInfo
	err := c.do(ctx, http.MethodGet, "/api/pulls?"+q.Encode(), nil, &out)
	return out, err
}

// PullRequest returns one pull request.
func (c *AdminClient) PullRequest(ctx context.Context, repoID int64, number int) (PullRequestInfo, error) {
	var out PullRequestInfo
	err := c.do(ctx, http.MethodGet, repoPath(repoID)+"/pulls/"+strconv.Itoa(number), nil, &out)
	return out, err
}

// PullRequestAction applies an out-of-band action to a pull request.
func (c *AdminClient) PullRequestAction(ctx context.Context, repoID int64, number int, action PullRequestAction) (PullRequestInfo, error) {
	var out PullRequestInfo
	err := c.do(ctx, http.MethodPost, repoPath(repoID)+"/pulls/"+strconv.Itoa(number)+"/actions", action, &out)
	return out, err
}

// CommitStatuses lists commit statuses of a repository (0 = all) for sha ("" = all).
func (c *AdminClient) CommitStatuses(ctx context.Context, repoID int64, sha string) ([]CommitStatusInfo, error) {
	q := url.Values{}
	q.Set("repo", strconv.FormatInt(repoID, 10))
	q.Set("sha", sha)
	var out []CommitStatusInfo
	err := c.do(ctx, http.MethodGet, "/api/statuses?"+q.Encode(), nil, &out)
	return out, err
}

// Requests returns the request log.
func (c *AdminClient) Requests(ctx context.Context) ([]RequestRecord, error) {
	var out []RequestRecord
	err := c.do(ctx, http.MethodGet, "/api/requests", nil, &out)
	return out, err
}

// ClearRequests clears the request log.
func (c *AdminClient) ClearRequests(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/api/requests", nil, nil)
}

// Behavior returns the behavior of every provider.
func (c *AdminClient) Behavior(ctx context.Context) (map[Provider]Behavior, error) {
	var out map[Provider]Behavior
	err := c.do(ctx, http.MethodGet, "/api/behavior", nil, &out)
	return out, err
}

// SetBehavior replaces the behavior of provider p.
func (c *AdminClient) SetBehavior(ctx context.Context, p Provider, b Behavior) error {
	return c.do(ctx, http.MethodPut, "/api/behavior/"+url.PathEscape(string(p)), b, nil)
}

// ResetBehavior restores the default behavior of every provider.
func (c *AdminClient) ResetBehavior(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/api/behavior", nil, nil)
}

// AddFault adds a fault rule.
func (c *AdminClient) AddFault(ctx context.Context, rule FaultRule) (FaultRule, error) {
	var out FaultRule
	err := c.do(ctx, http.MethodPost, "/api/faults", rule, &out)
	return out, err
}

// Faults returns the fault rules.
func (c *AdminClient) Faults(ctx context.Context) ([]FaultRule, error) {
	var out []FaultRule
	err := c.do(ctx, http.MethodGet, "/api/faults", nil, &out)
	return out, err
}

// ClearFaults removes every fault rule.
func (c *AdminClient) ClearFaults(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/api/faults", nil, nil)
}

// AddWebhook adds a webhook subscription.
func (c *AdminClient) AddWebhook(ctx context.Context, sub WebhookSubscription) (WebhookSubscription, error) {
	var out WebhookSubscription
	err := c.do(ctx, http.MethodPost, "/api/webhooks", sub, &out)
	return out, err
}

// WebhookDeliveries returns the webhook delivery log.
func (c *AdminClient) WebhookDeliveries(ctx context.Context) ([]WebhookDelivery, error) {
	var out []WebhookDelivery
	err := c.do(ctx, http.MethodGet, "/api/webhooks/deliveries", nil, &out)
	return out, err
}
