package github

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v93/github"
	"golang.org/x/sync/singleflight"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

const (
	// githubAppPrivateKeySecretKey is the Secret data key holding the App's PEM private key.
	githubAppPrivateKeySecretKey = "githubAppPrivateKey"
	// defaultInstallationHitCacheTTL is how long a resolved installation ID is served from the cache.
	defaultInstallationHitCacheTTL = 30 * time.Minute
	// defaultInstallationMissCacheTTL is how long "app not installed" is served from the cache.
	defaultInstallationMissCacheTTL = 1 * time.Minute
	// defaultFindInstallationTimeout bounds one whole installation lookup.
	defaultFindInstallationTimeout = time.Minute
)

// Package-level vars (not consts) so tests can shorten them.
var (
	installationHitCacheTTL  = defaultInstallationHitCacheTTL
	installationMissCacheTTL = defaultInstallationMissCacheTTL
	findInstallationTimeout  = defaultFindInstallationTimeout
)

// GitAuthenticationProvider implements scms.GitOperationsProvider for GitHub.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	transport   *ghinstallation.Transport
}

var _ scms.GitOperationsProvider = GitAuthenticationProvider{}

// NewGithubGitAuthenticationProvider creates a GitAuthenticationProvider authenticated as the GitHub App
// installation that covers the owner of the GitRepository at repoRef.
func NewGithubGitAuthenticationProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret, repoRef client.ObjectKey) (GitAuthenticationProvider, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, k8sClient, repoRef)
	if err != nil {
		return GitAuthenticationProvider{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if gitRepo == nil {
		return GitAuthenticationProvider{}, fmt.Errorf("failed to get GitRepository: %w", errors.New("GitRepository not found"))
	}

	owner, _ := repoOwnerAndName(gitRepo)
	_, transport, err := GetClient(ctx, scmProvider, *secret, owner)
	if err != nil {
		return GitAuthenticationProvider{}, fmt.Errorf("failed to create GitHub client: %w", err)
	}

	if domain := providerDomain(scmProvider); domain != "" {
		_, baseURL, _ := getUrls(domain)
		transport.BaseURL = baseURL
	}

	return GitAuthenticationProvider{
		scmProvider: scmProvider,
		transport:   transport,
	}, nil
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of the repository.
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string {
	owner, name := repoOwnerAndName(&gitRepository)
	if domain := providerDomain(gh.scmProvider); domain != "" {
		return fmt.Sprintf("https://%s/%s/%s.git", domain, owner, name)
	}
	return fmt.Sprintf("https://github.com/%s/%s.git", owner, name)
}

// GetToken returns the installation access token.
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if gh.transport == nil {
		return "", fmt.Errorf("failed to get GitHub token for provider \"%s\": %w", providerName(gh.scmProvider), errors.New("no installation transport"))
	}
	token, err := gh.transport.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get GitHub token for provider \"%s\": %w", providerName(gh.scmProvider), err)
	}
	return token, nil
}

// GetUser returns the git user name used with installation tokens.
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// GetClient returns an installation-authenticated go-github client for org plus the installation
// transport used for git and generic HTTP.
func GetClient(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*github.Client, *ghinstallation.Transport, error) {
	spec := githubSpec(scmProvider)
	if spec == nil {
		return nil, nil, fmt.Errorf("scmProvider \"%s\" has no GitHub configuration", providerName(scmProvider))
	}

	appTransport, err := ghinstallation.NewAppsTransport(http.DefaultTransport, spec.AppID, secret.Data[githubAppPrivateKeySecretKey])
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub installation transport: %w", err)
	}

	if spec.InstallationID != 0 {
		return getInstallationClient(scmProvider, secret, spec.InstallationID)
	}

	enterprise, baseURL, uploadURL := getUrls(spec.Domain)
	var lookupClient *github.Client
	if enterprise {
		appTransport.BaseURL = baseURL
		lookupClient, err = github.NewClient(
			github.WithHTTPClient(&http.Client{Transport: appTransport}),
			github.WithEnterpriseURLs(baseURL, uploadURL),
		)
	} else {
		lookupClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: appTransport}))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub app client: %w", err)
	}

	id, err := resolveInstallationID(ctx, lookupClient, scmProvider, org)
	if err != nil {
		return nil, nil, err
	}

	return getInstallationClient(scmProvider, secret, id)
}

