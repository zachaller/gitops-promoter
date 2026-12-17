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
	// defaultInstallationHitCacheTTL is how long a found installation ID is served from the cache.
	defaultInstallationHitCacheTTL = 30 * time.Minute
	// defaultInstallationMissCacheTTL is how long a "not installed" answer is served from the cache.
	defaultInstallationMissCacheTTL = 1 * time.Minute
	// defaultFindInstallationTimeout bounds one installation lookup, including the user fallback.
	defaultFindInstallationTimeout = time.Minute
)

// Package-level vars so tests can shorten them.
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

// NewGithubGitAuthenticationProvider creates a GitAuthenticationProvider for the GitRepository at repoRef.
func NewGithubGitAuthenticationProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret, repoRef client.ObjectKey) (GitAuthenticationProvider, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, k8sClient, repoRef)
	if err != nil {
		return GitAuthenticationProvider{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	owner := ""
	if gitRepo.Spec.GitHub != nil {
		owner = gitRepo.Spec.GitHub.Owner
	}

	_, itr, err := GetClient(ctx, scmProvider, *secret, owner)
	if err != nil {
		return GitAuthenticationProvider{}, fmt.Errorf("failed to create GitHub client: %w", err)
	}

	if domain := githubDomain(scmProvider); domain != "" {
		_, baseURL, _ := getUrls(domain)
		itr.BaseURL = baseURL
	}

	return GitAuthenticationProvider{
		scmProvider: scmProvider,
		transport:   itr,
	}, nil
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of the repository.
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepository v1alpha1.GitRepository) string {
	owner, name := "", ""
	if gitRepository.Spec.GitHub != nil {
		owner = gitRepository.Spec.GitHub.Owner
		name = gitRepository.Spec.GitHub.Name
	}
	if domain := githubDomain(gh.scmProvider); domain != "" {
		return fmt.Sprintf("https://%s/%s/%s.git", domain, owner, name)
	}
	return fmt.Sprintf("https://github.com/%s/%s.git", owner, name)
}

// GetToken returns an installation access token.
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	token, err := gh.transport.Token(ctx)
	if err != nil {
		name := ""
		if gh.scmProvider != nil {
			name = gh.scmProvider.GetName()
		}
		return "", fmt.Errorf("failed to get GitHub token for provider %q: %w", name, err)
	}
	return token, nil
}

// GetUser returns the git user name used with installation tokens.
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// githubDomain returns the GitHub domain configured on the provider, or "".
func githubDomain(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.GitHub == nil {
		return ""
	}
	return spec.GitHub.Domain
}

// githubSpec returns the GitHub section of the provider spec, never nil.
func githubSpec(scmProvider v1alpha1.GenericScmProvider) v1alpha1.GitHub {
	if scmProvider == nil {
		return v1alpha1.GitHub{}
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.GitHub == nil {
		return v1alpha1.GitHub{}
	}
	return *spec.GitHub
}

// GetClient returns an installation-authenticated go-github client for org plus the installation
// transport used for git and generic HTTP.
func GetClient(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*github.Client, *ghinstallation.Transport, error) {
	spec := githubSpec(scmProvider)

	if spec.InstallationID != 0 {
		return getInstallationClient(scmProvider, secret, spec.InstallationID)
	}

	appTransport, err := ghinstallation.NewAppsTransport(http.DefaultTransport, spec.AppID, secret.Data[githubAppPrivateKeySecretKey])
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub installation transport: %w", err)
	}

	enterprise, baseURL, uploadURL := getUrls(spec.Domain)
	var appClient *github.Client
	if enterprise {
		appTransport.BaseURL = baseURL
		appClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: appTransport}), github.WithEnterpriseURLs(baseURL, uploadURL))
	} else {
		appClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: appTransport}))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub client: %w", err)
	}

	id, err := resolveInstallationID(ctx, appClient, scmProvider, org)
	if err != nil {
		return nil, nil, err
	}

	return getInstallationClient(scmProvider, secret, id)
}

// resetInstallationCachesForTest clears all caches and restores the TTL/timeout vars to their defaults.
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
	privKeyHash      [32]byte // sha256 of the private key bytes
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

// newTransport returns a (cached) installation client and transport.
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
		ghClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: itr}), github.WithEnterpriseURLs(baseURL, uploadURL))
	} else {
		ghClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: itr}))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub client: %w", err)
	}

	clientCache[key] = clientCacheClients{itr: itr, gh: ghClient}
	return ghClient, itr, nil
}

// getInstallationClient returns the installation client for the given installation ID.
func getInstallationClient(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, id int64) (*github.Client, *ghinstallation.Transport, error) {
	if id <= 0 {
		name := ""
		if scmProvider != nil {
			name = scmProvider.GetName()
		}
		return nil, nil, fmt.Errorf("installation ID is required for scmProvider %q", name)
	}
	spec := githubSpec(scmProvider)
	return newTransport(spec.Domain, spec.AppID, id, secret.Data[githubAppPrivateKeySecretKey])
}

