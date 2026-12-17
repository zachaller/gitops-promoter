package github

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v93/github"
	"golang.org/x/sync/singleflight"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// NewGithubGitAuthenticationProvider returns a GitHub git authentication provider for the repository at repoRef.
func NewGithubGitAuthenticationProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret, repoRef client.ObjectKey) (GitAuthenticationProvider, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, k8sClient, repoRef)
	if err != nil {
		return GitAuthenticationProvider{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if secret == nil {
		return GitAuthenticationProvider{}, errors.New("secret is required for GitHub authentication")
	}
	if gitRepo.Spec.GitHub == nil {
		return GitAuthenticationProvider{}, fmt.Errorf("GitRepository %q has no GitHub configuration", repoRef.String())
	}

	_, transport, err := GetClient(ctx, scmProvider, *secret, gitRepo.Spec.GitHub.Owner)
	if err != nil {
		return GitAuthenticationProvider{}, fmt.Errorf("failed to create GitHub client: %w", err)
	}
	setTransportBaseURL(scmProvider, transport)

	return GitAuthenticationProvider{
		scmProvider: scmProvider,
		transport:   transport,
	}, nil
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of the repository.
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string {
	if gitRepository.Spec.GitHub == nil {
		return ""
	}
	host := "github.com"
	if domain := githubDomain(gh.scmProvider); domain != "" {
		host = domain
	}
	return fmt.Sprintf("https://%s/%s/%s.git", host, gitRepository.Spec.GitHub.Owner, gitRepository.Spec.GitHub.Name)
}

// GetToken returns the installation access token.
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if gh.transport == nil {
		return "", fmt.Errorf("failed to get GitHub token for provider %q: no installation transport", providerName(gh.scmProvider))
	}
	token, err := gh.transport.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get GitHub token for provider %q: %w", providerName(gh.scmProvider), err)
	}
	return token, nil
}

// GetUser returns the git user name used with installation tokens.
func (gh GitAuthenticationProvider) GetUser(_ context.Context) (string, error) {
	return "git", nil
}

// GetClient returns an installation-authenticated go-github client for org plus the installation
// transport used for git and generic HTTP.
func GetClient(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*github.Client, *ghinstallation.Transport, error) {
	ghSpec, err := githubSpec(scmProvider)
	if err != nil {
		return nil, nil, err
	}

	if ghSpec.InstallationID != 0 {
		return getInstallationClient(scmProvider, secret, ghSpec.InstallationID)
	}

	appTransport, err := ghinstallation.NewAppsTransport(http.DefaultTransport, ghSpec.AppID, secret.Data[githubAppPrivateKeySecretKey])
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub installation transport: %w", err)
	}

	enterprise, baseURL, uploadURL := getUrls(ghSpec.Domain)
	opts := []github.ClientOptionsFunc{github.WithHTTPClient(&http.Client{Transport: appTransport})}
	if enterprise {
		appTransport.BaseURL = baseURL
		opts = append(opts, github.WithEnterpriseURLs(baseURL, uploadURL))
	}
	appClient, err := github.NewClient(opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub app client: %w", err)
	}

	id, err := resolveInstallationID(ctx, appClient, scmProvider, org)
	if err != nil {
		return nil, nil, err
	}
	return getInstallationClient(scmProvider, secret, id)
}

// clientCacheKey identifies an installation client.
type clientCacheKey struct {
	domain           string
	privKeyHash      [32]byte
	appID, installID int64
}

// clientCacheClients is a cached installation client and its transport.
type clientCacheClients struct {
	itr *ghinstallation.Transport
	gh  *github.Client
}

var (
	clientCacheMu sync.Mutex
	clientCache   = make(map[clientCacheKey]clientCacheClients)
)

// newTransport returns the (cached) installation client and transport for the given installation.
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
	opts := []github.ClientOptionsFunc{github.WithHTTPClient(&http.Client{Transport: itr})}
	if enterprise {
		itr.BaseURL = baseURL
		opts = append(opts, github.WithEnterpriseURLs(baseURL, uploadURL))
	}
	ghClient, err := github.NewClient(opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("create github app %d installation %d client: %w", appID, installationID, err)
	}

	clientCache[key] = clientCacheClients{itr: itr, gh: ghClient}
	return ghClient, itr, nil
}

// getInstallationClient returns the installation client for id.
func getInstallationClient(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, id int64) (*github.Client, *ghinstallation.Transport, error) {
	if id <= 0 {
		return nil, nil, fmt.Errorf("installation ID is required for scmProvider %q", providerName(scmProvider))
	}
	ghSpec, err := githubSpec(scmProvider)
	if err != nil {
		return nil, nil, err
	}
	return newTransport(ghSpec.Domain, ghSpec.AppID, id, secret.Data[githubAppPrivateKeySecretKey])
}

// getUrls returns whether domain names a GitHub Enterprise Server and its API and upload URLs.
func getUrls(domain string) (enterprise bool, baseUrl, uploadUrl string) {
	if domain == "" {
		return false, "", ""
	}
	return true, fmt.Sprintf("https://%s/api/v3", domain), fmt.Sprintf("https://%s/api/uploads", domain)
}

