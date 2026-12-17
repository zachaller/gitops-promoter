---
specmd: 1
id: test.scmserver
title: Multi-provider fake SCM server (REST APIs, git smart HTTP, webhooks, admin API, fault injection)
package: github.com/argoproj-labs/gitops-promoter/test/scmserver
dir: test/scmserver
implements:
  - test/scmserver/admin.go
  - test/scmserver/admin_client.go
  - test/scmserver/auth.go
  - test/scmserver/azuredevops.go
  - test/scmserver/behavior.go
  - test/scmserver/bitbucket.go
  - test/scmserver/bitbucketdatacenter.go
  - test/scmserver/config.go
  - test/scmserver/doc.go
  - test/scmserver/faults.go
  - test/scmserver/git.go
  - test/scmserver/gitea.go
  - test/scmserver/github.go
  - test/scmserver/gitlab.go
  - test/scmserver/merge.go
  - test/scmserver/paginate.go
  - test/scmserver/reqlog.go
  - test/scmserver/respond.go
  - test/scmserver/server.go
  - test/scmserver/store.go
  - test/scmserver/tls.go
  - test/scmserver/types.go
  - test/scmserver/webhook.go
generated: []
tests:
  - test/scmserver/admin_test.go
  - test/scmserver/contract_test.go
  - test/scmserver/harness_test.go
  - test/scmserver/quirks_test.go
  - test/scmserver/scmserver_suite_test.go
test_cmd: go test ./test/scmserver/ -timeout 20m
depends_on:
  - internal.scms
  - internal.scms.github
  - internal.scms.gitlab
  - internal.scms.gitea
  - internal.scms.forgejo
  - internal.scms.azuredevops
  - internal.scms.bitbucket_cloud
  - internal.scms.bitbucket_datacenter
  - internal.gitauth
  - internal.webhookreceiver
  - internal.utils
  - internal.settings
  - api.v1alpha1
---

## Purpose

`scmserver` is an in-process (or standalone, see [[test.scmserver.cmd]]) fake SCM that impersonates seven
providers at once — GitHub (incl. GitHub Apps), GitLab, Azure DevOps, Bitbucket Cloud, Gitea, Forgejo and
Bitbucket Data Center — closely enough that the promoter's **real** provider implementations
(`internal/scms/*`, built on go-github, the GitLab client, the Azure DevOps SDK, go-bitbucket, the Gitea and
Forgejo SDKs and the custom Bitbucket DC client) and plain `git` work against it unchanged. It hosts real bare
git repositories over smart HTTP, merges pull requests with real git merges, sends provider-shaped webhooks,
and exposes a plain-HTTP admin API (plus a Go `AdminClient`) to seed state, inspect it, change pull requests
"out of band" (as a person in the provider UI would), tune timing quirks and inject faults. It is used by the
controller tests (`internal/controller/*_test.go`), the e2e suite ([[test.e2e]]) and its own tests.

The package MUST NOT import any other package of this module (the `test/scmserver/Dockerfile` copies only
`test/scmserver`, `go.mod` and `go.sum`). Allowed third-party imports: `github.com/google/uuid`,
`sigs.k8s.io/yaml` (plus the standard library). Tests (package `scmserver_test`) may import anything.

**How to read this spec.** The tests drive the server mostly *through the promoter's real provider code and the
provider SDKs*, which the rewriter can read (`internal/scms/<provider>/`). Where this spec does not list every
JSON field of a response, the response MUST contain every field those clients read, with the real provider's
names and types (B-JSON). Fields and status codes listed here are normative.

## Concepts

- **Provider listener**: one HTTPS listener per provider (TLS ≥ 1.2, shared serving certificate). Each serves
  that provider's REST API under its real path prefix, git smart HTTP for that provider's repositories, and a
  provider-native 404 for anything else.
- **Admin API**: one plain-HTTP listener; JSON in/out.
- **Repository** (`repo`): a bare git repository on disk plus metadata (global int64 ID, provider, owner,
  optional Azure project, name, default branch, creation time, UUIDs, labels, statuses, protection, pull requests,
  `archived` flag, and for GitHub forks a `parent` repository).
- **Fork network** (GitHub only): a repository created with `ForkOf` has that repository as parent; following
  parents leads to the network **root** (the repository that is not a fork). A repository's **depth** is the
  number of parents above it (root = 0).
- **Archived**: an admin-set flag (B-ARCH) that makes the repository refuse the writes its provider refuses.
- **fullName**: `owner/name`; for Azure DevOps `org/project/name`. GitLab owners may contain `/` (subgroups),
  so a GitLab fullName can be `group/subgroup/name`.
- **Pull request** (`pullRequest`): server state for a PR/MR. States: `open`, `closed`, `merged`. Has a global
  ID, a per-repo number (Azure: per organization), title, body, source and target branch, author, head SHA, base
  SHA, labels, `version` (Bitbucket DC optimistic locking), conflicts flag, `mergeableAt` (mergeability is
  *known* once now ≥ mergeableAt), preview merge SHA, iterations (Azure), PR statuses (Azure), completion
  queue (Azure), async-merge task (Bitbucket Cloud), `hiddenUntil` (list lag / admin hide), timestamps.
- **Commit status**: one record per status/build/check-run with a global ID, repo, SHA, context (GitHub
  context/check name, GitLab name, Azure `context.name` (genre stored separately), Bitbucket key, Gitea context), state in the
  provider's own vocabulary, description, target URL, and for GitHub check runs `status`/`conclusion`.
- **Principal**: the authenticated caller: name (shown as author/pusher), rate-limit key, optional GitHub
  installation ID / App ID.
- **Behavior**: per-provider timing and limit knobs (`Behavior`).
- **Zero SHA**: `0000000000000000000000000000000000000000`.

## API

```go
package scmserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"time"
)

// ---- providers (types.go) ----

// Provider identifies an SCM provider impersonated by the server.
type Provider string

const (
	GitHub              Provider = "github"
	GitLab              Provider = "gitlab"
	AzureDevOps         Provider = "azuredevops"
	BitbucketCloud      Provider = "bitbucket"
	Gitea               Provider = "gitea"
	Forgejo             Provider = "forgejo"
	BitbucketDataCenter Provider = "bitbucketdatacenter"
)

// AllProviders lists every provider in this exact, stable order.
var AllProviders = []Provider{GitHub, GitLab, AzureDevOps, BitbucketCloud, Gitea, Forgejo, BitbucketDataCenter}

func (p Provider) Valid() bool   // p is one of AllProviders
func (p Provider) String() string // string(p)

// Duration is a time.Duration that marshals to/from JSON as a Go duration string (B-DUR).
type Duration struct{ time.Duration }

func D(d time.Duration) Duration
func (d Duration) MarshalJSON() ([]byte, error)
func (d *Duration) UnmarshalJSON(b []byte) error

// ---- server (server.go) ----

type Options struct {
	Logger      *slog.Logger        // default: discards everything
	Listen      map[Provider]string // provider -> listen address; missing => "127.0.0.1:0"
	AdminListen string              // default "127.0.0.1:0"
	DataDir     string              // default: new temp dir "scmserver-*", removed by Shutdown
	PublicHost  string              // default "localhost"; host used in URLs generated outside a request
	CertPEM     []byte              // serving cert; when empty a CA + serving cert are generated
	KeyPEM      []byte
	CAPEM       []byte              // CA served at /ca.pem
}

// Server is a test SCM server impersonating every supported provider. Unexported fields only.
type Server struct{ /* unexported */ }

func New(ctx context.Context, opts Options) (*Server, error)
func (s *Server) CAPEM() []byte
func (s *Server) Start(ctx context.Context) error
func (s *Server) Shutdown(ctx context.Context) error
func (s *Server) Addr(p Provider) string   // bound host:port of p's listener
func (s *Server) Domain(p Provider) string // "localhost:<port>"
func (s *Server) AdminURL() string         // "http://<admin addr>", "" before Start

// ---- configuration and direct state access (config.go) ----

// Config preloads server state. Read from YAML or JSON.
type Config struct {
	Behavior    map[Provider]map[string]any `json:"behavior,omitempty"`
	Credentials []Credential                `json:"credentials,omitempty"`
	GitHubApps  []RegisterGitHubAppRequest  `json:"githubApps,omitempty"`
	Repos       []CreateRepoRequest         `json:"repos,omitempty"`
	Webhooks    []WebhookSubscription       `json:"webhooks,omitempty"`
}

func LoadConfig(path string) (Config, error)
func (s *Server) ApplyConfig(ctx context.Context, cfg Config) error
func (s *Server) AddCredential(c Credential) error
func (s *Server) RegisterGitHubApp(req RegisterGitHubAppRequest) error
func (s *Server) AddWebhook(sub WebhookSubscription) WebhookSubscription
func (s *Server) SetBehavior(p Provider, b Behavior)
func (s *Server) Behavior(p Provider) Behavior
func (s *Server) AddFault(rule FaultRule) (FaultRule, error)
func (s *Server) ClearFaults()
func (s *Server) Requests() []RequestRecord
func (s *Server) WebhookDeliveries() []WebhookDelivery

// ---- auth (auth.go) ----

type Credential struct {
	Provider Provider `json:"provider"`
	Token    string   `json:"token,omitempty"`    // personal access token
	Username string   `json:"username,omitempty"` // basic auth user (with Password)
	Password string   `json:"password,omitempty"`
}

// TokenUser is the user name the server associates with any access token of p: string(p)+"-user".
func TokenUser(p Provider) string

type RegisterGitHubAppRequest struct {
	PublicKeyPEM  string               `json:"publicKeyPEM"` // RSA key: PKCS#1/PKCS#8 private or PKCS#1/PKIX public
	ClientID      string               `json:"clientID,omitempty"`
	Installations []GitHubInstallation `json:"installations"`
	AppID         int64                `json:"appID"`
}

type GitHubInstallation struct {
	Account string `json:"account"` // org/user login the installation can access
	ID      int64  `json:"id"`
}

// ---- behavior (behavior.go) ----

type Behavior struct {
	Latency                      Duration `json:"latency"`           // added to every provider request
	LatencyJitter                Duration `json:"latencyJitter"`     // random extra in [0, jitter)
	ListLag                      Duration `json:"listLag"`           // new PRs hidden from list endpoints this long
	MergeabilityDelay            Duration `json:"mergeabilityDelay"` // mergeability unknown this long after head/base change
	CompletionDelay              Duration `json:"completionDelay"`   // Azure: queued completion lands after this
	AzureAsyncCompletionFailures bool     `json:"azureAsyncCompletionFailures"`
	AsyncMergeDelay              Duration `json:"asyncMergeDelay"` // Bitbucket Cloud: >0 => merges answer 202 and land later
	TokenTTL                     Duration `json:"tokenTTL"`        // GitHub installation token lifetime
	RateLimitWindow              Duration `json:"rateLimitWindow"`
	WebhookDelay                 Duration `json:"webhookDelay"`
	WebhookDropRate              float64  `json:"webhookDropRate"` // 0..1
	RateLimit                    int      `json:"rateLimit"`       // requests per window per principal; 0 = unlimited
}

func DefaultBehavior(p Provider) Behavior

// ---- faults (faults.go) ----

// NoFaultHeader exempts a request from every fault rule.
const NoFaultHeader = "X-Scmserver-No-Fault"

type FaultRule struct {
	pathRe      *regexp.Regexp    // compiled Path (unexported)
	Headers     map[string]string `json:"headers,omitempty"`
	Provider    Provider          `json:"provider,omitempty"` // empty = any
	Method      string            `json:"method,omitempty"`   // empty = any
	Path        string            `json:"path,omitempty"`     // regexp matched (unanchored) against URL path
	Body        string            `json:"body,omitempty"`
	Message     string            `json:"message,omitempty"`
	Delay       Duration          `json:"delay"`
	ID          int64             `json:"id"`
	Status      int               `json:"status,omitempty"`
	Times       int               `json:"times,omitempty"` // 0 = unlimited
	Hits        int               `json:"hits"`
	Probability float64           `json:"probability,omitempty"` // 0 = always
	Drop        bool              `json:"drop,omitempty"`
}

// ---- request log (reqlog.go) ----

type RequestRecord struct {
	Time       time.Time `json:"time"`
	Provider   Provider  `json:"provider"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Query      string    `json:"query,omitempty"`
	Principal  string    `json:"principal,omitempty"`
	Duration   Duration  `json:"duration"`
	StatusCode int       `json:"statusCode"`
	Fault      bool      `json:"fault,omitempty"`
	Git        bool      `json:"git,omitempty"`
}

// ---- admin types and methods (admin.go) ----

type ProviderInfo struct {
	Address string `json:"address"` // Addr(p)
	Domain  string `json:"domain"`  // Domain(p)
	BaseURL string `json:"baseURL"` // "https://<PublicHost>:<port>"
}

