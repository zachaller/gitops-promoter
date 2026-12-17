// Package git implements all git access of the promoter by shelling out to the git CLI against a bare
// partial clone that is private to one caller identity.
//
// Maintainer rule: never add a work tree to a clone or run checkout/switch/reset/pull/merge/add/commit in
// it; everything is object-database plumbing.
package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
)

// HydratorMetadata is an alias of v1alpha1.HydratorMetadata.
type HydratorMetadata = v1alpha1.HydratorMetadata

// HydratorNotesRef is the git notes ref holding hydrator metadata.
const HydratorNotesRef = "refs/notes/hydrator.metadata"

// PromoterHistoryNotesRef is the git notes ref holding promotion history.
const PromoterHistoryNotesRef = "refs/notes/promoter.history"

// MaxHydratorNoteFirstParentWalk is the default maxAncestors for FindMatchingHydratorNote.
const MaxHydratorNoteFirstParentWalk = 32

const (
	hydratorMetadataFile = "hydrator.metadata"
	conflictMemoSize     = 4096
	historyNoteAttempts  = 3
	historyNoteBaseDelay = 50 * time.Millisecond
	tempIndexPattern     = "promoter-index-*"
)

// gitBin is the path of the git executable; all git subprocesses run this path.
var gitBin = mustLookPathGit()

// fullObjectID matches a complete lowercase SHA-1 or SHA-256 object ID.
var fullObjectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

func mustLookPathGit() string {
	p, err := exec.LookPath("git")
	if err != nil {
		panic(fmt.Sprintf("git executable not found in PATH: %v", err))
	}
	return p
}

// proxyEnvKeys are the process environment keys passed through to git subprocesses (B8).
var proxyEnvKeys = []string{
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
	"GIT_SSL_CAINFO", "SSL_CERT_FILE",
}

// EnvironmentOperations operates on one identity's clone. Not safe for concurrent use within an identity.
type EnvironmentOperations struct {
	gap      scms.GitOperationsProvider
	gitRepo  *v1alpha1.GitRepository
	identity string

	// remoteSnapshot maps full ref name -> remote SHA ("" = probed and absent).
	remoteSnapshot map[string]string
	// localRefs maps full ref name -> local SHA ("" = absent).
	localRefs map[string]string
	// commits is keyed by lowercase SHA.
	commits map[string]commitObject
	// blobs is keyed by the "<rev>:<path>" request string.
	blobs map[string]blobObject
	// historyNotes is keyed by lowercase SHA; "" means the commit has no note.
	historyNotes map[string]string
}

// NewEnvironmentOperations returns an instance with empty caches. Does no I/O.
func NewEnvironmentOperations(gitRepo *v1alpha1.GitRepository, gap scms.GitOperationsProvider, identity string) *EnvironmentOperations {
	return &EnvironmentOperations{
		gap:            gap,
		gitRepo:        gitRepo,
		identity:       identity,
		remoteSnapshot: map[string]string{},
		localRefs:      map[string]string{},
		commits:        map[string]commitObject{},
		blobs:          map[string]blobObject{},
		historyNotes:   map[string]string{},
	}
}

// MalformedHydratorMetadataError reports a hydrator.metadata blob that exists but is not valid JSON.
type MalformedHydratorMetadataError struct {
	Err error
	// Revision is the revision the blob was read from (the sha argument as given).
	Revision string
	// Path is the blob path, e.g. "hydrator.metadata" or "apps/x/hydrator.metadata".
	Path string
}

// Error implements error.
func (e *MalformedHydratorMetadataError) Error() string {
	return fmt.Sprintf("could not unmarshal metadata file %q at revision %q: %v", e.Path, e.Revision, e.Err)
}

// Unwrap returns the underlying error.
func (e *MalformedHydratorMetadataError) Unwrap() error {
	return e.Err
}

// RestoreResult is what RestoreActiveBranch observed and wrote.
type RestoreResult struct {
	ActiveSha     string
	BlockedDrySha string
	Unchanged     bool
}

// RestoreBlock is what RestoreBlockState observed.
type RestoreBlock struct {
	BlockedDrySha string
	RestoredFrom  string
	IsRestore     bool
	Unblocked     bool
}

// RestoreAlreadyReleasedError: the active tip already restores TargetSha and its history note already carries
// Promoter-restore-unblocked-at.
type RestoreAlreadyReleasedError struct {
	ActiveTip string
	TargetSha string
}

// Error implements error.
func (e *RestoreAlreadyReleasedError) Error() string {
	return fmt.Sprintf("active tip %q already restores %q and carries %s; it cannot be restored again until the active branch moves",
		e.ActiveTip, e.TargetSha, constants.TrailerRestoreUnblockedAt)
}

// ---------------------------------------------------------------------------------------------------------------------
// Process execution
// ---------------------------------------------------------------------------------------------------------------------

// gitChildEnv builds the complete environment for a git subprocess (B8).
func gitChildEnv(user, token string, extraEnv []string) []string {
	env := []string{
		"GIT_ASKPASS=promoter_askpass.sh",
		"GIT_USERNAME=" + user,
		"GIT_PASSWORD=" + token,
		"PATH=" + os.Getenv("PATH"),
		"GIT_TERMINAL_PROMPT=0",
	}
	for _, key := range proxyEnvKeys {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	env = append(env, extraEnv...)
	return env
}

// gitHTTPHeaderEnv returns env entries that set http.<urlPrefix>.extraHeader (B9).
func gitHTTPHeaderEnv(urlPrefix, header string) []string {
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + urlPrefix + ".extraHeader",
		"GIT_CONFIG_VALUE_0=" + header,
	}
}