// resetInstallationCachesForTest clears all package caches and restores the TTL/timeout vars.
func resetInstallationCachesForTest() {
	installationCacheMu.Lock()
	installationCache = make(map[installationKey]cachedInstallation)
	installationCacheMu.Unlock()

	clientCacheMu.Lock()
	clientCache = make(map[clientCacheKey]clientCacheClients)
	clientCacheMu.Unlock()

	findInstallationGroup = singleflight.Group{}

	installationHitCacheTTL = defaultInstallationHitCacheTTL
	installationMissCacheTTL = defaultInstallationMissCacheTTL
	findInstallationTimeout = defaultFindInstallationTimeout
}

// clientCacheKey identifies an installation client.
type clientCacheKey struct {
	domain           string
	privKeyHash      [32]byte
	appID, installID int64
}

// clientCacheClients holds a cached installation client and its transport.
type clientCacheClients struct {
	itr *ghinstallation.Transport
	gh  *github.Client
}

var (
	clientCacheMu sync.Mutex
	clientCache   = make(map[clientCacheKey]clientCacheClients)
)

// newTransport returns the (cached) installation client and transport.
func newTransport(domain string, appID, installationID int64, privateKey []byte) (*github.Client, *ghinstallation.Transport, error) {
	key := clientCacheKey{
		domain:      domain,
		privKeyHash: sha256.Sum256(privateKey),
		appID:       appID,
		installID:   installationID,
	}

	clientCacheMu.Lock()
	defer clientCacheMu.Unlock()

	if cached, ok := clientCache[key]; ok {
		return cached.gh, cached.itr, nil
	}

	itr, err := ghinstallation.New(http.DefaultTransport, appID, installationID, privateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create github app %d installation %d transport: %w", appID, installationID, err)
	}

	enterprise, baseURL, uploadURL := getUrls(domain)
	var ghClient *github.Client
	if enterprise {
		itr.BaseURL = baseURL
		ghClient, err = github.NewClient(
			github.WithHTTPClient(&http.Client{Transport: itr}),
			github.WithEnterpriseURLs(baseURL, uploadURL),
		)
	} else {
		ghClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: itr}))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create github app %d installation %d client: %w", appID, installationID, err)
	}

	clientCache[key] = clientCacheClients{itr: itr, gh: ghClient}
	return ghClient, itr, nil
}

// getInstallationClient returns the installation client for installation id.
func getInstallationClient(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, id int64) (*github.Client, *ghinstallation.Transport, error) {
	if id <= 0 {
		return nil, nil, fmt.Errorf("installation ID is required for scmProvider \"%s\"", providerName(scmProvider))
	}
	spec := githubSpec(scmProvider)
	if spec == nil {
		return nil, nil, fmt.Errorf("scmProvider \"%s\" has no GitHub configuration", providerName(scmProvider))
	}
	return newTransport(spec.Domain, spec.AppID, id, secret.Data[githubAppPrivateKeySecretKey])
}

// getUrls returns whether domain designates GitHub Enterprise and its API and upload URLs.
func getUrls(domain string) (enterprise bool, baseUrl, uploadUrl string) {
	if domain == "" {
		return false, "", ""
	}
	return true, "https://" + domain + "/api/v3", "https://" + domain + "/api/uploads"
}

// installationKey identifies a cached installation lookup.
type installationKey struct {
	domain string
	owner  string // lower-cased
	appID  int64
}

func newInstallationKey(scmProvider v1alpha1.GenericScmProvider, owner string) installationKey {
	key := installationKey{owner: strings.ToLower(owner)}
	if spec := githubSpec(scmProvider); spec != nil {
		key.domain = spec.Domain
		key.appID = spec.AppID
	}
	return key
}

// flightKey is the singleflight key "<domain>/<appID>/<owner>".
func (k installationKey) flightKey() string {
	return k.domain + "/" + strconv.FormatInt(k.appID, 10) + "/" + k.owner
}

// cachedInstallation is an installation cache entry. id 0 means the app is not installed on the account.
type cachedInstallation struct {
	fetched time.Time
	id      int64
}

var (
	installationCache     = make(map[installationKey]cachedInstallation)
	installationCacheMu   sync.RWMutex
	findInstallationGroup singleflight.Group
)

// lookupCachedInstallationID returns (id, true, nil) for a fresh hit, (0, true, err) for a fresh miss and
// (0, false, nil) when there is no usable entry. Expired entries are kept.
func lookupCachedInstallationID(key installationKey, now time.Time) (int64, bool, error) {
	installationCacheMu.RLock()
	entry, ok := installationCache[key]
	installationCacheMu.RUnlock()
	if !ok {
		return 0, false, nil
	}

	age := now.Sub(entry.fetched)
	if entry.id != 0 {
		if age < installationHitCacheTTL {
			return entry.id, true, nil
		}
		return 0, false, nil
	}
	if age < installationMissCacheTTL {
		return 0, true, fmt.Errorf("installation of app %d not found for org: %s", key.appID, key.owner)
	}
	return 0, false, nil
}