type ServerInfo struct {
	Providers map[Provider]ProviderInfo `json:"providers"`
	DataDir   string                    `json:"dataDir"`
}

type CreateRepoRequest struct {
	Provider      Provider `json:"provider"`
	Owner         string   `json:"owner"`   // GitHub/Gitea/Forgejo owner, GitLab namespace, Azure org, Bitbucket workspace, Bitbucket DC project key
	Project       string   `json:"project,omitempty"` // Azure DevOps project (required there)
	Name          string   `json:"name"`
	DefaultBranch string   `json:"defaultBranch,omitempty"` // default "main" (forks: the parent's default branch)
	Init          bool     `json:"init,omitempty"`          // create an initial commit on the default branch; not with ForkOf
	ForkOf        int64    `json:"forkOf,omitempty"`        // ID of the GitHub repository to fork (B11a)
}

type RepoInfo struct {
	CreatedAt     time.Time         `json:"createdAt"`
	Branches      map[string]string `json:"branches,omitempty"` // short branch name -> SHA
	Provider      Provider          `json:"provider"`
	Owner         string            `json:"owner"`
	Project       string            `json:"project,omitempty"`
	Name          string            `json:"name"`
	FullName      string            `json:"fullName"`
	DefaultBranch string            `json:"defaultBranch"`
	CloneURL      string            `json:"cloneURL"`
	UUID          string            `json:"uuid,omitempty"`
	ProjectUUID   string            `json:"projectUUID,omitempty"`
	ID            int64             `json:"id"`
	ForkOf        int64             `json:"forkOf,omitempty"`   // parent repository ID, 0 when not a fork
	Archived      bool              `json:"archived,omitempty"` // B-ARCH
}

type CommitRequest struct {
	Files       map[string]string `json:"files,omitempty"` // path -> content to write
	Notes       map[string]string `json:"notes,omitempty"` // notes ref -> note text for the new commit
	Branch      string            `json:"branch"`
	Parent      string            `json:"parent,omitempty"` // any revision; default: branch head, else default-branch head
	Message     string            `json:"message,omitempty"`
	AuthorName  string            `json:"authorName,omitempty"`
	AuthorEmail string            `json:"authorEmail,omitempty"`
	Delete      []string          `json:"delete,omitempty"` // paths to remove
	Orphan      bool              `json:"orphan,omitempty"` // no parent, empty starting tree
	Force       bool              `json:"force,omitempty"`  // allow a non-fast-forward branch move
}

type CommitResponse struct {
	SHA    string `json:"sha"`
	Before string `json:"before"` // previous branch SHA, zero SHA when the branch is new
}

type BranchRequest struct {
	SHA   string `json:"sha"`
	Force bool   `json:"force,omitempty"`
}

type PullRequestInfo struct {
	CreatedAt             time.Time               `json:"createdAt"`
	UpdatedAt             time.Time               `json:"updatedAt"`
	ClosedAt              *time.Time              `json:"closedAt,omitempty"`
	MergedAt              *time.Time              `json:"mergedAt,omitempty"`
	CompletionRequestedAt *time.Time              `json:"completionRequestedAt,omitempty"`
	Provider              Provider                `json:"provider"`
	Repo                  string                  `json:"repo"` // fullName
	State                 string                  `json:"state"` // "open" | "closed" | "merged"
	Title                 string                  `json:"title"`
	Body                  string                  `json:"body"`
	Source                string                  `json:"source"`
	Target                string                  `json:"target"`
	Author                string                  `json:"author"`
	HeadSHA               string                  `json:"headSHA"`
	BaseSHA               string                  `json:"baseSHA"`
	MergeCommitSHA        string                  `json:"mergeCommitSHA,omitempty"`
	SquashCommitSHA       string                  `json:"squashCommitSHA,omitempty"`
	PreviewMergeSHA       string                  `json:"previewMergeSHA,omitempty"`
	CompletionFailure     string                  `json:"completionFailure,omitempty"`
	Labels                []string                `json:"labels"` // never null
	Statuses              []PullRequestStatusInfo `json:"statuses,omitempty"`
	Iterations            int                     `json:"iterations,omitempty"`
	ID                    int64                   `json:"id"`
	RepoID                int64                   `json:"repoID"`
	Number                int                     `json:"number"`
	Conflicts             bool                    `json:"conflicts"`
	MergeabilityKnown     bool                    `json:"mergeabilityKnown"`
	CompletionQueued      bool                    `json:"completionQueued"`
	AsyncMergePending     bool                    `json:"asyncMergePending"`
	HiddenFromLists       bool                    `json:"hiddenFromLists"`
	Squashed              bool                    `json:"squashed"`
}

type PullRequestStatusInfo struct {
	Context     string `json:"context"`
	Genre       string `json:"genre,omitempty"`
	State       string `json:"state"`
	IterationID int    `json:"iterationID,omitempty"`
}

type PullRequestAction struct {
	Action  string   `json:"action"` // merge|close|reopen|set-labels|hide|show|complete-now|fail-completion|delete
	Message string   `json:"message,omitempty"`
	Labels  []string `json:"labels,omitempty"`
	Squash  bool     `json:"squash,omitempty"`
}

type CommitStatusInfo struct {
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	Repo        string    `json:"repo"`
	SHA         string    `json:"sha"`
	Context     string    `json:"context"`
	State       string    `json:"state"` // provider-native vocabulary
	Description string    `json:"description,omitempty"`
	TargetURL   string    `json:"targetURL,omitempty"`
	Status      string    `json:"status,omitempty"`     // GitHub check runs
	Conclusion  string    `json:"conclusion,omitempty"` // GitHub check runs
	ID          int64     `json:"id"`
	RepoID      int64     `json:"repoID"`
}

type ProtectionRequest struct {
	RequiredStatuses []string `json:"requiredStatuses"` // empty removes protection
}

// ArchiveRequest archives or unarchives a repository (B-ARCH).
type ArchiveRequest struct {
	Archived bool `json:"archived"`
}

func (s *Server) Info() ServerInfo
func (s *Server) Reset() error
func (s *Server) CreateRepo(ctx context.Context, req CreateRepoRequest) (RepoInfo, error)
func (s *Server) Commit(ctx context.Context, repoID int64, req CommitRequest) (CommitResponse, error)
func (s *Server) SetBranch(ctx context.Context, repoID int64, branch string, req BranchRequest) (CommitResponse, error)
func (s *Server) PullRequests(repoID int64) []PullRequestInfo            // oldest first; repoID 0 = all repos
func (s *Server) CommitStatuses(repoID int64, sha string) []CommitStatusInfo // sha "" = all

// ---- admin client (admin_client.go) ----

type AdminClient struct{ /* unexported: base URL, *http.Client */ }

func NewAdminClient(baseURL string) *AdminClient // http.Client timeout 30s
func (c *AdminClient) Info(ctx context.Context) (ServerInfo, error)
func (c *AdminClient) CAPEM(ctx context.Context) ([]byte, error)
func (c *AdminClient) Reset(ctx context.Context) error
func (c *AdminClient) AddCredential(ctx context.Context, cred Credential) error
func (c *AdminClient) RegisterGitHubApp(ctx context.Context, req RegisterGitHubAppRequest) error
func (c *AdminClient) CreateRepo(ctx context.Context, req CreateRepoRequest) (RepoInfo, error)
func (c *AdminClient) Repo(ctx context.Context, id int64) (RepoInfo, error)
func (c *AdminClient) DeleteRepo(ctx context.Context, id int64) error
func (c *AdminClient) Commit(ctx context.Context, repoID int64, req CommitRequest) (CommitResponse, error)
func (c *AdminClient) SetBranch(ctx context.Context, repoID int64, branch string, req BranchRequest) (CommitResponse, error)
func (c *AdminClient) SetProtection(ctx context.Context, repoID int64, branch string, req ProtectionRequest) error
func (c *AdminClient) SetArchived(ctx context.Context, repoID int64, archived bool) error // PUT /api/repos/<id>/archived with ArchiveRequest{Archived: archived}
func (c *AdminClient) PullRequests(ctx context.Context, repoID int64, state string) ([]PullRequestInfo, error)
func (c *AdminClient) PullRequest(ctx context.Context, repoID int64, number int) (PullRequestInfo, error)
func (c *AdminClient) PullRequestAction(ctx context.Context, repoID int64, number int, action PullRequestAction) (PullRequestInfo, error)
func (c *AdminClient) CommitStatuses(ctx context.Context, repoID int64, sha string) ([]CommitStatusInfo, error)
func (c *AdminClient) Requests(ctx context.Context) ([]RequestRecord, error)
func (c *AdminClient) ClearRequests(ctx context.Context) error
func (c *AdminClient) Behavior(ctx context.Context) (map[Provider]Behavior, error)
func (c *AdminClient) SetBehavior(ctx context.Context, p Provider, b Behavior) error
func (c *AdminClient) ResetBehavior(ctx context.Context) error
func (c *AdminClient) AddFault(ctx context.Context, rule FaultRule) (FaultRule, error)
func (c *AdminClient) Faults(ctx context.Context) ([]FaultRule, error)
func (c *AdminClient) ClearFaults(ctx context.Context) error
func (c *AdminClient) AddWebhook(ctx context.Context, sub WebhookSubscription) (WebhookSubscription, error)
func (c *AdminClient) WebhookDeliveries(ctx context.Context) ([]WebhookDelivery, error)

// ---- TLS (tls.go) ----

func GenerateCA(commonName string) (certPEM, keyPEM []byte, err error)
func GenerateServingCert(caCertPEM, caKeyPEM []byte, hosts []string) (certPEM, keyPEM []byte, err error)

// ---- webhooks (webhook.go) ----

type WebhookSubscription struct {
	Provider Provider `json:"provider"`
	Repo     string   `json:"repo,omitempty"` // fullName; empty = every repo of the provider
	URL      string   `json:"url"`
	Secret   string   `json:"secret,omitempty"`
	ID       int64    `json:"id"`
}

type WebhookDelivery struct {
	Time           time.Time         `json:"time"`
	Headers        map[string]string `json:"headers"`
	ID             string            `json:"id"`
	Provider       Provider          `json:"provider"`
	Repo           string            `json:"repo"`  // fullName
	Event          string            `json:"event"` // "push" | "pull_request"
	Ref            string            `json:"ref"`
	Before         string            `json:"before"`
	After          string            `json:"after"`
	Action         string            `json:"action,omitempty"` // PR events: opened|closed|reopened|merged
	URL            string            `json:"url"`
	Error          string            `json:"error,omitempty"`
	Payload        json.RawMessage   `json:"payload"`
	SubscriptionID int64             `json:"subscriptionID"`
	Number         int               `json:"number,omitempty"`
	StatusCode     int               `json:"statusCode"`
	Dropped        bool              `json:"dropped"`
}
```

## Behavior

### Lifecycle, TLS, configuration

- **B1** `New` MUST verify `git` is on PATH (else error `git is required on PATH`) and that `git version` is
  ≥ 2.38 (needed for `git merge-tree --write-tree`); else `git %d.%d or newer is required, found %s.%s`.
  It applies defaults from `Options` (Logger discard, PublicHost `localhost`, DataDir a fresh
  `os.MkdirTemp("", "scmserver-*")` that `Shutdown` removes; an explicit DataDir is created and kept).
  When `CertPEM` is empty it generates a CA with `GenerateCA("scmserver test CA")` and a serving cert via
  `GenerateServingCert` for `[PublicHost, "localhost", "127.0.0.1", "::1"]` (deduplicated), and uses that CA
  as `CAPEM`. A bad cert/key pair → `load serving certificate: %w`. TLS MinVersion is 1.2. Every provider's
  `Behavior` starts at `DefaultBehavior(p)`. Nothing listens until `Start`.
- **B2** `Start` binds each provider in `AllProviders` order at `Options.Listen[p]` (default `127.0.0.1:0`),
  serving HTTPS; then the admin API (plain HTTP) at `AdminListen` (default `127.0.0.1:0`). Errors:
  `listen for %s on %s: %w` (provider, addr), `listen for admin API on %s: %w`. It starts a scheduler goroutine
  ticking every 20ms that lands due Azure completions (B-AZ9) and due Bitbucket Cloud async merges (B-BB6).
- **B3** `Shutdown` cancels background work, shuts down every HTTP server, waits for goroutines and in-flight
  webhook deliveries, removes a temporary DataDir, and returns the joined errors.
- **B4** `Addr(p)` = bound `host:port`; `Domain(p)` = `localhost:<port>` (value for an ScmProvider's domain);
  `AdminURL()` = `http://<admin addr>` or `""` before Start; `CAPEM()` = the CA PEM (may be nil if unknown).
  `Info()` returns, for every provider, `{Address: Addr, Domain: Domain, BaseURL: "https://<PublicHost>:<port>"}`
  and the DataDir.