// runCmdRaw runs git and returns stdout, stderr and the raw error (credential, start or exec error). started
// reports whether the process was started (so that callers know whether stderr came from git).
func runCmdRaw(ctx context.Context, gap scms.GitOperationsProvider, directory string, stdin io.Reader, extraEnv []string, args ...string) (stdout, stderr string, started bool, err error) {
	var user, token string
	if gap != nil {
		user, err = gap.GetUser(ctx)
		if err != nil {
			return "", "", false, fmt.Errorf("failed to get user: %w", err)
		}
		token, err = gap.GetToken(ctx)
		if err != nil {
			return "", "", false, fmt.Errorf("failed to get token: %w", err)
		}
	}
	env := gitChildEnv(user, token, extraEnv)
	if hp, ok := gap.(scms.GitHTTPHeaderProvider); ok {
		urlPrefix, header, hErr := hp.GetGitHTTPHeader(ctx)
		if hErr != nil {
			return "", "", false, fmt.Errorf("failed to get git HTTP header: %w", hErr)
		}
		if header != "" {
			env = append(env, gitHTTPHeaderEnv(urlPrefix, header)...)
		}
	}

	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = directory
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		return "", "failed to start", false, fmt.Errorf("failed to start git command: %w", err)
	}
	err = cmd.Wait()
	return outBuf.String(), errBuf.String(), true, err
}

// runCmd runs git with optional stdin; on failure with stderr the error is "<exec error>: <stderr>" (E1).
func runCmd(ctx context.Context, gap scms.GitOperationsProvider, directory string, stdin io.Reader, extraEnv []string, args ...string) (string, string, error) {
	stdout, stderr, started, err := runCmdRaw(ctx, gap, directory, stdin, extraEnv, args...)
	if err != nil && started {
		if msg := strings.TrimSpace(stderr); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return stdout, stderr, err
}

// runCmdWithEnv runs `git <args...>` in directory with gitChildEnv(user, token, extraEnv) plus the optional
// header env; returns stdout, stderr, error.
func runCmdWithEnv(ctx context.Context, gap scms.GitOperationsProvider, directory string, extraEnv []string, args ...string) (string, string, error) {
	return runCmd(ctx, gap, directory, nil, extraEnv, args...)
}

// ---------------------------------------------------------------------------------------------------------------------
// Clone management
// ---------------------------------------------------------------------------------------------------------------------

func (g *EnvironmentOperations) repoURL() string {
	return g.gap.GetGitHttpsRepoUrl(*g.gitRepo)
}

func (g *EnvironmentOperations) key() gitpaths.Key {
	return gitpaths.Key{RepoURL: g.repoURL(), Identity: g.identity}
}

// ClonePath returns the registered clone path for this instance's repo and identity, "" when none.
func (g *EnvironmentOperations) ClonePath() string {
	return gitpaths.Get(g.key())
}

func (g *EnvironmentOperations) noRepoPathError() error {
	return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
}

// repoPath returns the clone path or E2.
func (g *EnvironmentOperations) repoPath() (string, error) {
	p := g.ClonePath()
	if p == "" {
		return "", g.noRepoPathError()
	}
	return p, nil
}

const cloneConfigSuffix = `[remote "origin"]
	promisor = true
	partialclonefilter = blob:none
[extensions]
	partialClone = origin
[user]
	name = GitOps Promoter
	email = GitOpsPromoter@argoproj.io
`

// CloneRepo creates and registers the identity's bare partial clone unless one is already registered.
func (g *EnvironmentOperations) CloneRepo(ctx context.Context) error {
	if g.ClonePath() != "" {
		return nil
	}
	start := time.Now()
	err := g.initClone(ctx)
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationClone, metrics.GitOperationResultFromError(err), time.Since(start))
	return err
}

func (g *EnvironmentOperations) initClone(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "*")
	if err != nil {
		return fmt.Errorf("failed to create clone directory: %w", err)
	}
	if err := g.initCloneDir(ctx, dir); err != nil {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return fmt.Errorf("%w (failed to remove incomplete clone %q: %v)", err, dir, rmErr)
		}
		return err
	}
	gitpaths.Set(g.key(), dir)
	log.FromContext(ctx).V(4).Info("initialized bare partial clone", "path", dir, "identity", g.identity)
	return nil
}

func (g *EnvironmentOperations) initCloneDir(ctx context.Context, dir string) error {
	if _, _, _, err := runCmdRaw(ctx, g.gap, dir, nil, nil, "init", "--bare"); err != nil {
		return fmt.Errorf("git init --bare failed: %w", err)
	}
	if _, _, _, err := runCmdRaw(ctx, g.gap, dir, nil, nil, "config", "remote.origin.url", g.repoURL()); err != nil {
		return fmt.Errorf("git config remote.origin.url failed: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("failed to open clone config: %w", err)
	}
	if _, err := f.WriteString(cloneConfigSuffix); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to write clone config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close clone config: %w", err)
	}
	return nil
}

// RemoveClone unregisters and deletes the identity's clone. No-op when none is registered.
func (g *EnvironmentOperations) RemoveClone() error {
	p := g.ClonePath()
	if p == "" {
		return nil
	}
	gitpaths.Delete(g.key())
	if err := os.RemoveAll(p); err != nil {
		return fmt.Errorf("failed to remove clone %q: %w", p, err)
	}
	return nil
}

// ---------------------------------------------------------------------------------------------------------------------
// Refs
// ---------------------------------------------------------------------------------------------------------------------

func branchRef(branch string) string   { return "refs/heads/" + branch }
func trackingRef(branch string) string { return "refs/remotes/origin/" + branch }

// lsRemoteRefs runs one `git ls-remote <url> <refs...>` and returns every requested ref, "" when absent.
func lsRemoteRefs(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, refs []string) (map[string]string, error) {
	start := time.Now()
	args := append([]string{"ls-remote", gap.GetGitHttpsRepoUrl(*gitRepo)}, refs...)
	stdout, _, err := runCmd(ctx, gap, "", nil, nil, args...)
	metrics.RecordGitOperation(gitRepo, metrics.GitOperationLsRemote, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return nil, fmt.Errorf("failed to list remote refs: %w", err)
	}
	wanted := make(map[string]bool, len(refs))
	result := make(map[string]string, len(refs))
	for _, r := range refs {
		wanted[r] = true
		result[r] = ""
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		ref = strings.TrimSpace(ref)
		if wanted[ref] {
			result[ref] = strings.TrimSpace(sha)
		}
	}
	return result, nil
}

