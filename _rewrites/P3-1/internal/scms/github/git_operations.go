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
	var owner, name string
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
	if gh.transport == nil {
		return "", fmt.Errorf("failed to get GitHub token for provider %q: %w", providerName(gh.scmProvider), errors.New("no installation transport"))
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
	spec := scmProvider.GetSpec()
	if spec == nil || spec.GitHub == nil {
		return nil, nil, fmt.Errorf("scmProvider %q has no GitHub configuration", providerName(scmProvider))
	}

	appTransport, err := ghinstallation.NewAppsTransport(http.DefaultTransport, spec.GitHub.AppID, secret.Data[githubAppPrivateKeySecretKey])
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub installation transport: %w", err)
	}

	enterprise, baseURL, uploadURL := getUrls(spec.GitHub.Domain)
	var lookupClient *github.Client
	if enterprise {
		appTransport.BaseURL = baseURL
		lookupClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: appTransport}), github.WithEnterpriseURLs(baseURL, uploadURL))
	} else {
		lookupClient, err = github.NewClient(github.WithHTTPClient(&http.Client{Transport: appTransport}))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GitHub client: %w", err)
	}

	if spec.GitHub.InstallationID != 0 {
		return getInstallationClient(scmProvider, secret, spec.GitHub.InstallationID)
	}

	id, err := resolveInstallationID(ctx, lookupClient, scmProvider, org)
	if err != nil {
		return nil, nil, err
	}
	return getInstallationClient(scmProvider, secret, id)
}

// resetInstallationCachesForTest clears all package-level caches and restores the TTL/timeout vars.
func resetInstallationCachesForTest() {
	installationCacheMu.Lock()
	installationCache = make(map[installationKey]cachedInstallation)
	findInstallationGroup = singleflight.Group{}
	installationCacheMu.Unlock()

	clientCacheMu.Lock()
	clientCache = make(map[clientCacheKey]clientCacheClients)
	clientCacheMu.Unlock()

	installationHitCacheTTL = defaultInstallationHitCacheTTL
	installationMissCacheTTL = defaultInstallationMissCacheTTL
	findInstallationTimeout = defaultFindInstallationTimeout
}

// ---- installation client cache ----

type clientCacheKey struct {
	domain           string
	privKeyHash      [32]byte
	appID, installID int64
}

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
		return nil, nil, fmt.Errorf("create github app %d installation %d client: %w", appID, installationID, err)
	}

	clientCache[key] = clientCacheClients{itr: itr, gh: ghClient}
	return ghClient, itr, nil
}

// getInstallationClient returns the installation client for installation id.
func getInstallationClient(scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, id int64) (*github.Client, *ghinstallation.Transport, error) {
	if id <= 0 {
		return nil, nil, fmt.Errorf("installation ID is required for scmProvider %q", providerName(scmProvider))
	}
	spec := scmProvider.GetSpec()
	return newTransport(spec.GitHub.Domain, spec.GitHub.AppID, id, secret.Data[githubAppPrivateKeySecretKey])
}

// getUrls returns whether domain designates GitHub Enterprise, and its API base and upload URLs.
func getUrls(domain string) (enterprise bool, baseUrl, uploadUrl string) {
	if domain == "" {
		return false, "", ""
	}
	return true, fmt.Sprintf("https://%s/api/v3", domain), fmt.Sprintf("https://%s/api/uploads", domain)
}

// ---- installation ID resolution ----

type installationKey struct {
	domain string
	owner  string // lower-cased
	appID  int64
}

func newInstallationKey(scmProvider v1alpha1.GenericScmProvider, owner string) installationKey {
	spec := scmProvider.GetSpec()
	return installationKey{
		domain: spec.GitHub.Domain,
		owner:  strings.ToLower(owner),
		appID:  spec.GitHub.AppID,
	}
}

// flightKey is the singleflight key "<domain>/<appID>/<owner>".
func (k installationKey) flightKey() string {
	return k.domain + "/" + strconv.FormatInt(k.appID, 10) + "/" + k.owner
}

type cachedInstallation struct {
	fetched time.Time
	id      int64 // 0 = app not installed on the account (a "miss")
}

var (
	installationCache     = make(map[installationKey]cachedInstallation)
	installationCacheMu   sync.RWMutex
	findInstallationGroup singleflight.Group
)

func installationNotFoundError(appID int64, owner string) error {
	return fmt.Errorf("installation of app %d not found for org: %s", appID, owner)
}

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
		return 0, true, installationNotFoundError(key.appID, key.owner)
	}
	return 0, false, nil
}

// storeInstallation records a lookup result (id 0 = miss) fetched now.
func storeInstallation(key installationKey, id int64) {
	installationCacheMu.Lock()
	installationCache[key] = cachedInstallation{fetched: time.Now(), id: id}
	installationCacheMu.Unlock()
}

// findInstallation looks the App's installation up for owner, as an organization first and as a user
// when the organization lookup answers 404. It returns 0 when the App is not installed.
func findInstallation(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, owner string) (int64, error) {
	appID := scmProvider.GetSpec().GitHub.AppID

	lookupCtx, cancel := context.WithTimeout(ctx, findInstallationTimeout)
	defer cancel()

	start := time.Now()
	installation, resp, err := client.Apps.GetOrganizationInstallation(lookupCtx, owner)
	metrics.RecordSCMCall(ctx, scmProvider, metrics.SCMAPIProvider, metrics.GitHubSCMProviderOperationGetOrgInstallation, statusCodeOf(resp), time.Since(start), nil)
	if err != nil && isNotFound(resp) {
		start = time.Now()
		installation, resp, err = client.Apps.GetUserInstallation(lookupCtx, owner)
		metrics.RecordSCMCall(ctx, scmProvider, metrics.SCMAPIProvider, metrics.GitHubSCMProviderOperationGetUserInstallation, statusCodeOf(resp), time.Since(start), nil)
		if err != nil && isNotFound(resp) {
			return 0, nil
		}
	}
	if err != nil {
		return 0, fmt.Errorf("failed to get installation of app %d for %s: %w", appID, owner, err)
	}
	if installation == nil {
		return 0, nil
	}
	return installation.GetID(), nil
}

// resolveInstallationID resolves the installation ID for org using the cache and a coalesced lookup.
func resolveInstallationID(ctx context.Context, client *github.Client, scmProvider v1alpha1.GenericScmProvider, org string) (int64, error) {
	key := newInstallationKey(scmProvider, org)

	if id, ok, err := lookupCachedInstallationID(key, time.Now()); ok {
		return id, err
	}

	_, err, _ := findInstallationGroup.Do(key.flightKey(), func() (any, error) {
		id, err := findInstallation(ctx, client, scmProvider, org)
		if err != nil {
			return nil, err
		}
		storeInstallation(key, id)
		return id, nil
	})
	if err != nil {
		return 0, err //nolint:wrapcheck // already wrapped by findInstallation
	}

	if id, ok, err := lookupCachedInstallationID(key, time.Now()); ok {
		return id, err
	}
	return 0, installationNotFoundError(key.appID, org)
}

// ---- small helpers ----

func statusCodeOf(resp *github.Response) int {
	if resp == nil || resp.Response == nil {
		return http.StatusInternalServerError
	}
	return resp.StatusCode
}

func isNotFound(resp *github.Response) bool {
	return resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound
}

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

func providerName(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	return scmProvider.GetName()
}