- **B5** `GenerateCA(cn)`: ECDSA P-256 key, self-signed CA cert (IsCA, KeyUsage CertSign|CRLSign|DigitalSignature,
  Subject CN=cn, Organization `gitops-promoter test SCM server`, valid from now−1h for 10 years, random serial).
  Keys are PEM `EC PRIVATE KEY`, certs PEM `CERTIFICATE`. `GenerateServingCert(ca, caKey, hosts)`: error
  `at least one host is required` for empty hosts; hosts parsing as IPs go to IP SANs, others to DNS SANs;
  CN = hosts[0]; ExtKeyUsage ServerAuth; signed by the CA; PEM errors when the CA cert/key cannot be parsed.
- **B6** `Duration.MarshalJSON` → JSON string of `d.String()` (e.g. `"1.5s"`). `UnmarshalJSON` accepts a
  string parsed by `time.ParseDuration` (error `parse duration %q: %w`) or a JSON number of nanoseconds; anything
  else → `duration must be a string such as "1s" or a number of nanoseconds`.
- **B7** `LoadConfig(path)`: read error → `read config: %w`; parse with `sigs.k8s.io/yaml` `UnmarshalStrict`
  (unknown fields are errors) → `parse config %s: %w`.
- **B8** `ApplyConfig` applies, in order: behavior overrides (each map is JSON-merged onto the provider's
  *current* behavior; unknown provider → `behavior: unknown provider %q`; decode error → `behavior for %s: %w`),
  credentials (`credential: %w`), GitHub apps (`github app %d: %w`), repos via `CreateRepo`
  (`repo %s/%s: %w` owner/name), webhooks (invalid provider or empty URL →
  `webhook: a valid provider and url are required`).
- **B9** `DefaultBehavior(p)`: all providers `TokenTTL=1h`, `RateLimitWindow=1h`, everything else zero, plus:

  | Provider | MergeabilityDelay | CompletionDelay | RateLimit | RateLimitWindow |
  |---|---|---|---|---|
  | github | 500ms | – | 5000 | 1h |
  | gitlab | 500ms | – | 2000 | 1m |
  | azuredevops | 500ms | 2s | 0 | 1h |
  | bitbucket | – | – | 1000 | 1h |
  | gitea, forgejo, bitbucketdatacenter | – | – | 0 | 1h |

  `SetBehavior` replaces a provider's behavior and resets its rate-limit windows. Admin `PUT /api/behavior/{p}`
  decodes the body *onto the current behavior* (partial update). `DELETE /api/behavior` and `Reset` restore
  defaults.

### Repositories and commits (admin)

- **B10** `CreateRepo` validation (all → admin 400):
  - owner or name empty → `owner and name are required`; Azure without project →
    `project is required for Azure DevOps repositories`;
  - any of owner/project/name containing `..` → `owner, project and name must not contain ".."`;
  - every path segment must match `^[A-Za-z0-9_][A-Za-z0-9._-]*$`; only GitLab owners may contain `/`
    (each segment checked) → otherwise `invalid name %q: use letters, digits, '.', '-' and '_'`;
  - Bitbucket DC owner (project key) must match `^[A-Za-z][A-Za-z0-9_]{0,127}$` → else
    `invalid Bitbucket Data Center project key %q: it must start with a letter and contain only letters, digits and '_'`;
  - `ForkOf != 0` with a provider other than GitHub → `only GitHub repositories can be forked`;
  - `ForkOf != 0` with `Init` → `init cannot be combined with forkOf: a fork copies its parent's branches`;
  - `ForkOf` not the ID of an existing GitHub repository → `fork parent <id>: not found` (wrapping the store's
    not-found error);
  - a repo with the same provider + owner (+project) + name (case-insensitive) → `repository %s/%s already exists`.
  Checks run in this order (name validation first, then the fork checks, then the parent lookup, then the
  duplicate check).
- **B11** On success: ID = next global ID (a single counter shared by repos, PRs, statuses, labels…, first value
  1001); DefaultBranch defaults to `main`; Azure repos get a random GUID `UUID`, and a `ProjectUUID` that is
  stable per (org, project); Bitbucket Cloud repos get `UUID` `{<guid>}`. The bare repo lives at
  `<DataDir>/<provider>/<owner>[/<project>]/<name>.git`, created with `git init --bare` with HEAD at the default
  branch and config `http.receivepack=true`, `uploadpack.allowReachableSHA1InWant=true`,
  `uploadpack.allowFilter=true`, `receive.advertisePushOptions=true`, `gc.auto=0`, `receive.autogc=false`,
  `core.logAllRefUpdates=false`. `Init` commits `README.md` = `# <name>\n` with message `Initial commit` on the
  default branch. `RepoInfo.Branches` is empty for a fresh repo without Init. When `git init` (or the fork's
  branch copy, B11a) fails, the repo is unregistered, its directory removed, and the error returned.