// readLocalRefs returns the local SHA of each ref ("" when absent), reading uncached refs with one for-each-ref.
func (g *EnvironmentOperations) readLocalRefs(ctx context.Context, refs ...string) (map[string]string, error) {
	repoPath := g.ClonePath()
	if repoPath == "" {
		return nil, g.noRepoPathError()
	}
	var toRead []string
	seen := map[string]bool{}
	for _, r := range refs {
		if seen[r] {
			continue
		}
		seen[r] = true
		if _, ok := g.localRefs[r]; !ok {
			toRead = append(toRead, r)
		}
	}
	if len(toRead) > 0 {
		args := append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, toRead...)
		stdout, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to read local refs: %w", err)
		}
		found := map[string]string{}
		for line := range strings.SplitSeq(stdout, "\n") {
			sha, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
			if !ok {
				continue
			}
			found[ref] = sha
		}
		for _, r := range toRead {
			g.localRefs[r] = found[r]
		}
	}
	result := make(map[string]string, len(refs))
	for _, r := range refs {
		result[r] = g.localRefs[r]
	}
	return result, nil
}

// SnapshotRemoteRefs records the remote tips of the given branches and both notes refs with one ls-remote.
func (g *EnvironmentOperations) SnapshotRemoteRefs(ctx context.Context, branches ...string) error {
	refs := make([]string, 0, len(branches)+2)
	for _, b := range branches {
		refs = append(refs, branchRef(b))
	}
	refs = append(refs, HydratorNotesRef, PromoterHistoryNotesRef)

	remote, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, refs)
	if err != nil {
		return err
	}
	maps.Copy(g.remoteSnapshot, remote)

	if g.ClonePath() != "" {
		local := make([]string, 0, len(branches)+2)
		for _, b := range branches {
			local = append(local, trackingRef(b))
		}
		local = append(local, HydratorNotesRef, PromoterHistoryNotesRef)
		if _, err := g.readLocalRefs(ctx, local...); err != nil {
			log.FromContext(ctx).V(4).Info("failed to read local refs after remote snapshot", "error", err.Error())
		}
	}
	return nil
}

// FetchBranch fetches one branch into its tracking ref.
func (g *EnvironmentOperations) FetchBranch(ctx context.Context, branch string) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	start := time.Now()
	_, _, err = runCmd(ctx, g.gap, repoPath, nil, nil, "fetch", "origin", "+"+branchRef(branch)+":"+trackingRef(branch))
	delete(g.localRefs, trackingRef(branch))
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetch, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return fmt.Errorf("failed to fetch branch %q: %w", branch, err)
	}
	return nil
}

// GetBranchSha returns the tip SHA of origin/<branch>, fetching only when the local tracking ref is stale.
func (g *EnvironmentOperations) GetBranchSha(ctx context.Context, branch, lastKnownHydratedSha string) (string, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return "", err
	}
	remoteSha, ok := g.remoteSnapshot[branchRef(branch)]
	if !ok && lastKnownHydratedSha != "" {
		probed, probeErr := LsRemote(ctx, g.gap, g.gitRepo, branch)
		if probeErr == nil {
			remoteSha = probed[branch]
		} else {
			log.FromContext(ctx).V(4).Info("ls-remote probe failed; fetching", "branch", branch, "error", probeErr.Error())
		}
	}
	if remoteSha != "" {
		local, lErr := g.readLocalRefs(ctx, trackingRef(branch))
		if lErr == nil && local[trackingRef(branch)] == remoteSha {
			return remoteSha, nil
		}
	}
	if err := g.FetchBranch(ctx, branch); err != nil {
		return "", err
	}
	stdout, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "rev-parse", "origin/"+branch)
	if err != nil {
		return "", fmt.Errorf("failed to get SHA for branch %q: %w", branch, err)
	}
	return strings.TrimSpace(stdout), nil
}

// LsRemote resolves branch names to SHAs with one `git ls-remote --heads`. Uses no clone.
func LsRemote(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, branches ...string) (map[string]string, error) {
	start := time.Now()
	args := append([]string{"ls-remote", "--heads", gap.GetGitHttpsRepoUrl(*gitRepo)}, branches...)
	stdout, _, err := runCmd(ctx, gap, "", nil, nil, args...)
	metrics.RecordGitOperation(gitRepo, metrics.GitOperationLsRemote, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return nil, fmt.Errorf("failed to run git ls-remote: %w", err)
	}

	var lines []string
	if trimmed := strings.TrimSpace(stdout); trimmed != "" {
		for line := range strings.SplitSeq(trimmed, "\n") {
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
		}
	}

	if len(lines) != len(branches) {
		found := map[string]bool{}
		for _, line := range lines {
			if _, ref, ok := strings.Cut(line, "\t"); ok {
				found[strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/")] = true
			}
		}
		var missing []string
		for _, b := range branches {
			if !found[b] {
				missing = append(missing, b)
			}
		}
		return nil, fmt.Errorf("missing branches: [%s] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)",
			strings.Join(missing, ", "))
	}

	result := make(map[string]string, len(lines))
	for _, line := range lines {
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("could not parse line %q from ls-remote output", line)
		}
		result[strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/")] = strings.TrimSpace(sha)
	}
	return result, nil
}

// ---------------------------------------------------------------------------------------------------------------------
// Commit metadata
// ---------------------------------------------------------------------------------------------------------------------

func metadataPath(activePath string) string {
	if activePath == "" {
		return hydratorMetadataFile
	}
	return path.Join(activePath, hydratorMetadataFile)
}

// LoadCommits is a best-effort prefetch of commit records into the commit cache.
func (g *EnvironmentOperations) LoadCommits(ctx context.Context, shas ...string) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	g.prefetchCommits(ctx, repoPath, shas)
	return nil
}

// LoadCommitAndMetadataBlobs prefetches the hydrator.metadata blobs and commit records of the given SHAs.
func (g *EnvironmentOperations) LoadCommitAndMetadataBlobs(ctx context.Context, activePath string, shas ...string) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	p := metadataPath(activePath)
	requests := make([]string, 0, len(shas))
	for _, sha := range shas {
		if sha == "" {
			continue
		}
		requests = append(requests, sha+":"+p)
	}
	if err := g.loadBlobs(ctx, repoPath, requests); err != nil {
		return fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	g.prefetchCommits(ctx, repoPath, shas)
	return nil
}