// storeInstallation records a successful lookup result.
func storeInstallation(key installationKey, id int64) {
	installationCacheMu.Lock()
	defer installationCacheMu.Unlock()
	installationCache[key] = cachedInstallation{fetched: time.Now(), id: id}
}

// findInstallation looks up the App's installation on owner: the organization endpoint first, then, only on 404,
// the user endpoint. Successful results (including "not installed") are cached; errors are not.
func findInstallation(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, owner string) (int64, error) {
	var appID int64
	if spec := githubSpec(scmProvider); spec != nil {
		appID = spec.AppID
	}

	lookupCtx, cancel := context.WithTimeout(ctx, findInstallationTimeout)
	defer cancel()

	start := time.Now()
	installation, resp, err := client.Apps.GetOrganizationInstallation(lookupCtx, owner)
	recordInstallationCall(ctx, scmProvider, metrics.GitHubSCMProviderOperationGetOrgInstallation, resp, start)

	if err != nil && isNotFound(resp) {
		start = time.Now()
		installation, resp, err = client.Apps.GetUserInstallation(lookupCtx, owner)
		recordInstallationCall(ctx, scmProvider, metrics.GitHubSCMProviderOperationGetUserInstallation, resp, start)
		if err != nil && isNotFound(resp) {
			storeInstallation(newInstallationKey(scmProvider, owner), 0)
			return 0, nil
		}
	}
	if err != nil {
		return 0, fmt.Errorf("failed to get installation of app %d for %s: %w", appID, owner, err)
	}

	id := installation.GetID()
	storeInstallation(newInstallationKey(scmProvider, owner), id)
	return id, nil
}

// resolveInstallationID returns the installation ID for org, served from the cache when fresh and otherwise
// looked up once for all concurrent callers.
func resolveInstallationID(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, org string) (int64, error) {
	key := newInstallationKey(scmProvider, org)

	if id, ok, err := lookupCachedInstallationID(key, time.Now()); ok {
		return id, err
	}

	_, err, _ := findInstallationGroup.Do(key.flightKey(), func() (any, error) {
		return findInstallation(ctx, client, scmProvider, org)
	})
	if err != nil {
		return 0, err //nolint:wrapcheck // findInstallation returns a descriptive error
	}

	if id, ok, err := lookupCachedInstallationID(key, time.Now()); ok {
		return id, err
	}
	return 0, fmt.Errorf("installation of app %d not found for org: %s", key.appID, org)
}

// recordInstallationCall records an installation lookup call. The rate limit is never recorded, because the App
// JWT budget must not overwrite installation-token gauges.
func recordInstallationCall(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, op metrics.GitHubSCMProviderOperation, resp *github.Response, start time.Time) {
	statusCode := http.StatusInternalServerError
	if resp != nil && resp.Response != nil {
		statusCode = resp.StatusCode
	}
	metrics.RecordSCMCall(ctx, scmProvider, metrics.SCMAPIProvider, op, statusCode, time.Since(start), nil)
	log.FromContext(ctx).V(4).Info("GitHub installation lookup", "operation", string(op), "statusCode", statusCode)
}

// isNotFound reports whether resp is a 404 response.
func isNotFound(resp *github.Response) bool {
	return resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound
}

// githubSpec returns the GitHub configuration of scmProvider, or nil.
func githubSpec(scmProvider v1alpha1.GenericScmProvider) *v1alpha1.GitHub {
	if scmProvider == nil {
		return nil
	}
	spec := scmProvider.GetSpec()
	if spec == nil {
		return nil
	}
	return spec.GitHub
}

// providerDomain returns the GitHub Enterprise domain of scmProvider, or "".
func providerDomain(scmProvider v1alpha1.GenericScmProvider) string {
	if spec := githubSpec(scmProvider); spec != nil {
		return spec.Domain
	}
	return ""
}

// providerName returns the name of scmProvider, or "".
func providerName(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	return scmProvider.GetName()
}

// repoOwnerAndName returns the GitHub owner and name of gitRepo.
func repoOwnerAndName(gitRepo *v1alpha1.GitRepository) (owner, name string) {
	if gitRepo == nil || gitRepo.Spec.GitHub == nil {
		return "", ""
	}
	return gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name
}