- **B11a** Forks (GitHub): `DefaultBranch` defaults to the parent's default branch; after `git init --bare` the
  fork copies every branch of the parent with `git fetch --no-tags <parent dir> +refs/heads/*:refs/heads/*`
  (so `Branches` equal the parent's at fork time; no webhooks). The parent's pull requests, statuses and
  labels are not copied. `RepoInfo.ForkOf` is the parent's ID; GitHub repo JSON has `"fork": true`. Deleting a
  repository re-parents its forks onto the deleted repository's own parent (nil → they become roots).
- **B12** Clone URLs (`RepoInfo.CloneURL`, base = provider public base URL): Azure
  `<base>/<org>/<project>/_git/<name>`; Bitbucket DC `<base>/scm/<KEY>/<name>.git`; all others
  `<base>/<owner>/<name>.git`.
- **B13** `Commit(repoID, req)`: branch required (`branch is required`). Parent: `req.Parent` (any revision,
  e.g. a branch name or SHA) when set, else the branch head, else the default-branch head, else none (root
  commit); `Orphan` forces no parent and an empty starting tree. Starting from the parent's tree, write `Files`,
  remove `Delete` paths, commit with message `req.Message` or `Update <branch>`, author
  `req.AuthorName`/`AuthorEmail` or `scmserver`/`scmserver@example.com`. Each `Notes[ref]` is added with
  `git notes --ref <ref> add -f -m <text> <sha>` (so clients can fetch `refs/notes/<ref>`). Moving an existing
  branch to a commit that does not descend from its current head requires `Force`, else
  `commit %s does not descend from %s (set force to rewrite the branch)`. Returns `{SHA, Before}` (Before = zero
  SHA for a new branch). The ref change is processed synchronously as a push (B-REF) by pusher `scmserver`.
- **B14** `SetBranch(repoID, branch, req)`: points `refs/heads/<branch>` at an existing commit (`req.SHA`,
  resolved), creating the branch if needed; a non-descendant move without `Force` →
  `%s does not descend from %s (set force to rewrite the branch)`. Returns `{SHA, Before}`; processed as a push
  (B-REF), pusher `scmserver`.
- **B15** Errors from admin repo operations: unknown repo → 404; validation/non-ff errors → 400 (via admin API).

### Admin HTTP API

- **B16** Routes (JSON; errors are `{"error":"<msg>"}`; undecodable body → 400 `decode request: <err>`;
  non-numeric repo ID → 400 `invalid repository ID`; unknown repo → 404):

  | Method + path | Success | Notes |
  |---|---|---|
  | `GET /healthz` | 200 `{"status":"ok"}` | |
  | `GET /ca.pem` | 200 PEM | 404 `CA not known` when no CA |
  | `GET /api/info` | 200 ServerInfo | |
  | `POST /api/reset` | 204 | Reset: delete all repos (and their dirs), PRs, statuses, credentials, apps, webhooks + deliveries, faults, request log; default behavior |
  | `POST /api/credentials` | 204 | 400 on invalid credential (B-AUTH1) |
  | `POST /api/github/apps` | 204 | 400 on invalid app (B-GH1) |
  | `GET /api/repos` | 200 []RepoInfo | ordered by ID |
  | `POST /api/repos` | 201 RepoInfo | 400 on validation errors |
  | `GET /api/repos/{id}` | 200 RepoInfo incl. Branches | |
  | `DELETE /api/repos/{id}` | 204 | removes repo, its PRs/statuses and directory; re-parents its forks (B11a) |
  | `POST /api/repos/{id}/commits` | 201 CommitResponse | |
  | `PUT /api/repos/{id}/branches/{branch...}` | 200 CommitResponse | branch may contain `/` |
  | `PUT /api/repos/{id}/protection/{branch...}` | 204 | empty `requiredStatuses` removes protection |
  | `PUT /api/repos/{id}/archived` | 204 | body ArchiveRequest; B-ARCH1 (400 / 409 errors) |
  | `GET /api/repos/{id}/pulls/{number}` | 200 PullRequestInfo | 404 unknown PR |
  | `POST /api/repos/{id}/pulls/{number}/actions` | 200 PullRequestInfo; `delete` → 204 | B17 |
  | `GET /api/pulls?repo=<id>&state=<s>` | 200 []PullRequestInfo (`[]` when none) | repo 0/absent = all; state filters exactly |
  | `GET /api/statuses?repo=<id>&sha=<sha>` | 200 []CommitStatusInfo | |
  | `GET` / `DELETE /api/requests` | 200 []RequestRecord / 204 | |
  | `GET /api/behavior` | 200 map[Provider]Behavior | |
  | `PUT /api/behavior/{provider}` | 204 | unknown provider → 404 |
  | `DELETE /api/behavior` | 204 | |
  | `GET` / `POST` / `DELETE /api/faults` | 200 []FaultRule / 201 FaultRule / 204 | POST errors → 400 |
  | `DELETE /api/faults/{id}` | 204 | 404 `fault not found` |
  | `GET` / `POST /api/webhooks` | 200 / 201 WebhookSubscription | 400 `a valid provider and url are required` |
  | `DELETE /api/webhooks/{id}` | 204 | 404 `webhook not found` |
  | `GET /api/webhooks/deliveries` | 200 []WebhookDelivery | |

- **B17** PR actions (`POST …/actions`; unknown action → 400 `unknown action %q`):
  - `merge`: land the PR (B-MERGE) as author `admin`, `Squash` selects a squash merge, `Message` overrides the
    default message; failure (e.g. `pull request is not open`, `merge conflict`) → 409. Two concurrent merges of
    the same PR: exactly one succeeds, the other fails with a message containing `not open`, and only one merge
    commit lands.
  - `close`: open → closed (else 409 `pull request is not open`); `reopen`: closed → open (else 409
    `only closed pull requests can be reopened`), then refresh (B-REFRESH).
  - `set-labels`: replace labels with `Labels` exactly (order kept).
  - `hide`: hide from list endpoints indefinitely (hiddenUntil far future); `show`: clear hiding.
  - `complete-now`: (Azure) land the queued completion immediately; `fail-completion`: fail it with `Message`
    or `The merge failed.`; both require a queued completion (else 409 `no completion is queued`).
  - `delete`: remove the PR entirely (provider APIs then answer 404; admin lists omit it) → 204.
  - Transitions (merge/close/reopen) emit PR webhooks (B-WH6).
- **B18** `AdminClient`: every method sends JSON to the admin route above and decodes the JSON answer. Any
  status ≥ 400 → error `"<METHOD> <path>: <resp.Status>: <trimmed body>"` (so a 400 contains
  `400 Bad Request`). `CAPEM` error format `get CA: %s`. `PullRequests(repoID, state)` passes `repo`/`state`
  query parameters; `CommitStatuses(repoID, sha)` passes `repo`/`sha`.

### Request pipeline (every provider listener)

- **B19** For each request, in order: (1) record it (deferred) in the request log — RequestRecord with path,
  raw query, principal name, duration, final status, `Fault` if a fault answered/touched it, `Git` for git
  requests; the log keeps the newest 20000 records; (2) sleep `Latency + rand[0, LatencyJitter)`;
  (3) evaluate fault rules (B-FAULT); (4) if the path ends in `/info/refs`, `/git-upload-pack`,
  `/git-receive-pack` or `/HEAD` (with a non-empty prefix), serve git (B-GIT); (5) otherwise route to the
  provider's mux; unmatched paths → provider-native 404 with message `Not Found` (B-ERR).
- **B20** REST handlers first authenticate (B-AUTH), writing the provider's 401 on failure; then apply the rate
  limit (B-RL); then run the handler with the principal. URLs in REST responses use `https://` + the request's
  `Host` header; URLs generated outside a request (webhooks) use `ProviderInfo.BaseURL`.

### Authentication (B-AUTH)

- **B-AUTH1** `AddCredential`: invalid provider → `unknown provider %q`; neither token nor username →
  `a token or a username is required`. A token is accepted by that provider; a username/password pair is accepted
  as basic auth by that provider.
- **B-AUTH2** A valid PAT authenticates as principal name `TokenUser(p)` (`<provider>-user`), rate-limit key
  `token:<token>`. A GitHub installation token authenticates as `promoter-app[bot]`, key
  `installation:<id>`, until it expires (TokenTTL). A basic user/password pair authenticates as the user name,
  key `user:<name>`.
- **B-AUTH3** Credentials accepted per provider (REST):

  | Provider | Accepted |
  |---|---|
  | github | `Authorization: token <t>` or `Bearer <t>` (PAT or installation token) |
  | gitlab | `Private-Token: <t>` header, or `Bearer <t>` |
  | azuredevops | basic auth (password = PAT, user ignored; or registered user/password), or `Bearer <t>` |
  | bitbucket | `Bearer <t>` only |
  | gitea, forgejo | `token <t>`/`Bearer <t>`, then basic auth (password = token, user ignored), then `?access_token=` |
  | bitbucketdatacenter | `Bearer <t>`, or basic auth where a token password is accepted **only** if the user equals `TokenUser(p)` (case-insensitive); registered user/password pairs also accepted |

- **B-AUTH4** Git smart HTTP accepts basic auth (same rule as basicPrincipal above: any user name with a token
  password, except Bitbucket DC which requires user `bitbucketdatacenter-user`), and for Bitbucket DC also
  `Authorization: Bearer <t>` (sent by git via `http.extraHeader`). So for Bitbucket DC a clone with
  `x-token-auth:<token>@` fails. Failure → 401, header `WWW-Authenticate: Basic realm="<provider>"`, body
  `authentication required`. Unknown repository → 404 `repository not found`.
- **B-AUTH5** 401 responses per provider:

  | Provider | 401 response |
  |---|---|
  | github | provider error `Bad credentials` |
  | gitlab | `{"message":"401 Unauthorized"}` |
  | azuredevops | empty body; headers `X-Tfs-Fedauthrealm: Microsoft.TeamFoundation.Server`, `WWW-Authenticate: Basic realm="https://dev.azure.com/"` |
  | bitbucket | provider error `Token is invalid or not supported for this endpoint.` |
  | bitbucketdatacenter | `{"errors":[{"context":null,"message":"Authentication failed. Please check your credentials and try again.","exceptionName":"com.atlassian.bitbucket.auth.IncorrectPasswordAuthenticationException"}]}` |
  | gitea, forgejo | provider error `token is required` |

### Rate limiting (B-RL)

- **B-RL1** When `RateLimit > 0`, each principal key has a fixed window of `RateLimitWindow` starting at its first
  request; each request increments `used`; `remaining = max(limit − used, 0)`; the request is *exceeded* when
  `used > limit`. GitHub App JWT requests count under key `app:<appID>`.
- **B-RL2** Per provider (headers are set on every counted response; exceeded requests are answered without
  running the handler):

  | Provider | Headers | Exceeded |
  |---|---|---|
  | github | `X-Ratelimit-Limit`, `X-Ratelimit-Remaining`, `X-Ratelimit-Reset` (unix secs), `X-Ratelimit-Used`, `X-Ratelimit-Resource: core` | 403 `{"message":"API rate limit exceeded for user ID <n>.","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api"}`; for installation tokens `... for installation ID <id>.`; `<n>` is a stable number derived from the key (1..1000000) |
  | gitlab | `Ratelimit-Limit`, `Ratelimit-Observed`, `Ratelimit-Remaining`, `Ratelimit-Reset`, `Ratelimit-Resettime` | 429 text `Retry later` + `Retry-After` |
  | bitbucket | `X-Ratelimit-Limit`, `X-Ratelimit-Resource: api`, `X-Ratelimit-Nearlimit` | 429 provider error `Rate limit for this resource has been exceeded` |
  | azuredevops | none unless exceeded | 429 + `Retry-After`, `X-Ratelimit-Resource: ATCPU`, Azure error `Request was blocked due to exceeding usage of resource 'ATCPU'.` |
  | others | none | 429 provider error `rate limit exceeded` |

  Consequence the tests check: with GitHub `RateLimit: 1`, go-github sees `Remaining: 0` after the first call and
  refuses the next one client-side, so only one more request reaches the server after the limit is hit
  (exactly 2 recorded `GET …/pulls` in the test scenario); raw requests over the limit get 403 with
  `X-Ratelimit-Remaining: 0`.

### Fault injection (B-FAULT)

- **B-FAULT1** `AddFault`: compiles `Path` (error `invalid path regexp: %w`); a non-empty invalid provider →
  `unknown provider %q`; assigns the next sequential rule ID (starting at 1), resets `Hits` to 0, and appends.
- **B-FAULT2** Matching: rules are tried in creation order; the first rule whose Provider (empty = any), Method
  (case-insensitive, empty = any) and Path regexp (unanchored, against the URL path) match, and whose
  Probability roll succeeds (0 = always), applies. A request carrying header `NoFaultHeader` (any value) matches
  no rule and increments no counter. An applied rule's `Hits` increments; when `Times > 0` and `Hits` reaches
  `Times`, the rule is removed. `Faults()` returns copies with hit counts.
- **B-FAULT3** Applying: sleep `Delay` first; `Drop` hijacks and closes the connection (no response); `Status`
  0 means "delay only" (the request continues normally); otherwise set `Headers`, and write `Body` verbatim
  (Content-Type `application/json; charset=utf-8` unless a header sets it) or, with no Body, the provider-native
  error (B-ERR) with `Message` (default: `http.StatusText(Status)`). Faults apply before authentication and also
  to git requests. Example: GitHub fault `{Method: POST, Path: "/pulls$", Status: 503, Message: "Service
  unavailable", Times: 1}` makes the first PR create fail with an error containing `503 Service unavailable` and
  the second succeed.

### Provider-native errors and encoding (B-ERR)

- **B-ERR1** Error bodies (`writeProviderError(w, p, status, msg)`):

  | Provider | Body |
  |---|---|
  | github | `{"message":msg,"documentation_url":"https://docs.github.com/enterprise-server@3.14/rest","status":"<code>"}` |
  | gitlab | `{"message":msg}` |
  | azuredevops | `{"$id":"1","innerException":null,"message":msg,"typeName":"Microsoft.VisualStudio.Services.Common.<typeKey>, Microsoft.VisualStudio.Services.Common","typeKey":<typeKey default "VssServiceException">,"errorCode":0,"eventId":3000}` |
  | bitbucket | `{"type":"error","error":{"message":msg}}` (optional `fields`) |
  | gitea, forgejo | `{"message":msg,"url":"/api/swagger"}` |
  | bitbucketdatacenter | `{"errors":[{"context":null,"message":msg,"exceptionName":<name or null>, ...extra fields}]}` |

- **B-ERR2** A REST body that does not decode as JSON → 400 provider error `Problems parsing JSON: <err>`.
  JSON responses set `Content-Type: application/json; charset=utf-8` and `Content-Length`; empty responses set
  `Content-Length: 0`.
- **B-ERR3** Timestamps: GitHub, Gitea, Forgejo RFC 3339 (UTC); GitLab `2006-01-02T15:04:05.000Z`; Azure
  `2006-01-02T15:04:05.0000000Z`; Bitbucket Cloud `2006-01-02T15:04:05.000000+00:00`; Bitbucket DC REST epoch
  milliseconds (webhook `date` uses `2006-01-02T15:04:05-0700`). A zero time is JSON `null`.
- **B-ERR4** Page-number pagination (`page` 1-based; per-provider page size parameter and limits below) sets a
  `Link` header with `rel="next"`, `rel="prev"`, `rel="first"`, `rel="last"` (first/last only when there is
  more than one page). GitLab additionally sets `X-Page`, `X-Per-Page`, `X-Total`, `X-Total-Pages`,
  `X-Next-Page`, `X-Prev-Page`.
- **B-JSON** Response objects MUST carry the fields read by the corresponding promoter provider and its SDK
  (ids/numbers, state, titles, branch refs, SHAs, html/web URLs, timestamps, labels, mergeability fields, merge
  commit fields), using the real provider's field names and JSON types. Collections use the real envelope
  (`{"count","value"}` for Azure; `{"pagelen","size","page","values","next","previous"}` for Bitbucket Cloud;
  `{"size","limit","isLastPage","start","values","nextPageStart"}` for Bitbucket DC; bare arrays for GitHub,
  GitLab, Gitea, Forgejo).

### Pull request model (all providers)

- **B-PR1** Creating a PR (through any provider API) requires both branches to exist; it stores title, body,
  source, target, author = principal name, labels (where supported), `createdAt = now`, state `open`, number =
  next per-repo number starting at 1 (Azure DevOps: next per-organization number, org compared
  case-insensitively), ID = next global ID, `hiddenUntil = createdAt + ListLag`, then refreshes (B-REFRESH) and
  emits an `opened` webhook (B-WH6). Uniqueness: at most one *open* PR per (source, target) per repo.
- **B-PR2** `hiddenUntil` hides the PR from **list** endpoints only (fetch-by-number always works); the admin
  `hide` action hides it until year 9999, `show` clears it. `PullRequestInfo.HiddenFromLists` reports it.
- **B-REFRESH** Refresh of an **open** PR (serialized per repo with a git mutex): read the source (head) and
  target (base) branch tips; if either branch is missing, leave state unchanged. Compute
  `git merge-tree --write-tree --no-messages <base> <head>`: exit 1 = conflict. Update the provider's pull head
  ref (`refs/pull/<n>/head`; GitLab `refs/merge-requests/<n>/head`; Bitbucket DC `refs/pull-requests/<n>/from`)
  to head. On conflict set `conflicts=true` and delete the merge ref; otherwise create a preview merge commit
  with the merged tree and parents `[base, head]`, committer = provider bot (table below), message
  `Merge pull request <n> from <src> into <tgt>` for Azure, otherwise `Merge <head> into <base>`; store it as
  `previewMergeSHA` and in the merge ref (`refs/pull/<n>/merge`; GitLab `refs/merge-requests/<n>/merge`; Bitbucket
  DC `refs/pull-requests/<n>/merge`). If the head changed from a previously known head, `version++`. If the head
  changed, append an iteration (Azure) with id = count+1 and reason `create` for the first, `push` after. If head
  or base changed (or mergeability was never scheduled), set `mergeableAt = now + MergeabilityDelay` and, unless a
  completion is queued, clear the completion failure. `updatedAt = now` when anything changed.
- **B-PR3** Mergeability is *known* when `now ≥ mergeableAt`. While unknown, provider APIs report the provider's
  "checking/unknown" state (tables below).
- **B-PR4** Provider bot identities (committer of previews and merges; Bitbucket DC merges use the author as
  committer):

  | Provider | Name | Email |
  |---|---|---|
  | github | GitHub | noreply@github.com |
  | gitlab | GitLab | noreply@gitlab.com |
  | azuredevops | Azure DevOps | noreply@dev.azure.com |
  | bitbucket | Bitbucket | noreply@bitbucket.org |
  | gitea | Gitea | noreply@gitea.io |
  | forgejo | Forgejo | noreply@forgejo.org |
  | bitbucketdatacenter | Bitbucket | noreply@bitbucket.example.com |

  A principal acting as commit author is `<name> <<name>@users.noreply.<provider>.test>`.
- **B-MERGE** Landing a merge (`landMerge(pr, author, squash, message, expectedHead)`), atomic per repo:
  - not open → `pull request is not open`; source or target branch missing → branch-not-found error;
    `expectedHead` non-empty and ≠ current head (case-insensitive) → head-mismatch error; `merge-tree` conflict →
    `merge conflict` (and `conflicts=true`).
  - Commit shapes (all with the merged tree; committer per B-PR4):
    squash on GitLab → squash commit with parents `[base]`, then merge commit with parents `[base, squash]`
    (`squashCommitSHA` = squash commit, `mergeCommitSHA` = merge commit); squash elsewhere → one commit with
    parents `[base]` (`squashCommitSHA = mergeCommitSHA` = it); default → merge commit with parents
    `[base, head]` (`squashCommitSHA` empty).
  - Update the target ref with an old-value guard; delete the merge ref; mark merged *before* releasing the lock:
    `headSHA`, `baseSHA` (pre-merge target), `mergeCommitSHA`, `squashCommitSHA`, `squashed`,
    `mergedAt = closedAt = now`, `version++`, clear queued completion / async merge.
  - Then emit the `merged` PR webhook and a push event for the target branch (pusher = author name).
  - When the head descends from the base, the merged tree equals the head's tree.
- **B-MSG** Default merge messages (`<n>` number, `<title>` PR title, `<req>` requested message):

  | Provider | Merge commit | Squash commit |
  |---|---|---|
  | github | `Merge pull request #<n> from <owner>/<src>\n\n<req or title>` | `<title> (#<n>)` (or `<req>`) |
  | gitlab | `<req>` or `Merge branch '<src>' into '<tgt>'\n\n<title>\n\nSee merge request <fullName>!<n>` | `<req>` or `<title>` |
  | azuredevops | `<req>` or `Merged PR <n>: <title>` | same |
  | bitbucket | `<req>` or `Merged in <src> (pull request #<n>)\n\n<title>` | `<req>` or `<title> (pull request #<n>)` |
  | gitea, forgejo | `Merge pull request '<title>' (#<n>) from <src> into <tgt>` + (`\n\n<req>` if req) | `<req>` or `<title> (#<n>)` |
  | bitbucketdatacenter | `Merge pull request #<n> in <fullName> from <src> to <tgt>` + (`\n\n<req>` if req) | same as merge |

- **B-REF** After any ref change (admin Commit/SetBranch, git receive-pack), synchronously: emit push webhooks
  (B-WH4), then for each open PR of the repo whose source or target changed:
  - source branch deleted and provider ∈ {github, gitlab, gitea, forgejo, bitbucketdatacenter} → closed
    (`closedAt`, `version++`) + `closed` webhook;
  - target branch changed, provider ≠ azuredevops, and the PR head is an ancestor of the new target tip →
    merged: `mergeCommitSHA` = the first merge commit of
    `git rev-list --ancestry-path --merges --reverse <head>..<tip>`, or the head itself when there is none
    (fast-forward); preview cleared; `merged` webhook;
  - otherwise refresh (B-REFRESH).
  Azure DevOps leaves such a PR active (state `open`).
- **B-SUCC** A status "succeeded" when its state is (case-insensitive) `success`, `successful`, `succeeded`, or
  `completed` with conclusion `success`.
- **B-REQ** Branch protection: `SetProtection(branch, contexts)` stores required contexts for the target branch.
  For github, gitlab, bitbucket, gitea, forgejo a context is *missing* unless the **latest** commit status with
  that context on the PR head SHA succeeded (B-SUCC). Azure (B-AZ10) and Bitbucket DC (B-BBDC8) have their own
  rules.

### GitHub (`/api/v3`) (B-GH)

- **B-GH1** `RegisterGitHubApp`: parse `PublicKeyPEM` (PEM `RSA PRIVATE KEY` PKCS#1, `PRIVATE KEY` PKCS#8 RSA,
  `RSA PUBLIC KEY` PKCS#1, `PUBLIC KEY` PKIX RSA; `no PEM block found in public key` / non-RSA / parse errors
  otherwise); store app ID, client ID, installations (re-registering replaces).
- **B-GH2** App (JWT) routes authenticate `Authorization: Bearer <JWT>` (RS256; header+payload base64url):
  undecodable → `A JSON web token could not be decoded`; `iss` must be the numeric App ID (number or numeric
  string) or a registered ClientID, else `'Issuer' claim ('iss') must be an Integer`; missing/expired `exp` or
  future `iat` → the corresponding GitHub message; `exp` more than 10 minutes ahead →
  `'Expiration time' claim ('exp') is too far in the future`; unknown app or bad signature →
  `Integration not found`. All → 401 GitHub error. Rate-limit key `app:<id>`.

  | Route (JWT) | Response |
  |---|---|
  | `GET /app` | 200 `{id, slug:"promoter-app", name, owner{login,type}, ...}` |
  | `GET /app/installations` | 200 array (paged, per_page) |
  | `POST /app/installations/{id}/access_tokens` | 201 `{token:"ghs_<40 hex>", expires_at, permissions}`; token valid TokenTTL; unknown installation → 404 |
  | `GET /repos/{owner}/{repo}/installation`, `GET /orgs/{account}/installation`, `GET /users/{account}/installation` | 200 installation whose account equals the owner (case-insensitive) else 404 |

- **B-GH3** Installation tokens can only reach repos whose owner equals the installation account
  (case-insensitive); others → 404 `Not Found`. Repo lookup is case-insensitive; unknown → 404 `Not Found`.
- **B-GH4** REST routes (token auth):

  | Route | Behavior |
  |---|---|
  | `GET /repos/{o}/{r}` | 200 repo JSON (id, name, full_name, owner.login, default_branch, html_url, clone_url, private, `fork` (has a parent), `archived`) |
  | `GET /repos/{o}/{r}/pulls` | `state` (default `open`; `closed`; `all`), `head` (B-GH8), `base`; newest first; `per_page` default 30, max 100; `page`; Link header; list lag applies |
  | `POST /repos/{o}/{r}/pulls` | body `{title, head, base, body}`; `head` may be `owner:branch` (owner must match, else 422); missing title/head/base or missing branch → 422 `Validation Failed`; head already contained in base → 422 `No commits between <base> and <head>`; open PR exists → 422 `A pull request already exists for <owner>:<head>.`; success 201 + `Location` |
  | `GET /repos/{o}/{r}/pulls/{n}` | 200 pull JSON or 404 |
  | `PATCH /repos/{o}/{r}/pulls/{n}` | `title`, `body`, `base`, `state` (`open`/`closed`); reopening a merged PR → 422 `state cannot be changed. The pull request has been merged.`; close emits `closed`, reopen emits `reopened`; reopen/retarget refresh |
  | `GET /repos/{o}/{r}/pulls/{n}/merge` | 204 when merged, else 404 |
  | `PUT /repos/{o}/{r}/pulls/{n}/merge` | B-GH5 |
  | `GET`/`POST /repos/{o}/{r}/labels` | list (per_page 30/100); create `{name, color, description}`: color must match `^[0-9a-fA-F]{6}$` else 422; duplicate name → 422 with error code `already_exists`; 201 |
  | `GET`/`POST /repos/{o}/{r}/issues/{n}/labels` | list PR labels; add: body is a JSON array of names or `{"labels":[...]}`; unknown labels are auto-created with color `ededed`; returns all labels |
  | `DELETE /repos/{o}/{r}/issues/{n}/labels/{name}` | removes; not on PR → 404 `Label does not exist` |
  | `POST /repos/{o}/{r}/check-runs`, `GET`/`PATCH …/check-runs/{id}`, `GET …/commits/{ref}/check-runs` | B-GH6 |
  | `POST /repos/{o}/{r}/statuses/{sha}` | `state` ∈ error, failure, pending, success (else 422); context default `default`; 201 |
  | `GET /repos/{o}/{r}/commits/{ref}/status` | combined: latest status per context; overall `failure` if any error/failure, else `pending` if any pending or none, else `success` |

- **B-GH5** Merge `PUT …/merge` body `{commit_title, commit_message, sha, merge_method}`:
  `merge_method` ∈ ``, `merge`, `squash`; `rebase` → 405 `Rebase merges are not allowed on this repository.`;
  other → 422. Message: when `commit_title` is set, `commit_title + "\n\n" + (commit_message or title)`;
  otherwise the B-MSG default (with `commit_message` as `<req>`). Not open → 405
  `Pull Request is not mergeable`. Required statuses missing → 405 `Required status check "<ctx>" is expected.`
  (one missing) or `<k> of <n> required status checks are expected.`. Then land (B-MERGE) with expected head
  `sha`: head mismatch → 409 `Head branch was modified. Review and try the merge again.`; conflict / not open /
  missing branch → 405. Success → 200 `{"sha":<merge sha>,"merged":true,"message":"Pull Request successfully merged"}`.
  The merge API itself does not wait for MergeabilityDelay.
- **B-GH6** Check runs require an installation-token principal, else 403
  `You must authenticate via a GitHub App.`. Create: `name` and `head_sha` required (422); `head_sha` must resolve
  to exactly that commit (422 `No commit found for SHA: <sha>`); `details_url` must be an absolute http(s) URL
  with host (422); `output` needs both `title` and `summary` (422); `status` ∈ queued, in_progress, completed,
  waiting, requested, pending (422 otherwise); `conclusion` ∈ action_required, cancelled, failure, neutral,
  success, skipped, stale, timed_out (422 otherwise) and forces status `completed`; `completed` without
  conclusion → 422. Stored `State` = the status; 201 with check-run JSON (`id, head_sha, name, status,
  conclusion, details_url, external_id, started_at, completed_at, output, html_url`). PATCH updates the same
  fields with the same validation. List `commits/{ref}/check-runs` → `{total_count, check_runs}`.
- **B-GH8** `head` filter of `GET …/pulls`: a value **without** `:` is ignored (every PR is listed, as on
  GitHub). `owner:branch` names the head by owner: resolve it to a repository of the listed repository's fork
  network — among GitHub repositories with the same network root whose owner equals `owner`
  (case-insensitive), the one with the smallest depth, ties broken by the oldest (lowest ID). A PR matches only
  when that resolved repository **is the listed repository** and the PR's source branch equals `branch`; when
  the owner has no repository in the network, nothing matches. Consequence (issue #2371): for a fork owned by
  its parent's owner, `head=<owner>:<branch>` on the fork's pulls list returns nothing (it names the parent's
  branch), while on the parent it returns the parent's PR; listing the fork without `head` returns the fork's
  PR. `head=<owner>:no-such-branch` → `[]`; `head=no-such-branch` → all open PRs.
- **B-GH7** Pull JSON: `id, number, state` (`open`/`closed`), `merged` (bool), `merged_at`, `closed_at`,
  `created_at`, `updated_at`, `title, body, user.login, labels[{id,name,color}]`, `head`/`base`
  `{label:"<owner>:<branch>", ref, sha, repo}`, `html_url = <base>/<fullName>/pull/<n>`, `mergeable`:
  `null` when unknown/closed/merged, else `!conflicts`; `mergeable_state`: `dirty` (conflicts), `blocked`
  (required statuses missing), `clean`; `merge_commit_sha`: merge commit when merged, else the preview SHA.
  `head.repo`/`base.repo` are the repo JSON of B-GH4 (including `archived`, which the GitHub provider reads
  from `base.repo` to report an archived repository's open PR as closed).

### GitLab (`/api/v4`) (B-GL)

- **B-GL1** `{id}` is a numeric project ID or the URL-encoded full path (e.g. `group%2Fsub%2Fname`, one path
  segment). Unknown project → 404 `404 Project Not Found`; unknown MR → 404 `404 Merge Request Not Found`;
  unknown commit → 404 `404 Commit Not Found`.

  | Route | Behavior |
  |---|---|
  | `GET /user` | 200 `{id, username, name}` of the principal |
  | `GET /projects/{id}` | 200 project JSON (`id, name, path, path_with_namespace, default_branch, web_url, http_url_to_repo, namespace{full_path}, archived`) |
  | `GET /projects/{id}/merge_requests` | `state` (`opened`, `closed`, `merged`, `all`), `source_branch`, `target_branch`, `labels` (all must match); newest first; `per_page` default 20, max 100; GitLab pagination headers; list lag applies |
  | `POST /projects/{id}/merge_requests` | `{title, source_branch, target_branch, description, labels}` (labels comma-separated string or array); missing fields → 400 `{"message":"title, source_branch, target_branch are missing"}` (listing only the missing ones); missing branch → 400 `{"message":{"source_branch":["does not exist"]}}` (or `target_branch`); duplicate open MR → 409 `{"message":["Another open merge request already exists for this source branch: !<iid>"]}`; new labels are created with color `#6699cc`; 201 MR JSON |
  | `GET /projects/{id}/merge_requests/{iid}` | 200 MR JSON |
  | `PUT /projects/{id}/merge_requests/{iid}` | `title, description, target_branch, labels` (replace), `add_labels`, `remove_labels`, `state_event` (`close`/`reopen`) |
  | `PUT /projects/{id}/merge_requests/{iid}/merge` | B-GL2 |
  | `GET`/`POST /projects/{id}/labels` | list / create (`name, color`); duplicate → 409 `Label already exists`; 201 |
  | `POST /projects/{id}/statuses/{sha}` | B-GL3 |
  | `GET /projects/{id}/repository/commits/{sha}/statuses` | statuses of that commit |

- **B-GL2** Accept MR, checks in this order: if the body has a `sha` field (even `""`) that differs from the head
  → 409 `SHA does not match HEAD of source branch: <head>`; not open, conflicting, or blocked by required statuses
  → 405 `405 Method Not Allowed` (mergeability is computed synchronously, ignoring MergeabilityDelay, so merging
  while `detailed_merge_status` is `checking` succeeds); `merge_commit_message` present but empty/whitespace →
  422 `Branch cannot be merged`. Body `squash` selects squash, `squash_commit_message` its message. Success →
  200 MR JSON (state `merged`).
- **B-GL3** Commit status state machine (per repo+sha+name; name = `name` or `context`, default `default`):
  states `pending`, `running`, `success`, `failed`, `canceled`, `skipped`. If the latest status with that name is
  `pending` or `running` it is updated in place, otherwise a new status in `created` is made. Transitions
  (target state → event name, allowed from-states): `pending` → `enqueue` from created, skipped, manual,
  scheduled; `running` → `run` from pending (a `created` status is first auto-enqueued to pending);
  `success` → `success` from created, waiting_for_resource, preparing, pending, running; `failed` → `drop` and
  `canceled` → `cancel` from those plus manual, scheduled; `skipped` → `skip` from created,
  waiting_for_resource, preparing. Invalid transition → 400
  `Cannot transition status via :<event> from :<state> (Reason(s): Status cannot transition via "<event>")`
  (e.g. posting `pending` twice: first 201, second 400; only one record stored). Unknown state → 400
  `state does not have a valid value`. Success → 201 `{id, sha, ref, status, name, target_url, description, created_at}`.
- **B-GL4** MR JSON: `id, iid, project_id, title, description, state` (`opened`/`closed`/`merged`),
  `source_branch, target_branch, sha` (head), `author.username`, `labels` (array of strings), `created_at,
  updated_at, merged_at, closed_at`, `web_url = <base>/<fullName>/-/merge_requests/<iid>`,
  `has_conflicts`, `diff_refs{base_sha, head_sha, start_sha}`, `merge_commit_sha` and `squash_commit_sha` (only
  when merged; squash only when squashed, so a squashed MR reports both). `merge_status`/`detailed_merge_status`:

  | Condition | merge_status | detailed_merge_status |
  |---|---|---|
  | not open | can_be_merged | not_open |
  | mergeability unknown | checking | checking |
  | conflicts | cannot_be_merged | conflict |
  | required status pending/running | can_be_merged | ci_still_running |
  | required status otherwise missing | can_be_merged | ci_must_pass |
  | mergeable | can_be_merged | mergeable |

- **B-GL5** The GitLab client retries 5xx responses transparently, so a `Times: 1` 500 fault on an endpoint is
  invisible to the provider.

### Azure DevOps (B-AZ)

- **B-AZ1** Discovery: `OPTIONS /{org}/_apis` and `/{org}/_apis/` return `{count, value:[location...]}` where each
  location has `id, area:"git", resourceName, routeTemplate, minVersion:"1.0", maxVersion:"7.1",
  releasedVersion:"7.1", resourceVersion` (iterations 2, others 1). Location IDs: pullRequests
  `9946fd70-0d40-406e-b686-b4744cbbcc37` (repo-scoped), `01a46dea-7d46-4d40-bc84-319e7c260d99` (project-scoped by
  id), `a5d28130-9cd2-40fa-9f08-902e7daa9efb`; commit statuses `428dd4fb-fda5-4722-af02-9313b80305da`; PR labels
  `f22387e3-984e-4c52-9c6d-fbb8f14c812d`; repositories `225f7195-f9c7-4d14-ab28-a83f7ff77e1f`; PR iterations
  `d43911ee-6958-46b0-a42b-8445b8a0d004`; PR statuses `b5f6bb4f-8d1e-4d79-8d11-4c9172c99c35`; ResourceAreas
  `e81700f7-3be2-46de-8624-2eb35882fcaa`. Route templates MUST match the REST routes below so the SDK builds
  those URLs. `GET /{org}/_apis/ResourceAreas[/{areaId}]` returns areas `git`
  (`4e080c62-fa21-4fbc-8fef-2a10a2b38049`) and `core` (`79134c72-4a58-4b42-976c-04e7115f32bf`) with
  `locationUrl = <base>/<org>/`; unknown area → 404.
- **B-AZ2** Routes under `/{org}/{project}/_apis/git/repositories/{repo}` (repo by name or UUID,
  case-insensitive; unknown → 404 `TF401019: The Git repository with name or identifier <repo> does not exist or you do not have permissions for the operation you are attempting.`):

  | Route | Behavior |
  |---|---|
  | `GET ` (repo) | repo JSON (`id` = UUID, `name`, `project{id,name}`, `defaultBranch: refs/heads/<b>`, `remoteUrl`, `webUrl`) |
  | `GET …/pullRequests` | `searchCriteria.status` (`active` default; `notSet` = active; `abandoned`, `completed`, `all`), `searchCriteria.sourceRefName`, `searchCriteria.targetRefName` (full refs), `$skip`, `$top` (default 101); list lag applies; `{count,value}` |
  | `POST …/pullRequests` | `{sourceRefName, targetRefName, title, description, labels}`; missing branch → 400 `TF401398: …`; same refs → 400 `TF401196: The source and target refs are the same.`; active PR exists → 409 `TF401179: An active pull request for the source and target branch already exists. Pull request ID: <n>.`; 201 PR JSON |
  | `GET …/pullRequests/{id}` and `GET /{org}/{project}/_apis/git/pullRequests/{id}` | PR JSON (with labels); unknown → 404 `TF401180: The requested pull request was not found. Pull request ID: <id>.` |
  | `PATCH …/pullRequests/{id}` | B-AZ5 |
  | `GET`/`POST …/pullRequests/{id}/labels`, `DELETE …/labels/{label}` | B-AZ7 |
  | `GET …/pullRequests/{id}/iterations[/{iteration}]` | iterations `{id, sourceRefCommit{commitId}, targetRefCommit{commitId}, reason, createdDate}`; unknown iteration → 404 `TF401181…` |
  | `POST`/`GET …/pullRequests/{id}/statuses` | B-AZ8 (POST → 200) |
  | `POST`/`GET …/commits/{sha}/statuses` | B-AZ6 (POST → 201; GET newest first) |

- **B-AZ3** PR JSON: `pullRequestId, codeReviewId, status` (`active`/`abandoned`/`completed`), `title,
  description, sourceRefName, targetRefName` (full refs), `createdBy{displayName,uniqueName}`, `creationDate`,
  `closedDate` (when closed/merged), `repository{id,name,project{id,name}}`, `url`,
  `lastMergeSourceCommit{commitId: head}`, `lastMergeTargetCommit{commitId: base}`, `lastMergeCommit{commitId}`
  (merge commit when merged; absent/empty while mergeability unknown; else preview), `mergeStatus`,
  `mergeFailureMessage` (when failed), `completionQueueTime` and `completionOptions` (when queued), `labels`
  (single-PR endpoints only). `mergeStatus`: with a completion failure → `rejectedByPolicy` if the failure text
  starts with `rejectedByPolicy`, else `conflicts` if conflicting, else `failure`; otherwise `succeeded` when
  merged, `queued` while a completion is queued or mergeability unknown, `conflicts` on conflict, else `succeeded`.
- **B-AZ4** Azure keeps a PR `active` when its head is pushed to the target branch (B-REF).
- **B-AZ5** `PATCH` body `{status, title, description, lastMergeSourceCommit{commitId}, completionOptions{mergeStrategy, mergeCommitMessage, deleteSourceBranch}}`:
  - `abandoned`: merged PR → 400; else close (+`closed` webhook).
  - `active`: reopen an abandoned PR (+`reopened` webhook, refresh).
  - `completed`: not open → 400; missing `lastMergeSourceCommit` → 400; it ≠ head → 409
    `The pull request could not be completed because the source branch has been updated. The last merge source commit is <head>.`;
    `mergeStrategy` ∈ `noFastForward` (default), `squash`; `rebase`/`rebaseMerge` → 400 unsupported. Unless
    `AzureAsyncCompletionFailures`: mergeability known and conflicting → 400
    `The pull request cannot be completed because it has merge conflicts.`; required statuses missing → 400
    `The pull request cannot be completed because the following required policies are not met: status <a>, <b>.`
    Otherwise queue the completion (`completionRequestedAt = now`, due at `now + CompletionDelay`, author = caller,
    strategy, message, expected head) and answer 200 with the PR JSON, **still `active`** (`mergeStatus: queued`).
  - other status → 400 `Invalid pull request status: <s>`; title/description-only patches update fields.
- **B-AZ9** Scheduler: when a queued completion is due, land it (B-MERGE, expected head = recorded head). Failures
  are recorded as `completionFailure` and the queue is cleared (PR stays active): missing required statuses →
  `rejectedByPolicy: required statuses <list> have not succeeded`; conflict →
  `The pull request cannot be completed because it has merge conflicts.`; head mismatch →
  `The source branch was updated after completion was requested.`. `mergedAt − completionRequestedAt ≥
  CompletionDelay`.
- **B-AZ6** Commit statuses: body `{state, description, targetUrl, context{name, genre}}`; state ∈ `notSet`,
  `pending`, `succeeded`, `failed`, `error`, `notApplicable` (else 400); empty `context.name` → 400; unknown
  commit → 404 `TF401175: The commit <sha> does not exist.`; the record's context is `context.name` exactly (the admin
  API reports it unchanged); `context.genre` is stored separately and echoed back in the response.
- **B-AZ7** Labels: list `{count, value:[{id,name,active}]}`; add `{name}` (empty → 400) returns the label;
  label ids are stable GUIDs `00000000-0000-4000-8000-<%012d>`; remove by name or id, missing → 404
  `The label <x> was not found on the pull request.`; delete → 204.
- **B-AZ8** PR statuses: body `{state, description, targetUrl, context{name,genre}, iterationId}`; invalid state →
  400 `Invalid status state: <s>`; `iterationId` outside 1..len(iterations) → 404 TF401181; stored with
  iteration 0 when omitted; 200 with status JSON; `GET` lists `{count,value}`.
- **B-AZ10** Azure required statuses are evaluated **only on PR statuses**: a required context `c` matches PR
  statuses with `name == c` or `genre/name == c`; the latest matching one must be `succeeded` and posted for
  iteration 0 (no iteration) or the PR's latest iteration. A success on an older iteration does not satisfy the
  policy after a new push (each push adds an iteration).

### Bitbucket Cloud (`/2.0`) (B-BB)

- **B-BB1** Routes under `/2.0/repositories/{workspace}/{slug}` (unknown repo → 404
  `Repository <w>/<s> not found`; unknown PR → 404 `Pull request not found`):

  | Route | Behavior |
  |---|---|
  | `GET /2.0/user` | 200 `{uuid, username, display_name, account_id}` |
  | `GET ` (repo) | repo JSON (`full_name, name, slug, uuid, mainbranch.name, links`) |
  | `GET …/pullrequests[/]` | `q` BBQL filter (B-BB2), `state` param (repeatable), `pagelen` default 10 max 50, `page`; default state OPEN when neither `state` param nor a `state` term; list lag applies |
  | `POST …/pullrequests[/]` | `{title, description, source{branch{name}}, destination{branch{name}}}`; no title → 400 `title: This field is required.`; missing branch → 400 `source: Branch not found` / `destination: Branch not found`; head contained in target → 400 `There are no changes to be pulled`; if an open PR for the pair exists it is **updated** (title/description) and returned with 200; else 201 + `Location` |
  | `GET …/pullrequests/{id}` | PR JSON |
  | `PUT …/pullrequests/{id}` | update title/description/destination; non-open → 400 `Only open pull requests can be updated.` |
  | `POST …/pullrequests/{id}/decline` | non-open → 400; else DECLINED (+`closed` webhook), 200 PR JSON |
  | `POST …/pullrequests/{id}/merge` | B-BB3 |
  | `GET …/pullrequests/{id}/merge/task-status/{task}` | `{task_status:"PENDING"}`, or `{task_status:"SUCCESS", merge_result:<PR JSON>}`, or 400 with the failure |
  | `GET …/commit/{revision}` | resolves short hashes; `{hash:<full sha>, message:<msg>+"\n", date, ...}` |
  | `POST …/commit/{rev}/statuses/build` | B-BB4 |
  | `GET …/commit/{rev}/statuses/build/{key}`, `GET …/commit/{rev}/statuses` | one status / paged list |

- **B-BB2** BBQL: terms `<field> <op> "<value>"` joined by `AND` (case-insensitive); ops `=`, `!=`, `~`
  (contains), `!~`; fields `source.branch.name`, `destination.branch.name`, `state`, `id`, `title`,
  `author.nickname`, `author.display_name`.
- **B-BB3** Merge body `{merge_strategy, message, close_source_branch}`; `merge_strategy` ∈ `merge_commit`
  (default), `squash`; `fast_forward` → 400; other → 400 `<x> is not a valid choice.`. An async merge already
  pending → 202 again with the same `Location`, no body. Merged → 400; declined → 400; conflicts → 400
  `You can't merge until you resolve all merge conflicts.`; missing required builds → 400
  `You can't merge until you have <n> successful builds.`. There is **no SHA guard** (merges whatever the source
  points to). If `AsyncMergeDelay > 0` or query `async=true`: record a task, answer **202 with an empty body** and
  `Location: <base>/2.0/repositories/<full>/pullrequests/<n>/merge/task-status/<task>`; the scheduler lands it
  after the delay. Otherwise land synchronously → 200 PR JSON.
- **B-BB4** Build status body `{key, state, name, url, description, refname}`: key required, ≤ 40 chars; state ∈
  `SUCCESSFUL`, `FAILED`, `INPROGRESS`, `STOPPED` (400 otherwise); upsert by (sha, key) → 201.
- **B-BB5** PR JSON: `id, title, description, state` (`OPEN`/`DECLINED`/`MERGED`), `author`,
  `source{branch{name}, commit{hash:<12-char short>}}`, `destination{...}` (same short hashes),
  `merge_commit{hash:<12-char short>}` when merged (the provider resolves short hashes through `GET commit`),
  `created_on, updated_on`, `links.html.href = <base>/<full>/pull-requests/<n>`, `close_source_branch`.
- **B-BB6** Bitbucket Cloud has no reopen API and no reopen webhook.

### Gitea and Forgejo (`/api/v1`) (B-GT)

- **B-GT1** `GET /api/v1/version` is unauthenticated: `{"version":"1.22.0"}` (Gitea) or
  `{"version":"9.0.0+gitea-1.22.0"}` (Forgejo). Unknown repo/PR/etc. → 404 `The target couldn't be found.`.

  | Route (`/api/v1/repos/{owner}/{repo}` …) | Behavior |
  |---|---|
  | `GET /api/v1/user` | `{id, login, full_name, email}` |
  | `GET ` (repo) | repo JSON |
  | `GET …/pulls` | `state` `open`/`closed` filter, anything else = all; `limit` default 30 max 50, `page`; `X-Total-Count` + Link; list lag applies |
  | `POST …/pulls` | `{title, head, base, body, labels:[ids]}`; missing branch → 404; head == base → 422 `Invalid PullRequest: There are no changes between the head and the base`; open PR exists → 409 `pull request already exists for these targets [...]`; 201 |
  | `GET …/pulls/{index}` | PR JSON |
  | `PATCH …/pulls/{index}` | empty `title`/`base` = unchanged; `body` replaces; `state` `open`/`closed`; changing state of a merged PR → 412 `cannot change state of this pull request, it was already merged`; **201** with PR JSON |
  | `GET …/pulls/{index}/merge` | 204 merged, else 404 with empty body |
  | `POST …/pulls/{index}/merge` | B-GT2 |
  | `GET`/`POST …/labels` | list: `limit` 30/50, `X-Total-Count`, **no Link header**; create always adds a new label (names not unique), color `^#?([0-9a-fA-F]{6}|[0-9a-fA-F]{3})$` else 422 `bad color code`; 201 |
  | `GET`/`POST …/issues/{index}/labels` | list; add `{labels:[id or name]}` (unknown ignored) → 200 all labels |
  | `DELETE …/issues/{index}/labels/{id}` | unknown id → 422 `label does not exist [id: <id>]`; 204 |
  | `POST …/statuses/{sha}` | B-GT3 |
  | `GET …/statuses/{sha}`, `GET …/commits/{ref}/statuses` | oldest first; `sort=recentupdate` or `highestindex` reverses |
  | `GET …/commits/{ref}/status` | combined: worst state; **200 with empty body** when there are no statuses |

- **B-GT2** Merge body `{Do, MergeTitleField, MergeMessageField, head_commit_id, force_merge}`: `Do` ∈ `merge`,
  `squash` (rebase variants → 405); message = `MergeTitleField` [+ `\n\n` + `MergeMessageField`] or the B-MSG
  default; already merged → 405 `Pull request has already been merged`; closed → 404; mergeability unknown or
  conflicts → 405 `Please try again later`; required statuses missing (unless `force_merge` by the repo owner) →
  405 `Not all required status checks successful`; `head_commit_id` ≠ head → 409 `head out of date`; conflict while
  landing → 409 `Merge conflicts`; success → **200 with empty body**. The SDKs report non-200 merges as "not
  merged", which the providers turn into errors.
- **B-GT3** Status body `{state, target_url, description, context}`: state ∈ `pending`, `success`, `error`,
  `failure`, `warning` (else 422); unknown commit → Forgejo 404, Gitea 500
  `CreateCommitStatus: GetCommit: object does not exist [id: <sha>, rel_path: ]`; each POST creates a new record;
  201.
- **B-GT4** PR JSON: `id, number, title, body, state` (`open`/`closed`), `merged, merged_at, closed_at,
  created_at, updated_at`, `mergeable` (known and no conflicts), `merge_commit_sha` (when merged), `user.login`,
  `labels`, `html_url`, `head{label:<source branch>, ref:"refs/pull/<n>/head", sha, repo_id, repo}`,
  `base{label:<target branch>, ref:<target branch>, sha, repo_id, repo}`.

### Bitbucket Data Center (`/rest/api/{1.0|latest}/projects/{project}/repos/{slug}`) (B-BBDC)

- **B-BBDC1** Both `1.0` and `latest` prefixes are served. Unknown repo → 404 with exception
  `com.atlassian.bitbucket.repository.NoSuchRepositoryException`; unknown PR → 404
  `com.atlassian.bitbucket.pull.NoSuchPullRequestException`.

  | Route | Behavior |
  |---|---|
  | `GET ` (repo) | repo JSON (`id, slug, name, project{key}, links.clone, archived`) |
  | `GET /pull-requests` | `state` (`OPEN` default, `DECLINED`, `MERGED`, `ALL`), `direction` (`INCOMING`/`OUTGOING`) with `at` (`refs/heads/x`), `order` (`NEWEST` default / `OLDEST`), `start`, `limit` (25 default, 1000 max); page `{size, limit, isLastPage, start, values, nextPageStart}`; list lag applies |
  | `POST /pull-requests` | `{title, description, fromRef{id}, toRef{id}}`; no title → 400; refs resolved (missing → 404/400 Bitbucket error); same branch → 409 `InvalidPullRequestTargetException`; open PR exists → 409 `DuplicatePullRequestException` with `existingPullRequest`; nothing to merge → 409 `EmptyPullRequestException`; 201 PR JSON |
  | `GET /pull-requests/{id}` | PR JSON |
  | `PUT /pull-requests/{id}` | requires `version`; mismatch → 409 `PullRequestOutOfDateException` with `currentVersion`, `expectedVersion`, `pullRequest`; updates title/description/toRef (retarget refreshes); version++ |
  | `POST /pull-requests/{id}/decline`, `…/reopen` | version from body or `?version=`; version checked first (409); then state (409 `IllegalPullRequestStateException`); 200 PR JSON |
  | `GET /pull-requests/{id}/merge` | `{canMerge, conflicted, outcome, vetoes}`; non-open → 409 |
  | `POST /pull-requests/{id}/merge` | B-BBDC2 |
  | `GET /pull-requests/{id}/activities` | newest first: `OPENED`, then `MERGED` (with `commit{id}`) or `DECLINED` |
  | `POST`/`GET /commits/{commit}/builds` | B-BBDC3 |
  | `POST`/`GET /rest/build-status/{1.0|latest}/commits/{commit}` | legacy builds (B-BBDC3) |

- **B-BBDC2** Merge body/query `{version, message, strategyId, autoSubject, autoMerge}`: `autoMerge` → 403;
  `strategyId` ∈ `no-ff` (default), `squash`; other known Bitbucket strategies → 400 `… not enabled`; unknown →
  400 `… not a valid merge strategy`; version mismatch → 409 out-of-date; not open → 409
  `IllegalPullRequestStateException` `Pull request <n> cannot be merged because it is <state>.`; conflicts → 409
  `PullRequestMergeVetoedException` `Merging the pull request has been vetoed.` with `conflicted:true`; missing
  required builds → 409 vetoed with `vetoes:[{summaryMessage:"Not all required builds are successful yet",
  detailedMessage}]`. Message: subject (B-MSG) [+ `\n\n` + message]; when `autoSubject` is `false` (bool or
  string) just the message. **No SHA guard.** Success → 200 PR JSON.
- **B-BBDC3** Builds: `POST /commits/{commit}/builds` body `{key, state, url, name, description, parent, ref,
  buildNumber, duration, testResults}`: key and url required; state ∈ `SUCCESSFUL`, `FAILED`, `INPROGRESS`,
  `CANCELLED`, `UNKNOWN`; field limit 255 chars (url 450, parent 1024); `ref` must start with `refs/`; upsert by
  (sha, key) → 204. Legacy `POST /rest/build-status/{v}/commits/{commit}`: state ∈ `SUCCESSFUL`, `FAILED`,
  `INPROGRESS`; commit must be a full 40-char SHA; stored as legacy in **every** repo containing the commit → 204.
- **B-BBDC4** PR JSON: `id, version, title, description` (omitted when empty), `state` (`OPEN`/`DECLINED`/
  `MERGED`), `open, closed, createdDate, updatedDate, closedDate` (ms), `author{user{name}}`,
  `fromRef`/`toRef` `{id:"refs/heads/<b>", displayId:<b>, latestCommit, repository{slug, project{key}, archived, ...}}`,
  `links.self[0].href`, `properties.mergeResult{outcome: CLEAN|UNKNOWN|CONFLICTED}` while open,
  `properties.mergeCommit{id, displayId:<11 chars>}` only when merged **and not squashed** (squash merges are
  read by the provider from the MERGED activity).
- **B-BBDC8** Required builds (protection): a required key `k` matches only non-legacy builds on the head SHA
  whose `parent` field equals `k` exactly (a build with key `k` but no `parent` does NOT match); the latest
  match by update time must be `SUCCESSFUL`. Legacy `/rest/build-status` entries never satisfy it. Missing →
  merge vetoed (B-BBDC2) with `detailedMessage` `Required builds without a successful build on the latest commit: <keys>`.

### Archived repositories (B-ARCH)

- **B-ARCH1** Admin `PUT /api/repos/{id}/archived` (`AdminClient.SetArchived`) sets or clears the flag. Only
  github, gitlab, gitea, forgejo and bitbucketdatacenter model archiving; other providers → 400
  `archiving is not modelled for <provider>`. Archiving (`true`) a Bitbucket DC repository that has an open PR →
  409 `cannot archive repository because it has open pull requests` (flag unchanged). Unarchiving is always
  allowed. Success → 204. `RepoInfo.Archived` and the provider repo JSON field `archived` (GitHub, GitLab,
  Gitea/Forgejo, Bitbucket DC) report it.
- **B-ARCH2** GitHub: every non-GET REST route of `/api/v3` (not the JWT app routes) whose `{owner}/{repo}`
  path names an archived repository answers, after authentication and rate limiting, 403 GitHub error
  `Repository was archived so is read-only.` — this includes closing (PATCH) and merging a PR, creating PRs,
  labels and statuses. GET routes keep working.
- **B-ARCH3** GitLab: every non-GET route of `/api/v4` on an archived project answers (after auth): path ending
  in `/merge` → 401 `{"message":"401 Unauthorized"}`; any other → 403 `{"message":"403 Forbidden"}` (closing an
  MR included). The project lookup runs first (unknown project → its usual 404).
- **B-ARCH4** Gitea/Forgejo: only `POST …/pulls` (create) and `POST …/pulls/{index}/merge` are refused on an
  archived repo: 423 provider error `<Repository <id>:<fullName>> is archived`. `PATCH …/pulls/{index}`
  (including closing) still works.
- **B-ARCH5** Bitbucket DC: creating a PR in an archived repository → 409 error with message
  `The target repository is archived.` (no exceptionName), checked in the same critical section that would
  create it; reopening a PR of an archived repository → the same 409, checked before the version check.
- **B-ARCH6** Git smart HTTP: a receive-pack request (`/git-receive-pack`, or `info/refs?service=git-receive-pack`)
  to an archived repository, after authentication and repository lookup, → 403 `repository is archived`
  (text). Upload-pack (clone/fetch) is still served.
- **B-ARCH7** Resulting provider behaviour the tests check: GitHub and GitLab providers' `Close` fails
  (`Repository was archived so is read-only` / `403`), `Merge` fails, and `Get` reports the still-open server PR
  as closed (it reports it open again after unarchiving); Gitea/Forgejo `Merge` fails, `Get` reports open, and
  `Close` succeeds (server state `closed`); Bitbucket DC `Create` fails with an error containing
  `repository is archived`.

### Git smart HTTP (B-GIT)

- **B-GIT1** Repository path from the URL prefix (trailing `.git` optional): Azure `<org>/<project>/_git/<name>`;
  Bitbucket DC `scm/<KEY>/<slug>`; others `<owner>/<name>` (owner may contain `/` for GitLab, split at the last
  `/`). Requests are served by `git http-backend` (`GIT_PROJECT_ROOT=<DataDir>`, `GIT_HTTP_EXPORT_ALL=1`,
  `REMOTE_USER=<principal>`), relative path under DataDir. Notes refs are fetchable.
- **B-GIT2** For `git-receive-pack`, the server snapshots refs before and after under the repo's git mutex and
  processes the changes (B-REF) with pusher = principal name (synchronously, before responding is complete).

### Webhooks (B-WH)

- **B-WH1** `AddWebhook` assigns the next subscription ID and stores it; deliveries go to subscriptions whose
  provider matches and whose `Repo` is empty or equals the repo fullName (case-insensitive).
- **B-WH2** Each delivery: payload and headers are built synchronously at event time; delivery happens
  asynchronously after `WebhookDelay`; with probability `WebhookDropRate` it is recorded with `Dropped: true` and
  not sent. Otherwise POST with a 15s timeout, Content-Type `application/json`, recording `StatusCode` or `Error`.
  The log keeps the newest 2000 deliveries; `WebhookDeliveries()` returns copies. Each delivery has a unique ID.
- **B-WH3** Headers (secret-dependent ones only when `Secret` is set; HMACs are over the raw body):

  | Provider | Headers |
  |---|---|
  | github | `X-Github-Event` (`push`/`pull_request`), `X-Github-Delivery`, `X-Github-Hook-Id`, `X-Github-Hook-Installation-Target-Type: repository`, `User-Agent: GitHub-Hookshot/scmserver`, `X-Hub-Signature-256: sha256=<hex>`, `X-Hub-Signature: sha1=<hex>` |
  | gitlab | `X-Gitlab-Event` (`Push Hook`/`Merge Request Hook`), `X-Gitlab-Event-Uuid`, `X-Gitlab-Webhook-Uuid`, `X-Gitlab-Instance`, `User-Agent: GitLab/17.5.0`, `X-Gitlab-Token: <secret>` |
  | gitea | for prefixes `X-Gitea`, `X-Gogs`: `-Delivery`, `-Event` (`push`/`pull_request`), `-Event-Type`, `-Signature` (sha256 hex); plus `X-Hub-Signature`, `X-Hub-Signature-256`, raw non-canonical keys `X-GitHub-Delivery`, `X-GitHub-Event`, `X-GitHub-Event-Type`; `User-Agent: Go-http-client/1.1` |
  | forgejo | same as gitea plus the `X-Forgejo` prefix |
  | bitbucket | `X-Event-Key` (`repo:push`, `pullrequest:created`, `pullrequest:rejected`, `pullrequest:fulfilled`), `X-Hook-Uuid: {<guid>}`, `X-Request-Uuid`, `X-Attempt-Number: 1`, `User-Agent: Bitbucket-Webhooks/2.0`, `X-Hub-Signature: sha256=<hex>` |
  | azuredevops | `Content-Type: application/json; charset=utf-8`, `X-Vss-Activityid`, `X-Vss-Subscriptionid`, `Authorization: Basic base64("scmserver:"+secret)` |
  | bitbucketdatacenter | `X-Event-Key` (`repo:refs_changed`, `pr:opened`, `pr:declined`, `pr:merged`), `X-Request-ID`, `X-Hub-Signature: sha256=<hex>` |

  These make the promoter's `webhookreceiver.DetectProvider` classify github/gitea/forgejo as GitHub, gitlab as
  GitLab, bitbucket as Bitbucket Cloud (`X-Hook-Uuid`), bitbucketdatacenter as Bitbucket DC (`X-Event-Key`
  without `X-Hook-Uuid`), azuredevops by body.
- **B-WH4** Push events: one delivery per changed `refs/heads/*` or `refs/tags/*` ref (sorted by ref), with up to
  20 commits from `git log <before>..<after>`. `WebhookDelivery.Event = "push"`, `Ref`, `Before`, `After`
  (zero SHA for create/delete). Payload paths the tests check:

  | Provider | Payload |
  |---|---|
  | github, gitea, forgejo | GitHub push: `ref`, `before`, `after`, `repository{full_name, ...}`, `pusher`, `commits`, `head_commit` |
  | gitlab | `object_kind:"push"`, `ref`, `before`, `after`, `checkout_sha`, `project{path_with_namespace}`, `commits` |
  | azuredevops | `eventType:"git.push"`, `publisherId:"tfs"`, `resource.refUpdates[0]{name, oldObjectId, newObjectId}`, `resource.repository{id,name,project}` |
  | bitbucket | `push.changes[0]{old{name, target{hash}}, new{name:<short branch>, target{hash}}}` (`old`/`new` null on create/delete), `repository{full_name}` |
  | bitbucketdatacenter | `eventKey:"repo:refs_changed"`, `date`, `changes[0]{refId, fromHash, toHash, type: ADD|UPDATE|DELETE, ref{id, displayId}}`, `repository{slug, project{key}}`, ≤5 `commits`, `toCommit` |

- **B-WH5** A merge that moves the target branch emits a push delivery for that ref.
- **B-WH6** Pull request events (on open, close, reopen, merge from any path: API, admin action, push that
  settles a PR, Azure completion). The delivery log records `Event: "pull_request"`, `Action` ∈ `opened`,
  `closed`, `reopened`, `merged`, `Number`. Per provider (merged PR appears in exactly one event):

  | Provider | Event selector | Action field / values (open, close, reopen, merge) | id path | repo path | merged marker |
  |---|---|---|---|---|---|
  | github, gitea, forgejo | `X-Github-Event` / `X-Gitea-Event` / `X-Forgejo-Event` = `pull_request` | body `action`: opened, closed, reopened, closed | `pull_request.number` (also top-level `number`) | `repository.full_name` | `pull_request.merged` = true |
  | gitlab | `X-Gitlab-Event: Merge Request Hook` | `object_attributes.action`: open, close, reopen, merge | `object_attributes.iid` | `project.path_with_namespace` | `object_attributes.state` = merged |
  | azuredevops | body `eventType` prefix `git.pullrequest.` | created, updated, updated, updated | `resource.pullRequestId` | `resource.repository.name` (repo name) | `resource.status` = completed |
  | bitbucket | `X-Event-Key` | pullrequest:created, pullrequest:rejected, —, pullrequest:fulfilled | `pullrequest.id` | `repository.full_name` | `pullrequest.state` = MERGED |
  | bitbucketdatacenter | `X-Event-Key` | pr:opened, pr:declined, —, pr:merged | `pullRequest.id` | `pullRequest.toRef.repository.slug` | `pullRequest.state` = MERGED |

  Providers without a reopen event record and send nothing for a reopen.

## Errors

- **E1** Error strings quoted in Behavior are normative where tests match them (substring match): e.g.
  `does not descend`, `invalid path regexp`, `not open`, `400 Bad Request` (AdminClient format),
  `503 Service unavailable` (go-github rendering of a GitHub error with that message),
  `Required status check "promoter-gate" is expected.`, `rate limit`, `401`, `Authentication failed`.
- **E2** Provider handlers MUST answer with provider-native error bodies (B-ERR1) so each SDK surfaces the
  status and message (and so `IsNotFound`-style checks in the providers work for 404s).

## Literals

- **L1** Zero SHA `0000000000000000000000000000000000000000`; default branch `main`; default commit author
  `scmserver <scmserver@example.com>`; Init README content `# <name>\n`, message `Initial commit`.
- **L2** Generated CA common name (in New) `scmserver test CA`; Organization `gitops-promoter test SCM server`.
- **L3** GitHub installation principal `promoter-app[bot]`; app slug `promoter-app`; installation token format
  `ghs_` + 40 lowercase hex.
- **L4** API prefixes: GitHub `/api/v3`, GitLab `/api/v4`, Gitea/Forgejo `/api/v1`, Bitbucket Cloud `/2.0`,
  Bitbucket DC `/rest/api/{1.0,latest}` and `/rest/build-status/{1.0,latest}`, Azure `/{org}/...`.

## State and Concurrency

- **S1** All server state is in memory (plus the bare repos on disk) behind a store mutex; every exported method
  and HTTP handler is safe for concurrent use. Git operations that read-modify-write refs of one repo
  (refresh, merge, receive-pack, admin commit/branch) are serialized by a per-repo git mutex; PR state changes
  that depend on git results are committed under the store mutex so concurrent merges of one PR land exactly once.
- **S2** Webhook deliveries run on goroutines tracked so `Shutdown` waits for them. The scheduler runs every 20ms.
- **S3** Time comes from a single `now()` source (wall clock) so behavior delays are measured consistently.
- **S4** Address accessors (`AdminURL`, `Addr`, `Domain`, and anything else that reads listener state) are
  called from `Start`, from webhook delivery and from handlers. They MUST NOT be called while the caller
  already holds the lock they take (Go mutexes are not reentrant): either give listener state its own lock
  and never call an accessor while holding it or the store mutex, or compute addresses before locking.

## Side Effects

- **X1** Creates/removes directories under DataDir; spawns `git` subprocesses (`init`, `hash-object`,
  `mktree`/`update-index`, `commit-tree`, `update-ref`, `merge-tree`, `notes`, `rev-list`, `log`,
  `http-backend`, …); binds TCP listeners; sends outbound HTTP POSTs to webhook URLs.

## Examples

- **EX1** Admin seed: CreateRepo(gitea, admin-org/seeded) → Branches empty; Commit(main, Files, Notes
  `{"hydrator.metadata": ...}`) → Before = zero SHA; Commit(orphan on `environment/development-next`); SetBranch
  `environment/development` → orphan; SetBranch back to the first commit without Force → error containing
  `does not descend`; with Force → ok; `Repo().Branches` = all three; cloning
  `https://oauth2:<token>@<domain>/admin-org/seeded.git` and fetching `refs/notes/*` shows the note.
- **EX2** Out-of-band: `set-labels [a b]` → Labels `[a b]`; `hide` → provider FindOpen finds nothing; `show`;
  `merge` → State `merged`, provider Get reports merged with MergedTargetSHA = MergeCommitSHA; `delete` →
  provider Get reports not found, admin list empty.
- **EX3** Azure completion: a raw `PATCH …/pullRequests/<id>` with `{"status":"completed","lastMergeSourceCommit":{"commitId":<head>}}`
  → 200 with PR `status: active`; the PR stays `active` with `CompletionQueued` (and is reported open, and as the
  open PR, by the provider) until ≈CompletionDelay, then `merged` with
  `MergedAt − CompletionRequestedAt ≥ CompletionDelay` and a target tip ≠ the preview merge SHA. The promoter's
  Azure provider `Merge` waits for the queued completion and returns the merge commit (= new target tip); with
  `AzureAsyncCompletionFailures` a completion that fails later (conflict) makes it return an error containing
  `could not be completed` and `merge conflicts` while the server PR stays active with `CompletionFailure` set
  and `CompletionQueued` false.
- **EX4** Push settles PR: SetBranch(target → PR head) → non-Azure PR `merged` with MergeCommitSHA = head;
  GitHub subscribers see `opened` and `closed` (merged=true) pull_request events. A hand-made `--no-ff` merge
  pushed over git → MergeCommitSHA = that merge commit.

## Freedom

- Internal structure: file split, unexported types/helpers, how git objects are written (plumbing vs worktree),
  how JWTs are verified (hand-rolled RS256 vs library — but no new module dependencies may be added).
- Exact values of IDs/UUIDs, delivery IDs, user IDs, timestamps, and extra JSON fields not read by any client.
- The exact text of validation messages not listed in Behavior/E1, as long as the status code and the provider's
  error envelope are right.
- Ordering of concurrent webhook deliveries.

## Notes

- The tests start one server for the whole suite (`New(ctx, Options{})`), write `CAPEM()` to a file used via
  `SSL_CERT_FILE`, register token `contract-test-token` for every provider, create a fresh repo per test
  (Bitbucket DC owner `ORG_<n>`, Azure project `project-<n>`), and drive each provider through
  `internal/scms/<provider>` built from `ScmProvider`/`GitRepository` objects whose domain is `Domain(p)`
  (GitHub uses App auth: `RegisterGitHubApp` with the suite's RSA key and installation for the repo owner; the
  provider then exchanges a JWT for an installation token). Reading those providers is the best guide to which
  request shapes and response fields are needed.
- Contract scenarios per provider: create → find open → get (open) → update → merge (retried with Eventually
  until mergeable) → get (merged, MergedTargetSHA) ; close; not-found get; labels (github, gitlab, azure,
  gitea, forgejo) and label rejection (bitbucket, bitbucketdatacenter — providers without PR labels); git clone /
  fetch / push over smart HTTP with the provider's `gitauth` credentials; commit statuses reaching the native
  success state (GitHub check run `completed`/`success`, GitLab `success`, Azure `succeeded`, Bitbucket
  `SUCCESSFUL`, Gitea/Forgejo `success`); FindOpen of the oldest PR when 60 newer open PRs (other source
  branches, same target) exist, so list pagination (B-ERR4 and the per-provider page sizes) must be served
  correctly for every provider.
- Held-out helpers in `quirks_test.go` (package `scmserver_test`): `forkFixture(ctx, parent *fixture) *fixture`
  (CreateRepo with `ForkOf` and the parent's owner, name `<parent>-fork`), `githubGet(ctx, path string) (int, []byte)`
  and `githubListPullNumbers(ctx, fullName, query string) []string`.