// GetShaMetadataFromGit returns the commit metadata of sha.
func (g *EnvironmentOperations) GetShaMetadataFromGit(ctx context.Context, sha string) (v1alpha1.CommitShaState, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	c, err := g.getCommit(ctx, repoPath, sha)
	if err != nil {
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to get commit metadata for hydrated SHA %q: %w", sha, err)
	}
	return c.State, nil
}

// GetTrailers returns the commit-message trailers of sha. The returned map must be treated as read-only.
func (g *EnvironmentOperations) GetTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return nil, err
	}
	c, err := g.getCommit(ctx, repoPath, sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get commit message for sha %q: %w", sha, err)
	}
	return c.trailers, nil
}

// GetShaMetadataFromFile reads hydrator.metadata at sha (under activePath) and returns its dry commit state.
func (g *EnvironmentOperations) GetShaMetadataFromFile(ctx context.Context, sha, activePath string) (v1alpha1.CommitShaState, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	p := metadataPath(activePath)
	request := sha + ":" + p
	blob, err := g.getBlob(ctx, repoPath, request)
	if err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	if blob.Missing {
		if _, ok := g.commits[strings.ToLower(sha)]; ok || g.CommitExists(ctx, sha) {
			return v1alpha1.CommitShaState{}, nil
		}
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to read hydrator.metadata from commit %q: blob %q is missing", sha, request)
	}
	var md HydratorMetadata
	if err := json.Unmarshal(blob.Data, &md); err != nil {
		return v1alpha1.CommitShaState{}, &MalformedHydratorMetadataError{Revision: sha, Path: p, Err: err}
	}
	return v1alpha1.CommitShaState{
		Sha:        md.DrySha,
		CommitTime: md.Date,
		RepoURL:    strings.TrimSuffix(g.repoURL(), ".git"),
		Author:     md.Author,
		Subject:    md.Subject,
		Body:       md.Body,
		References: md.References,
	}, nil
}

// ---------------------------------------------------------------------------------------------------------------------
// Conflicts and merges
// ---------------------------------------------------------------------------------------------------------------------

type conflictKey struct {
	repoURL     string
	activeSha   string
	proposedSha string
}

var (
	conflictMemoMu sync.Mutex
	conflictMemo   = map[conflictKey]bool{}
)

func conflictMemoGet(k conflictKey) (bool, bool) {
	conflictMemoMu.Lock()
	defer conflictMemoMu.Unlock()
	v, ok := conflictMemo[k]
	return v, ok
}

func conflictMemoPut(k conflictKey, v bool) {
	conflictMemoMu.Lock()
	defer conflictMemoMu.Unlock()
	if _, exists := conflictMemo[k]; !exists && len(conflictMemo) >= conflictMemoSize {
		conflictMemo = map[conflictKey]bool{}
	}
	conflictMemo[k] = v
}

// HasConflict reports whether merging origin/<proposed> into origin/<active> would conflict.
func (g *EnvironmentOperations) HasConflict(ctx context.Context, proposedBranch, activeBranch string) (bool, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return false, err
	}
	activeRev := "origin/" + activeBranch
	proposedRev := "origin/" + proposedBranch
	var memoKey *conflictKey
	if local, lErr := g.readLocalRefs(ctx, trackingRef(activeBranch), trackingRef(proposedBranch)); lErr == nil {
		activeSha := local[trackingRef(activeBranch)]
		proposedSha := local[trackingRef(proposedBranch)]
		if activeSha != "" && proposedSha != "" {
			activeRev, proposedRev = activeSha, proposedSha
			memoKey = &conflictKey{repoURL: g.repoURL(), activeSha: activeSha, proposedSha: proposedSha}
			if v, ok := conflictMemoGet(*memoKey); ok {
				return v, nil
			}
		}
	}

	stdout, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "merge-tree", "--write-tree", activeRev, proposedRev)
	var conflict bool
	if err != nil {
		switch {
		case strings.Contains(stderr, "refusing to merge unrelated histories"):
			conflict = true
		case strings.Contains(stdout, "CONFLICT"):
			conflict = true
		default:
			return false, fmt.Errorf("failed to run merge-tree for branches %q and %q: %w", activeBranch, proposedBranch, err)
		}
	}
	if memoKey != nil {
		conflictMemoPut(*memoKey, conflict)
	}
	return conflict, nil
}

// pushProposedAfterMerge pushes commit to refs/heads/<proposed> and invalidates caches (B26).
func (g *EnvironmentOperations) pushProposedAfterMerge(ctx context.Context, repoPath, commit, proposedBranch string) error {
	_, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "push", "origin", commit+":"+branchRef(proposedBranch))
	delete(g.remoteSnapshot, branchRef(proposedBranch))
	delete(g.localRefs, trackingRef(proposedBranch))
	if err != nil {
		return fmt.Errorf("failed to push merged branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	return nil
}

// MergeWithOursStrategy creates a merge of origin/<active> into origin/<proposed> keeping the proposed tree and
// pushes it to the proposed branch.
func (g *EnvironmentOperations) MergeWithOursStrategy(ctx context.Context, proposedBranch, activeBranch string) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	treeOut, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "rev-parse", "origin/"+proposedBranch+"^{tree}")
	if err != nil {
		return fmt.Errorf("failed to resolve tree for branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	tree := strings.TrimSpace(treeOut)
	msg := fmt.Sprintf("Merge %s into %s (ours)", activeBranch, proposedBranch)
	commitOut, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "commit-tree", tree,
		"-p", "origin/"+proposedBranch, "-p", "origin/"+activeBranch, "-m", msg)
	if err != nil {
		return fmt.Errorf("failed to create 'ours' merge commit for branch %q: %w", proposedBranch, err)
	}
	return g.pushProposedAfterMerge(ctx, repoPath, strings.TrimSpace(commitOut), proposedBranch)
}