// installationKey identifies a cached installation lookup.
type installationKey struct {
	domain string
	owner  string // lower-cased
	appID  int64
}

func newInstallationKey(scmProvider v1alpha1.GenericScmProvider, owner string) installationKey {
	key := installationKey{owner: strings.ToLower(owner)}
	if ghSpec, err := githubSpec(scmProvider); err == nil {
		key.domain = ghSpec.Domain
		key.appID = ghSpec.AppID
	}
	return key
}

// flightKey is the singleflight key of the lookup: "<domain>/<appID>/<owner>".
func (k installationKey) flightKey() string {
	return fmt.Sprintf("%s/%d/%s", k.domain, k.appID, k.owner)
}

// cachedInstallation is a cached installation lookup result. id 0 means the app is not installed.
type cachedInstallation struct {
	fetched time.Time
	id      int64
}

var (
	installationCache     = make(map[installationKey]cachedInstallation)
	installationCacheMu   sync.RWMutex
	findInstallationGroup singleflight.Group
)

// lookupCachedInstallationID returns the cached installation ID for key. The bool reports whether
// the cache answered; a fresh miss answers with a not-found error.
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

// storeInstallation stores a successful lookup result.
func storeInstallation(key installationKey, id int64) {
	installationCacheMu.Lock()
	defer installationCacheMu.Unlock()
	installationCache[key] = cachedInstallation{fetched: time.Now(), id: id}
}

// findInstallation looks up the app's installation on the owner's organization, falling back to the
// user account when the organization lookup answers 404. Successful results (including "not
// installed") are cached.
func findInstallation(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, owner string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, findInstallationTimeout)
	defer cancel()

	key := newInstallationKey(scmProvider, owner)

	start := time.Now()
	installation, resp, err := client.Apps.GetOrganizationInstallation(ctx, owner)
	metrics.RecordSCMCall(ctx, scmProvider, metrics.SCMAPIProvider, metrics.GitHubSCMProviderOperationGetOrgInstallation, responseCode(resp), time.Since(start), nil)

	if err != nil && isNotFound(resp) {
		start = time.Now()
		installation, resp, err = client.Apps.GetUserInstallation(ctx, owner)
		metrics.RecordSCMCall(ctx, scmProvider, metrics.SCMAPIProvider, metrics.GitHubSCMProviderOperationGetUserInstallation, responseCode(resp), time.Since(start), nil)
	}

	var id int64
	switch {
	case err != nil && isNotFound(resp):
		id = 0
	case err != nil:
		return 0, fmt.Errorf("failed to get installation of app %d for %s: %w", key.appID, owner, err)
	default:
		id = installation.GetID()
	}

	storeInstallation(key, id)
	return id, nil
}

// resolveInstallationID resolves the app's installation ID for org through the cache, coalescing
// concurrent lookups for the same key.
func resolveInstallationID(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, org string) (int64, error) {
	key := newInstallationKey(scmProvider, org)

	if id, ok, err := lookupCachedInstallationID(key, time.Now()); ok {
		return id, err
	}

	_, err, _ := findInstallationGroup.Do(key.flightKey(), func() (any, error) {
		return findInstallation(ctx, client, scmProvider, org)
	})
	if err != nil {
		return 0, err //nolint:wrapcheck // findInstallation returns descriptive errors
	}

	if id, ok, err := lookupCachedInstallationID(key, time.Now()); ok {
		return id, err
	}
	return 0, fmt.Errorf("installation of app %d not found for org: %s", key.appID, org)
}

// resetInstallationCachesForTest clears all caches and restores the TTL/timeout defaults.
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

// githubSpec returns the GitHub configuration of scmProvider.
func githubSpec(scmProvider v1alpha1.GenericScmProvider) (*v1alpha1.GitHub, error) {
	if scmProvider == nil || scmProvider.GetSpec() == nil || scmProvider.GetSpec().GitHub == nil {
		return nil, fmt.Errorf("scmProvider %q has no GitHub configuration", providerName(scmProvider))
	}
	return scmProvider.GetSpec().GitHub, nil
}

// githubDomain returns the configured GitHub Enterprise domain, or "".
func githubDomain(scmProvider v1alpha1.GenericScmProvider) string {
	ghSpec, err := githubSpec(scmProvider)
	if err != nil {
		return ""
	}
	return ghSpec.Domain
}

// setTransportBaseURL points the transport at the enterprise API when a domain is configured.
func setTransportBaseURL(scmProvider v1alpha1.GenericScmProvider, transport *ghinstallation.Transport) {
	if transport == nil {
		return
	}
	if enterprise, baseURL, _ := getUrls(githubDomain(scmProvider)); enterprise && transport.BaseURL != baseURL {
		transport.BaseURL = baseURL
	}
}

func providerName(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	return scmProvider.GetName()
}

// responseCode returns the response status code, or 500 when there is no response.
func responseCode(resp *github.Response) int {
	if resp == nil || resp.Response == nil {
		return http.StatusInternalServerError
	}
	return resp.StatusCode
}

func isNotFound(resp *github.Response) bool {
	return resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound
}