// getUrls returns the enterprise API and upload URLs for a domain.
func getUrls(domain string) (enterprise bool, baseUrl, uploadUrl string) {
	if domain == "" {
		return false, "", ""
	}
	return true, fmt.Sprintf("https://%s/api/v3", domain), fmt.Sprintf("https://%s/api/uploads", domain)
}

// installationKey identifies an installation cache entry.
type installationKey struct {
	domain string
	owner  string // lower-cased
	appID  int64
}

func newInstallationKey(scmProvider v1alpha1.GenericScmProvider, owner string) installationKey {
	spec := githubSpec(scmProvider)
	return installationKey{
		domain: spec.Domain,
		owner:  strings.ToLower(owner),
		appID:  spec.AppID,
	}
}

// flightKey is the singleflight key "<domain>/<appID>/<owner>".
func (k installationKey) flightKey() string {
	return k.domain + "/" + strconv.FormatInt(k.appID, 10) + "/" + k.owner
}

// cachedInstallation is one installation cache entry.
type cachedInstallation struct {
	fetched time.Time
	id      int64 // 0 = app not installed on the account (a "miss")
}

var (
	installationCache     = make(map[installationKey]cachedInstallation)
	installationCacheMu   sync.RWMutex
	findInstallationGroup singleflight.Group
)

// lookupCachedInstallationID returns (id, true, nil) for a fresh hit, (0, true, err) for a fresh miss
// and (0, false, nil) when there is no usable entry. Expired entries are kept.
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

// storeInstallation records a lookup result in the cache.
func storeInstallation(key installationKey, id int64) {
	installationCacheMu.Lock()
	installationCache[key] = cachedInstallation{fetched: time.Now(), id: id}
	installationCacheMu.Unlock()
}

// recordInstallationLookup records one installation lookup HTTP call.
func recordInstallationLookup(ctx context.Context, scmProvider v1alpha1.GenericScmProvider, op metrics.GitHubSCMProviderOperation, resp *github.Response, duration time.Duration) {
	statusCode := http.StatusInternalServerError
	if resp != nil && resp.Response != nil {
		statusCode = resp.StatusCode
	}
	metrics.RecordSCMCall(ctx, scmProvider, metrics.SCMAPIProvider, op, statusCode, duration, nil)
}

func isNotFound(resp *github.Response) bool {
	return resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound
}

// findInstallation looks up the App installation for owner (organization first, then user) and caches the result.
func findInstallation(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, owner string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, findInstallationTimeout)
	defer cancel()

	appID := githubSpec(scmProvider).AppID
	logger := log.FromContext(ctx)

	start := time.Now()
	installation, resp, err := client.Apps.GetOrganizationInstallation(ctx, owner)
	recordInstallationLookup(ctx, scmProvider, metrics.GitHubSCMProviderOperationGetOrgInstallation, resp, time.Since(start))
	if err != nil {
		if !isNotFound(resp) {
			return 0, fmt.Errorf("failed to get installation of app %d for %s: %w", appID, owner, err)
		}
		installation = nil

		start = time.Now()
		var userErr error
		installation, resp, userErr = client.Apps.GetUserInstallation(ctx, owner)
		recordInstallationLookup(ctx, scmProvider, metrics.GitHubSCMProviderOperationGetUserInstallation, resp, time.Since(start))
		if userErr != nil {
			if !isNotFound(resp) {
				return 0, fmt.Errorf("failed to get installation of app %d for %s: %w", appID, owner, userErr)
			}
			installation = nil
		}
	}

	id := installation.GetID()
	if id == 0 {
		logger.V(4).Info("GitHub App is not installed on account", "appID", appID, "owner", owner)
	}
	storeInstallation(newInstallationKey(scmProvider, owner), id)
	return id, nil
}

// resolveInstallationID returns the installation ID of the App for org, using the cache and coalescing lookups.
func resolveInstallationID(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, org string) (int64, error) {
	key := newInstallationKey(scmProvider, org)

	id, ok, err := lookupCachedInstallationID(key, time.Now())
	if err != nil {
		return 0, err
	}
	if ok {
		return id, nil
	}

	_, err, _ = findInstallationGroup.Do(key.flightKey(), func() (any, error) {
		return findInstallation(ctx, client, scmProvider, key.owner)
	})
	if err != nil {
		return 0, err
	}

	id, ok, err = lookupCachedInstallationID(key, time.Now())
	if err != nil {
		return 0, err
	}
	if ok && id != 0 {
		return id, nil
	}
	return 0, errors.New("installation of app " + strconv.FormatInt(key.appID, 10) + " not found for org: " + org)
}