// MergeWithOursStrategyForPath creates a merge whose tree is the active tree with activePath replaced by the
// proposed content, and pushes it to the proposed branch.
func (g *EnvironmentOperations) MergeWithOursStrategyForPath(ctx context.Context, proposedBranch, activeBranch, activePath string) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	tree, err := g.overlayTree(ctx, repoPath, "origin/"+activeBranch, "origin/"+proposedBranch, activePath)
	if err != nil {
		return fmt.Errorf("failed to build path-scoped tree for branch %q: %w", proposedBranch, err)
	}
	msg := "Resolve conflicts for " + activePath
	commitOut, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "commit-tree", tree,
		"-p", "origin/"+proposedBranch, "-p", "origin/"+activeBranch, "-m", msg)
	if err != nil {
		return fmt.Errorf("failed to create path-scoped merge commit for branch %q: %w", proposedBranch, err)
	}
	return g.pushProposedAfterMerge(ctx, repoPath, strings.TrimSpace(commitOut), proposedBranch)
}

// overlayTree builds a tree equal to base with p replaced by source's content at p (B27a), using a throwaway index.
func (g *EnvironmentOperations) overlayTree(ctx context.Context, repoPath, base, source, p string) (string, error) {
	f, err := os.CreateTemp("", tempIndexPattern)
	if err != nil {
		return "", fmt.Errorf("failed to create temporary index: %w", err)
	}
	indexPath := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(indexPath) }()
	indexEnv := []string{"GIT_INDEX_FILE=" + indexPath}

	if _, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "read-tree", base); err != nil {
		return "", fmt.Errorf("git read-tree %q failed: %w", base, err)
	}
	literal := ":(literal)" + p
	if _, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "rm", "-r", "-f", "--cached", "--ignore-unmatch", "--", literal); err != nil {
		return "", fmt.Errorf("git rm %q failed: %w", p, err)
	}
	lsOut, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "ls-tree", source, "--", literal)
	if err != nil {
		return "", fmt.Errorf("git ls-tree %q failed: %w", source, err)
	}
	if strings.TrimSpace(lsOut) != "" {
		if _, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "read-tree", "-i", "--prefix="+p+"/", source+":"+p); err != nil {
			return "", fmt.Errorf("git read-tree --prefix=%s/ failed: %w", p, err)
		}
	}
	treeOut, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("git write-tree failed: %w", err)
	}
	return strings.TrimSpace(treeOut), nil
}

// GetRevListFirstParent lists up to maxCount first-parent commits starting at revision.
func (g *EnvironmentOperations) GetRevListFirstParent(ctx context.Context, revision string, maxCount int) ([]string, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return nil, err
	}
	stdout, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", maxCount), revision)
	if err != nil {
		return nil, fmt.Errorf("failed to get rev-list first parent for %q: %w", revision, err)
	}
	out := strings.TrimSpace(stdout)
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// CommitIsAncestor reports whether ancestor is a strict ancestor of descendant.
func (g *EnvironmentOperations) CommitIsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if ancestor == "" || descendant == "" || ancestor == descendant {
		return false, nil
	}
	repoPath, err := g.repoPath()
	if err != nil {
		return false, err
	}
	_, _, err = runCmd(ctx, g.gap, repoPath, nil, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("failed to check whether %q is an ancestor of %q: %w", ancestor, descendant, err)
}

// GetCommitParents returns the parents of sha, first parent first.
func (g *EnvironmentOperations) GetCommitParents(ctx context.Context, sha string) ([]string, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return nil, err
	}
	stdout, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "log", "-1", "--format=%P", sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get parents for sha %q: %w (stderr: %s)", sha, err, strings.TrimSpace(stderr))
	}
	return strings.Fields(stdout), nil
}

// CommitExists reports whether sha names a commit in the clone. False when there is no clone.
func (g *EnvironmentOperations) CommitExists(ctx context.Context, sha string) bool {
	repoPath := g.ClonePath()
	if repoPath == "" {
		return false
	}
	_, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// ---------------------------------------------------------------------------------------------------------------------
// Notes
// ---------------------------------------------------------------------------------------------------------------------

// LoadHistoryNotes is a best-effort prefetch of promotion-history notes into the history-note cache.
func (g *EnvironmentOperations) LoadHistoryNotes(ctx context.Context, shas ...string) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var toLoad []string
	for _, sha := range shas {
		key := strings.ToLower(sha)
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := g.historyNotes[key]; ok {
			continue
		}
		if !fullObjectID.MatchString(key) {
			continue
		}
		toLoad = append(toLoad, key)
	}
	if len(toLoad) == 0 {
		return nil
	}
	notes, err := g.runNotesBatch(ctx, repoPath, toLoad)
	if err != nil {
		log.FromContext(ctx).V(4).Info("best-effort history note prefetch failed", "shas", toLoad, "error", err.Error())
		return nil
	}
	for sha, text := range notes {
		g.historyNotes[strings.ToLower(sha)] = text
	}
	return nil
}

// FetchNotes brings both local notes refs in line with the remote, fetching only refs that differ.
func (g *EnvironmentOperations) FetchNotes(ctx context.Context) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	refs := []string{HydratorNotesRef, PromoterHistoryNotesRef}
	remote := map[string]string{}
	var toProbe []string
	for _, ref := range refs {
		if sha, ok := g.remoteSnapshot[ref]; ok {
			remote[ref] = sha
			delete(g.remoteSnapshot, ref)
		} else {
			toProbe = append(toProbe, ref)
		}
	}
	if len(toProbe) > 0 {
		probed, probeErr := lsRemoteRefs(ctx, g.gap, g.gitRepo, toProbe)
		if probeErr != nil {
			log.FromContext(ctx).V(4).Info("notes ls-remote probe failed; fetching notes unconditionally", "error", probeErr.Error())
			for _, ref := range refs {
				if err := g.fetchNotesRef(ctx, repoPath, ref); err != nil {
					return err
				}
			}
			return nil
		}
		maps.Copy(remote, probed)
	}

	local, err := g.readLocalRefs(ctx, refs...)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		remoteSha := remote[ref]
		if remoteSha == "" {
			if local[ref] != "" {
				if err := g.deleteLocalNotesRef(ctx, repoPath, ref); err != nil {
					return err
				}
			}
			continue
		}
		if remoteSha == local[ref] {
			continue
		}
		if err := g.fetchNotesRef(ctx, repoPath, ref); err != nil {
			return err
		}
	}
	return nil
}

// fetchNotesRef force-fetches one notes ref (B35).
func (g *EnvironmentOperations) fetchNotesRef(ctx context.Context, repoPath, ref string) error {
	start := time.Now()
	_, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "fetch", "origin", "+"+ref+":"+ref)
	delete(g.localRefs, ref)
	if err != nil && strings.Contains(stderr, "couldn't find remote ref") {
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultSuccess, time.Since(start))
		return g.deleteLocalNotesRef(ctx, repoPath, ref)
	}
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return fmt.Errorf("failed to fetch git notes for ref %q: %w", ref, err)
	}
	return nil
}

// deleteLocalNotesRef deletes a local notes ref (B35a).
func (g *EnvironmentOperations) deleteLocalNotesRef(ctx context.Context, repoPath, ref string) error {
	_, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "update-ref", "-d", ref)
	delete(g.localRefs, ref)
	if ref == PromoterHistoryNotesRef {
		clear(g.historyNotes)
	}
	if err != nil {
		return fmt.Errorf("failed to delete local notes ref %q: %w (stderr: %s)", ref, err, strings.TrimSpace(stderr))
	}
	return nil
}

// PromotionHistoryNotesMatchSnapshot reports whether the local history notes ref equals the snapshot's remote tip.
func (g *EnvironmentOperations) PromotionHistoryNotesMatchSnapshot(ctx context.Context) (bool, error) {
	remoteSha, ok := g.remoteSnapshot[PromoterHistoryNotesRef]
	if !ok {
		return false, nil
	}
	local, err := g.readLocalRefs(ctx, PromoterHistoryNotesRef)
	if err != nil {
		return false, err
	}
	return local[PromoterHistoryNotesRef] == remoteSha, nil
}

func isNoNoteError(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "no note found")
}

// GetHydratorNote returns the hydrator note on sha, nil when there is none or it is not valid JSON.
func (g *EnvironmentOperations) GetHydratorNote(ctx context.Context, sha string) (*HydratorMetadata, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return nil, err
	}
	stdout, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "notes", "--ref="+HydratorNotesRef, "show", sha)
	if err != nil {
		if isNoNoteError(stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read git note for sha %q: %w", sha, err)
	}
	var md HydratorMetadata
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &md); err != nil {
		log.FromContext(ctx).V(4).Info("ignoring invalid hydrator note", "sha", sha, "error", err.Error())
		return nil, nil
	}
	return &md, nil
}

// FindMatchingHydratorNote returns the note on startSha, or the first note within maxAncestors first-parent
// commits whose DrySha equals expectedDrySha.
func (g *EnvironmentOperations) FindMatchingHydratorNote(ctx context.Context, startSha, expectedDrySha string, maxAncestors int) (*HydratorMetadata, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return nil, err
	}
	tip, err := g.GetHydratorNote(ctx, startSha)
	if err != nil {
		return nil, err
	}
	if tip != nil {
		return tip, nil
	}
	if expectedDrySha == "" {
		return nil, nil
	}
	stdout, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "notes", "--ref="+HydratorNotesRef, "list")
	if err != nil {
		return nil, fmt.Errorf("failed to list notes in %q: %w (stderr: %s)", HydratorNotesRef, err, strings.TrimSpace(stderr))
	}
	noted := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			noted[strings.ToLower(fields[1])] = true
		}
	}
	if len(noted) == 0 {
		return nil, nil
	}
	commits, err := g.GetRevListFirstParent(ctx, startSha, maxAncestors)
	if err != nil {
		return nil, err
	}
	for _, c := range commits {
		if c == startSha || !noted[strings.ToLower(c)] {
			continue
		}
		note, err := g.GetHydratorNote(ctx, c)
		if err != nil {
			return nil, err
		}
		if note != nil && note.DrySha == expectedDrySha {
			return note, nil
		}
	}
	return nil, nil
}

// GetHistoryNote returns the promotion-history note of sha, nil when absent, blank or invalid JSON.
func (g *EnvironmentOperations) GetHistoryNote(ctx context.Context, sha string) (map[string][]string, error) {
	repoPath, err := g.repoPath()
	if err != nil {
		return nil, err
	}
	text, ok := g.historyNotes[strings.ToLower(sha)]
	if !ok {
		stdout, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "notes", "--ref="+PromoterHistoryNotesRef, "show", sha)
		if err != nil {
			if isNoNoteError(stderr) {
				return nil, nil
			}
			return nil, fmt.Errorf("failed to read history note for sha %q: %w", sha, err)
		}
		text = stdout
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	var result map[string][]string
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		log.FromContext(ctx).V(4).Info("ignoring invalid history note", "sha", sha, "error", err.Error())
		return nil, nil
	}
	return result, nil
}

func isRetryablePushError(stderr string) bool {
	for _, s := range []string{"non-fast-forward", "fetch first", "[rejected]", "cannot lock ref", "remote rejected"} {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
}

// SetHistoryNote writes payload as the promotion-history note of sha and pushes the notes ref, retrying when the
// push is rejected because the remote moved.
func (g *EnvironmentOperations) SetHistoryNote(ctx context.Context, sha string, payload map[string][]string) error {
	repoPath, err := g.repoPath()
	if err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal history note for sha %q: %w", sha, err)
	}
	var lastErr error
	for attempt := 1; attempt <= historyNoteAttempts; attempt++ {
		if err := g.fetchNotesRef(ctx, repoPath, PromoterHistoryNotesRef); err != nil {
			return err
		}
		_, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "notes", "--ref="+PromoterHistoryNotesRef, "add", "-f", "-m", string(data), sha)
		delete(g.localRefs, PromoterHistoryNotesRef)
		delete(g.historyNotes, strings.ToLower(sha))
		if err != nil {
			return fmt.Errorf("failed to add history note for sha %q: %w", sha, err)
		}

		start := time.Now()
		_, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "push", "origin", PromoterHistoryNotesRef+":"+PromoterHistoryNotesRef)
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationPushNotes, metrics.GitOperationResultFromError(err), time.Since(start))
		if err == nil {
			delete(g.remoteSnapshot, PromoterHistoryNotesRef)
			return nil
		}
		if !isRetryablePushError(stderr) {
			return fmt.Errorf("failed to push history note for sha %q: %w", sha, err)
		}
		lastErr = err
		log.FromContext(ctx).V(4).Info("history note push rejected; retrying", "sha", sha, "attempt", attempt, "error", err.Error())
		if attempt < historyNoteAttempts {
			timer := time.NewTimer(wait.Jitter(time.Duration(attempt)*historyNoteBaseDelay, 1.0))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return fmt.Errorf("failed to push history note after %d attempts: %w", historyNoteAttempts, lastErr)
}

// ---------------------------------------------------------------------------------------------------------------------
// Trailers
// ---------------------------------------------------------------------------------------------------------------------

// AddTrailerToCommitMessage appends "key: value" with `git interpret-trailers`. Uses no clone.
func AddTrailerToCommitMessage(ctx context.Context, commitMessage, trailerKey, trailerValue string) (string, error) {
	cmd := exec.CommandContext(ctx, gitBin, "interpret-trailers", "--trailer", trailerKey+": "+trailerValue)
	cmd.Stdin = strings.NewReader(commitMessage)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to run git interpret-trailers: %w (stderr: %s)", err, strings.TrimSpace(errBuf.String()))
	}
	return strings.TrimSpace(outBuf.String()), nil
}

// ParseTrailersFromMessage parses trailers with `git interpret-trailers --only-trailers`. Uses no clone.
func ParseTrailersFromMessage(ctx context.Context, commitMessage string) (map[string][]string, error) {
	cmd := exec.CommandContext(ctx, gitBin, "interpret-trailers", "--only-trailers")
	cmd.Stdin = strings.NewReader(commitMessage)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("failed to run git interpret-trailers: %w", err)
	}
	return parseTrailerLines(outBuf.String()), nil
}

// promotionTrailers returns the history note of sha when it parses to a non-empty map, else its commit trailers (B44).
func (g *EnvironmentOperations) promotionTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	note, err := g.GetHistoryNote(ctx, sha)
	if err != nil {
		return nil, err
	}
	if len(note) > 0 {
		return note, nil
	}
	return g.GetTrailers(ctx, sha)
}

func hasNonEmpty(values []string) bool {
	return slices.ContainsFunc(values, func(v string) bool { return v != "" })
}

// ---------------------------------------------------------------------------------------------------------------------
// Restore
// ---------------------------------------------------------------------------------------------------------------------

// revParse resolves rev with `git rev-parse --verify`.
func (g *EnvironmentOperations) revParse(ctx context.Context, repoPath, rev string) (string, error) {
	stdout, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "rev-parse", "--verify", rev)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %q: %w (stderr: %s)", rev, err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout), nil
}

// RestoreActiveBranch moves the active branch to a new commit whose tree (or activePath subtree) equals targetSha's.
func (g *EnvironmentOperations) RestoreActiveBranch(ctx context.Context, activeBranch, activePath, targetSha string) (RestoreResult, error) {
	logger := log.FromContext(ctx)
	repoPath, err := g.repoPath()
	if err != nil {
		return RestoreResult{}, err
	}

	// 1. Snapshot remote refs (best effort).
	if err := g.SnapshotRemoteRefs(ctx, activeBranch); err != nil {
		logger.V(4).Info("failed to snapshot remote refs before restore", "branch", activeBranch, "error", err.Error())
	}

	// 2. Active tip.
	activeTip, err := g.GetBranchSha(ctx, activeBranch, "")
	if err != nil {
		return RestoreResult{}, err
	}

	// 3. Target must be in the active branch's history.
	if _, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "cat-file", "-e", targetSha+"^{commit}"); err != nil {
		return RestoreResult{}, fmt.Errorf("%q is not a commit in the history of active branch %q (it is not in the history of active branch %q): %w (stderr: %s)",
			targetSha, activeBranch, activeBranch, err, strings.TrimSpace(stderr))
	}
	if targetSha != activeTip {
		isAncestor, err := g.CommitIsAncestor(ctx, targetSha, activeTip)
		if err != nil {
			return RestoreResult{}, err
		}
		if !isAncestor {
			return RestoreResult{}, fmt.Errorf("commit %q is not in the history of active branch %q; only a version that was on the active branch can be restored",
				targetSha, activeBranch)
		}
	}

	// 4. Notes.
	if err := g.FetchNotes(ctx); err != nil {
		return RestoreResult{}, fmt.Errorf("failed to fetch git notes: %w", err)
	}
	if err := g.LoadHistoryNotes(ctx, activeTip, targetSha); err != nil {
		return RestoreResult{}, fmt.Errorf("failed to prefetch history notes: %w", err)
	}

	// 5. Trees.
	var wantTree string
	if activePath == "" {
		wantTree, err = g.revParse(ctx, repoPath, targetSha+"^{tree}")
	} else {
		wantTree, err = g.overlayTree(ctx, repoPath, "origin/"+activeBranch, targetSha, activePath)
		if err != nil {
			err = fmt.Errorf("failed to build restore tree for %q at %q: %w", activeBranch, activePath, err)
		}
	}
	if err != nil {
		return RestoreResult{}, err
	}
	tipTree, err := g.revParse(ctx, repoPath, activeTip+"^{tree}")
	if err != nil {
		return RestoreResult{}, err
	}

	// 6. Already restored?
	already := false
	if tipTree == wantTree {
		trailers, err := g.promotionTrailers(ctx, activeTip)
		if err != nil {
			return RestoreResult{}, err
		}
		if v := trailers[constants.TrailerRestoredFrom]; len(v) > 0 && v[0] == targetSha {
			already = true
		}
		if !already {
			return RestoreResult{ActiveSha: activeTip, Unchanged: true}, nil
		}
	}

	// 7. Create the restore commit, or reuse the tip.
	var restoreSha string
	if !already {
		restoreSha, err = g.createRestoreCommit(ctx, repoPath, activeBranch, activeTip, targetSha, wantTree)
		if err != nil {
			return RestoreResult{}, err
		}
	} else {
		note, err := g.GetHistoryNote(ctx, activeTip)
		if err != nil {
			return RestoreResult{}, err
		}
		if hasNonEmpty(note[constants.TrailerRestoreUnblockedAt]) {
			return RestoreResult{}, &RestoreAlreadyReleasedError{ActiveTip: activeTip, TargetSha: targetSha}
		}
		restoreSha = activeTip
	}

	// 8. Blocked dry SHA from the commit the restore moved off.
	rolledBack := activeTip
	if already {
		parents, err := g.GetCommitParents(ctx, activeTip)
		if err != nil {
			return RestoreResult{}, err
		}
		if len(parents) > 0 {
			rolledBack = parents[0]
		}
	}
	meta, err := g.GetShaMetadataFromFile(ctx, rolledBack, activePath)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("failed to read hydrator metadata for active branch %q at %q: %w", activeBranch, rolledBack, err)
	}

	return RestoreResult{ActiveSha: restoreSha, BlockedDrySha: meta.Sha}, nil
}

// createRestoreCommit creates the restore commit, writes its note and pushes it to the active branch (B46–B50).
func (g *EnvironmentOperations) createRestoreCommit(ctx context.Context, repoPath, activeBranch, activeTip, targetSha, wantTree string) (string, error) {
	isRestore, err := g.CommitIsRestore(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("failed to check whether %q is a restore commit: %w", targetSha, err)
	}
	if isRestore {
		return "", fmt.Errorf("commit %q carries %s and cannot be restored to", targetSha, constants.TrailerRestoredFrom)
	}

	targetTrailers, err := g.GetTrailers(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("read commit trailers for %q: %w", targetSha, err)
	}
	short := targetSha
	if len(short) > 7 {
		short = short[:7]
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "Restore %s to %s\n\n", activeBranch, short)
	keys := slices.Sorted(maps.Keys(targetTrailers))
	for _, k := range keys {
		if k == constants.TrailerRestoredFrom {
			continue
		}
		for _, v := range targetTrailers[k] {
			fmt.Fprintf(&msg, "%s: %s\n", k, v)
		}
	}
	fmt.Fprintf(&msg, "%s: %s\n", constants.TrailerRestoredFrom, targetSha)

	commitOut, stderr, err := runCmd(ctx, g.gap, repoPath, nil, nil, "commit-tree", wantTree, "-p", activeTip, "-m", msg.String())
	if err != nil {
		return "", fmt.Errorf("failed to create restore commit for %q: commit-tree: %w (stderr: %s)", activeBranch, err, strings.TrimSpace(stderr))
	}
	restoreSha := strings.TrimSpace(commitOut)

	// Note before push (B48).
	base, err := g.GetHistoryNote(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("read promotion-history note for %q: %w", targetSha, err)
	}
	if len(base) == 0 {
		base = targetTrailers
	}
	note := make(map[string][]string, len(base)+1)
	for k, v := range base {
		note[k] = slices.Clone(v)
	}
	note[constants.TrailerRestoredFrom] = []string{targetSha}
	if err := g.SetHistoryNote(ctx, restoreSha, note); err != nil {
		return "", fmt.Errorf("write restore note for %q: %w", restoreSha, err)
	}

	_, stderr, err = runCmd(ctx, g.gap, repoPath, nil, nil, "push",
		"--force-with-lease="+branchRef(activeBranch)+":"+activeTip, "origin", restoreSha+":"+branchRef(activeBranch))
	delete(g.remoteSnapshot, branchRef(activeBranch))
	delete(g.localRefs, trackingRef(activeBranch))
	if err != nil {
		return "", fmt.Errorf("failed to push %s to %q: %w (stderr: %s)", restoreSha, activeBranch, err, strings.TrimSpace(stderr))
	}
	return restoreSha, nil
}

// CommitIsRestore reports whether sha's promotion trailers carry a non-empty Promoter-restored-from.
func (g *EnvironmentOperations) CommitIsRestore(ctx context.Context, sha string) (bool, error) {
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return false, err
	}
	return hasNonEmpty(trailers[constants.TrailerRestoredFrom]), nil
}

// RestoreBlockState reports whether sha is a restore commit, what it restored, whether it was unblocked, and the
// dry SHA of the commit it moved off.
func (g *EnvironmentOperations) RestoreBlockState(ctx context.Context, sha, activePath string) (RestoreBlock, error) {
	if sha == "" {
		return RestoreBlock{}, nil
	}
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	restoredFrom := trailers[constants.TrailerRestoredFrom]
	if !hasNonEmpty(restoredFrom) {
		return RestoreBlock{}, nil
	}
	state := RestoreBlock{IsRestore: true, RestoredFrom: restoredFrom[0]}

	note, err := g.GetHistoryNote(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	state.Unblocked = hasNonEmpty(note[constants.TrailerRestoreUnblockedAt])

	parents, err := g.GetCommitParents(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	if len(parents) > 0 {
		meta, err := g.GetShaMetadataFromFile(ctx, parents[0], activePath)
		if err != nil {
			return RestoreBlock{}, fmt.Errorf("failed to read hydrator metadata for restore parent %q: %w", parents[0], err)
		}
		state.BlockedDrySha = meta.Sha
	}
	return state, nil
}

// UnblockRestore records Promoter-restore-unblocked-at on the restore commit's history note. Returns false when sha
// is not a restore commit.
func (g *EnvironmentOperations) UnblockRestore(ctx context.Context, restoreSha string, at time.Time) (bool, error) {
	isRestore, err := g.CommitIsRestore(ctx, restoreSha)
	if err != nil {
		return false, err
	}
	if !isRestore {
		return false, nil
	}
	note, err := g.GetHistoryNote(ctx, restoreSha)
	if err != nil {
		return false, err
	}
	if hasNonEmpty(note[constants.TrailerRestoreUnblockedAt]) {
		return true, nil
	}
	base := note
	if len(base) == 0 {
		base, err = g.GetTrailers(ctx, restoreSha)
		if err != nil {
			return false, fmt.Errorf("read commit trailers for %q: %w", restoreSha, err)
		}
	}
	payload := make(map[string][]string, len(base)+1)
	for k, v := range base {
		payload[k] = slices.Clone(v)
	}
	payload[constants.TrailerRestoreUnblockedAt] = []string{at.UTC().Format(time.RFC3339)}
	if err := g.SetHistoryNote(ctx, restoreSha, payload); err != nil {
		return false, fmt.Errorf("write %s for %q: %w", constants.TrailerRestoreUnblockedAt, restoreSha, err)
	}
	return true, nil
}
