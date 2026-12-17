// Package git implements all git access of the promoter by shelling out to the git CLI against a bare
// partial clone that is private to one caller identity.
//
// Maintainer rule: never add a work tree to a clone, and never run checkout, switch, reset, pull, merge,
// add or commit in it. Everything is object-database plumbing.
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

const (
	// HydratorNotesRef is the git-notes ref holding hydrator metadata.
	HydratorNotesRef = "refs/notes/hydrator.metadata"
	// PromoterHistoryNotesRef is the git-notes ref holding promotion history.
	PromoterHistoryNotesRef = "refs/notes/promoter.history"
	// MaxHydratorNoteFirstParentWalk is the default maxAncestors for FindMatchingHydratorNote.
	MaxHydratorNoteFirstParentWalk = 32
)

const (
	hydratorMetadataFile = "hydrator.metadata"
	conflictMemoSize     = 4096
	historyNoteAttempts  = 3
	historyNoteBaseDelay = 50 * time.Millisecond
	tempIndexPattern     = "promoter-index-*"
	startFailureStderr   = "failed to start"
)

// cloneConfig is appended to the config of every new clone (B4).
const cloneConfig = `[remote "origin"]
	promisor = true
	partialclonefilter = blob:none
[extensions]
	partialClone = origin
[user]
	name = GitOps Promoter
	email = GitOpsPromoter@argoproj.io
`

// gitBin is the path of the git executable. All git subprocesses run this path.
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

// proxyEnvKeys are copied from the process environment into git subprocesses when non-empty (B8).
var proxyEnvKeys = []string{
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
	"GIT_SSL_CAINFO", "SSL_CERT_FILE",
}

// conflictKey keys the process-wide HasConflict memo.
type conflictKey struct {
	repoURL     string
	activeSha   string
	proposedSha string
}

// conflictMemo is the process-wide HasConflict memo (B24, B25).
var conflictMemo = struct {
	sync.Mutex
	entries map[conflictKey]bool
}{entries: map[conflictKey]bool{}}

func conflictMemoGet(key conflictKey) (bool, bool) {
	conflictMemo.Lock()
	defer conflictMemo.Unlock()
	v, ok := conflictMemo.entries[key]
	return v, ok
}

func conflictMemoPut(key conflictKey, value bool) {
	conflictMemo.Lock()
	defer conflictMemo.Unlock()
	if _, ok := conflictMemo.entries[key]; !ok && len(conflictMemo.entries) >= conflictMemoSize {
		conflictMemo.entries = make(map[conflictKey]bool, conflictMemoSize)
	}
	conflictMemo.entries[key] = value
}

// EnvironmentOperations operates on one identity's clone. It is not safe for concurrent use.
type EnvironmentOperations struct {
	gap      scms.GitOperationsProvider
	gitRepo  *v1alpha1.GitRepository
	identity string

	// remoteRefs is the remote snapshot: full ref name -> remote SHA ("" = probed and absent).
	remoteRefs map[string]string
	// localRefs is the local ref cache: full ref name -> local SHA ("" = absent).
	localRefs map[string]string
	// commits is the commit cache keyed by lowercase SHA.
	commits map[string]commitObject
	// blobs is the blob cache keyed by "<rev>:<path>".
	blobs map[string]blobObject
	// historyNotes is the history-note cache keyed by lowercase SHA (raw note text, "" = no note).
	historyNotes map[string]string
}

// NewEnvironmentOperations returns an instance with empty caches. It does no I/O.
func NewEnvironmentOperations(gitRepo *v1alpha1.GitRepository, gap scms.GitOperationsProvider, identity string) *EnvironmentOperations {
	return &EnvironmentOperations{
		gap:          gap,
		gitRepo:      gitRepo,
		identity:     identity,
		remoteRefs:   map[string]string{},
		localRefs:    map[string]string{},
		commits:      map[string]commitObject{},
		blobs:        map[string]blobObject{},
		historyNotes: map[string]string{},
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

// Error implements error (E3).
func (e *MalformedHydratorMetadataError) Error() string {
	return fmt.Sprintf("could not unmarshal metadata file %q at revision %q: %v", e.Path, e.Revision, e.Err)
}

// Unwrap returns the underlying JSON error.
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

// RestoreAlreadyReleasedError reports that the active tip already restores TargetSha and was unblocked.
type RestoreAlreadyReleasedError struct {
	ActiveTip string
	TargetSha string
}

// Error implements error (E8).
func (e *RestoreAlreadyReleasedError) Error() string {
	return fmt.Sprintf("active tip %q already restores %q and carries %s; it cannot be restored again until the active branch moves",
		e.ActiveTip, e.TargetSha, constants.TrailerRestoreUnblockedAt)
}

// ---------------------------------------------------------------------------------------------------
// Process and environment
// ---------------------------------------------------------------------------------------------------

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

// execGit runs `git <args...>` (B8, B9). It returns stdout, stderr, the error formatted per E1 and the
// underlying error without the stderr text.
func execGit(ctx context.Context, gap scms.GitOperationsProvider, directory string, stdin io.Reader, extraEnv []string, args ...string) (stdout, stderr string, err, rawErr error) {
	user, err := gap.GetUser(ctx)
	if err != nil {
		err = fmt.Errorf("failed to get user: %w", err)
		return "", "", err, err
	}
	token, err := gap.GetToken(ctx)
	if err != nil {
		err = fmt.Errorf("failed to get token: %w", err)
		return "", "", err, err
	}
	env := gitChildEnv(user, token, extraEnv)
	if hp, ok := gap.(scms.GitHTTPHeaderProvider); ok {
		urlPrefix, header, hErr := hp.GetGitHTTPHeader(ctx)
		if hErr != nil {
			hErr = fmt.Errorf("failed to get git HTTP header: %w", hErr)
			return "", "", hErr, hErr
		}
		if header != "" {
			env = append(env, gitHTTPHeaderEnv(urlPrefix, header)...)
		}
	}

	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = directory
	cmd.Env = env
	cmd.Stdin = stdin
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	if startErr := cmd.Start(); startErr != nil {
		startErr = fmt.Errorf("failed to start git command: %w", startErr)
		return "", startFailureStderr, startErr, startErr
	}
	waitErr := cmd.Wait()
	stdout = outBuf.String()
	stderr = errBuf.String()
	if waitErr != nil {
		if trimmed := strings.TrimSpace(stderr); trimmed != "" {
			return stdout, stderr, fmt.Errorf("%w: %s", waitErr, trimmed), waitErr
		}
		return stdout, stderr, waitErr, waitErr
	}
	return stdout, stderr, nil, nil
}

// runCmdWithEnv runs `git <args...>` in directory with gitChildEnv plus the optional header env.
func runCmdWithEnv(ctx context.Context, gap scms.GitOperationsProvider, directory string, extraEnv []string, args ...string) (string, string, error) {
	stdout, stderr, err, _ := execGit(ctx, gap, directory, nil, extraEnv, args...)
	return stdout, stderr, err
}

// runGit runs git in this instance's clone directory.
func (g *EnvironmentOperations) runGit(ctx context.Context, stdin io.Reader, extraEnv []string, args ...string) (string, string, error) {
	stdout, stderr, err, _ := execGit(ctx, g.gap, g.ClonePath(), stdin, extraEnv, args...)
	return stdout, stderr, err
}

// runGitRaw is runGit but returns the underlying error without the stderr text, for messages that
// append the stderr themselves.
func (g *EnvironmentOperations) runGitRaw(ctx context.Context, extraEnv []string, args ...string) (string, string, error) {
	stdout, stderr, _, raw := execGit(ctx, g.gap, g.ClonePath(), nil, extraEnv, args...)
	return stdout, stderr, raw
}

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// ---------------------------------------------------------------------------------------------------
// Clone
// ---------------------------------------------------------------------------------------------------

func (g *EnvironmentOperations) repoURL() string {
	return g.gap.GetGitHttpsRepoUrl(*g.gitRepo)
}

func (g *EnvironmentOperations) key() gitpaths.Key {
	return gitpaths.Key{RepoURL: g.repoURL(), Identity: g.identity}
}

func (g *EnvironmentOperations) noRepoPathError() error {
	return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
}

// requireClone returns the clone path or E2.
func (g *EnvironmentOperations) requireClone() (string, error) {
	p := g.ClonePath()
	if p == "" {
		return "", g.noRepoPathError()
	}
	return p, nil
}

// ClonePath returns the path of this identity's clone, "" when none is registered.
func (g *EnvironmentOperations) ClonePath() string {
	return gitpaths.Get(g.key())
}

// CloneRepo creates and registers this identity's bare partial clone unless it already exists.
func (g *EnvironmentOperations) CloneRepo(ctx context.Context) error {
	if g.ClonePath() != "" {
		return nil
	}
	start := time.Now()
	err := g.cloneRepo(ctx)
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationClone, metrics.GitOperationResultFromError(err), time.Since(start))
	return err
}

func (g *EnvironmentOperations) cloneRepo(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "*")
	if err != nil {
		return fmt.Errorf("failed to create temp directory for clone: %w", err)
	}
	if err := g.initClone(ctx, dir); err != nil {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return fmt.Errorf("%w (failed to remove incomplete clone %q: %w)", err, dir, rmErr)
		}
		return err
	}
	gitpaths.Set(g.key(), dir)
	log.FromContext(ctx).V(4).Info("created bare partial clone", "path", dir, "identity", g.identity)
	return nil
}

func (g *EnvironmentOperations) initClone(ctx context.Context, dir string) error {
	if _, _, _, raw := execGit(ctx, g.gap, dir, nil, nil, "init", "--bare"); raw != nil {
		return fmt.Errorf("git init --bare failed: %w", raw)
	}
	if _, _, _, raw := execGit(ctx, g.gap, dir, nil, nil, "config", "remote.origin.url", g.repoURL()); raw != nil {
		return fmt.Errorf("git config remote.origin.url failed: %w", raw)
	}
	f, err := os.OpenFile(filepath.Join(dir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("failed to open clone config: %w", err)
	}
	if _, err := f.WriteString(cloneConfig); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to write clone config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to write clone config: %w", err)
	}
	return nil
}

// RemoveClone unregisters and deletes this identity's clone.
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

// ---------------------------------------------------------------------------------------------------
// Refs
// ---------------------------------------------------------------------------------------------------

func branchRef(branch string) string   { return "refs/heads/" + branch }
func trackingRef(branch string) string { return "refs/remotes/origin/" + branch }

// lsRemoteRefs runs one `git ls-remote <url> <refs...>` and returns every requested ref, "" when absent.
func lsRemoteRefs(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, refs []string) (map[string]string, error) {
	start := time.Now()
	args := append([]string{"ls-remote", gap.GetGitHttpsRepoUrl(*gitRepo)}, refs...)
	stdout, _, err := runCmdWithEnv(ctx, gap, "", nil, args...)
	metrics.RecordGitOperation(gitRepo, metrics.GitOperationLsRemote, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return nil, fmt.Errorf("git ls-remote failed: %w", err)
	}
	wanted := make(map[string]struct{}, len(refs))
	result := make(map[string]string, len(refs))
	for _, r := range refs {
		wanted[r] = struct{}{}
		result[r] = ""
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if _, ok := wanted[ref]; ok {
			result[ref] = strings.TrimSpace(sha)
		}
	}
	return result, nil
}

// readLocalRefs returns the local SHAs of the given full ref names ("" = absent), through the local
// ref cache (B10a).
func (g *EnvironmentOperations) readLocalRefs(ctx context.Context, refs ...string) (map[string]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	var missing []string
	for _, r := range refs {
		if _, ok := g.localRefs[r]; !ok && !slices.Contains(missing, r) {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		args := append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, missing...)
		stdout, _, err := g.runGit(ctx, nil, nil, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to read local refs: %w", err)
		}
		found := map[string]string{}
		for line := range strings.SplitSeq(stdout, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			sha, ref, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			found[ref] = sha
		}
		for _, r := range missing {
			g.localRefs[r] = found[r]
		}
	}
	result := make(map[string]string, len(refs))
	for _, r := range refs {
		result[r] = g.localRefs[r]
	}
	return result, nil
}

func (g *EnvironmentOperations) localRef(ctx context.Context, ref string) (string, error) {
	refs, err := g.readLocalRefs(ctx, ref)
	if err != nil {
		return "", err
	}
	return refs[ref], nil
}

// SnapshotRemoteRefs records the remote tips of the given branches and of both notes refs (B10).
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
	maps.Copy(g.remoteRefs, remote)

	if g.ClonePath() == "" {
		return nil
	}
	local := make([]string, 0, len(branches)+2)
	for _, b := range branches {
		local = append(local, trackingRef(b))
	}
	local = append(local, HydratorNotesRef, PromoterHistoryNotesRef)
	for _, r := range local {
		delete(g.localRefs, r)
	}
	if _, err := g.readLocalRefs(ctx, local...); err != nil {
		log.FromContext(ctx).V(4).Info("failed to read local refs after remote snapshot", "error", err.Error())
	}
	return nil
}

// FetchBranch fetches one branch into its tracking ref (B11).
func (g *EnvironmentOperations) FetchBranch(ctx context.Context, branch string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	start := time.Now()
	_, _, err := g.runGit(ctx, nil, nil, "fetch", "origin", "+"+branchRef(branch)+":"+trackingRef(branch))
	delete(g.localRefs, trackingRef(branch))
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetch, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return fmt.Errorf("failed to fetch branch %q: %w", branch, err)
	}
	return nil
}

// GetBranchSha returns the tip SHA of origin/<branch>, fetching only when needed (B12).
func (g *EnvironmentOperations) GetBranchSha(ctx context.Context, branch, lastKnownHydratedSha string) (string, error) {
	if _, err := g.requireClone(); err != nil {
		return "", err
	}
	remoteSha, ok := g.remoteRefs[branchRef(branch)]
	if !ok && lastKnownHydratedSha != "" {
		probe, err := LsRemote(ctx, g.gap, g.gitRepo, branch)
		if err != nil {
			log.FromContext(ctx).V(4).Info("ls-remote probe failed, fetching", "branch", branch, "error", err.Error())
		} else {
			remoteSha = probe[branch]
		}
	}
	if remoteSha != "" {
		local, err := g.localRef(ctx, trackingRef(branch))
		if err == nil && local != "" && strings.EqualFold(local, remoteSha) {
			return remoteSha, nil
		}
	}
	if err := g.FetchBranch(ctx, branch); err != nil {
		return "", err
	}
	stdout, _, err := g.runGit(ctx, nil, nil, "rev-parse", "origin/"+branch)
	if err != nil {
		return "", fmt.Errorf("failed to get SHA for branch %q: %w", branch, err)
	}
	return strings.TrimSpace(stdout), nil
}

// LsRemote resolves branch names to SHAs with one `git ls-remote --heads` (B13).
func LsRemote(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, branches ...string) (map[string]string, error) {
	start := time.Now()
	args := append([]string{"ls-remote", "--heads", gap.GetGitHttpsRepoUrl(*gitRepo)}, branches...)
	stdout, _, err := runCmdWithEnv(ctx, gap, "", nil, args...)
	metrics.RecordGitOperation(gitRepo, metrics.GitOperationLsRemote, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return nil, fmt.Errorf("git ls-remote failed: %w", err)
	}

	trimmed := strings.TrimSpace(stdout)
	var lines []string
	if trimmed != "" {
		for line := range strings.SplitSeq(trimmed, "\n") {
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
		}
	}

	if len(lines) != len(branches) {
		found := map[string]struct{}{}
		for _, line := range lines {
			if _, ref, ok := strings.Cut(line, "\t"); ok {
				found[strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/")] = struct{}{}
			}
		}
		var missing []string
		for _, b := range branches {
			if _, ok := found[b]; !ok {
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

// ---------------------------------------------------------------------------------------------------
// Commit and blob reads
// ---------------------------------------------------------------------------------------------------

// LoadCommits prefetches commit records in one batch; failures are ignored (B16).
func (g *EnvironmentOperations) LoadCommits(ctx context.Context, shas ...string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	g.prefetchCommits(ctx, shas)
	return nil
}

// GetShaMetadataFromGit returns the commit metadata of sha (B18).
func (g *EnvironmentOperations) GetShaMetadataFromGit(ctx context.Context, sha string) (v1alpha1.CommitShaState, error) {
	if _, err := g.requireClone(); err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	rec, err := g.getCommit(ctx, sha)
	if err != nil {
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to get commit metadata for hydrated SHA %q: %w", sha, err)
	}
	return rec.State, nil
}

// GetTrailers returns the commit-message trailers of sha (B19). The map must be treated as read-only.
func (g *EnvironmentOperations) GetTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	rec, err := g.getCommit(ctx, sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get commit message for sha %q: %w", sha, err)
	}
	return rec.trailers, nil
}

func metadataPath(activePath string) string {
	if activePath == "" {
		return hydratorMetadataFile
	}
	return path.Join(activePath, hydratorMetadataFile)
}

// GetShaMetadataFromFile reads the hydrator.metadata file of sha (B20).
func (g *EnvironmentOperations) GetShaMetadataFromFile(ctx context.Context, sha, activePath string) (v1alpha1.CommitShaState, error) {
	if _, err := g.requireClone(); err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	p := metadataPath(activePath)
	request := sha + ":" + p
	blob, err := g.readBlob(ctx, request)
	if err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	if blob.Missing {
		if _, ok := g.commits[strings.ToLower(sha)]; ok || g.CommitExists(ctx, sha) {
			return v1alpha1.CommitShaState{}, nil
		}
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to read hydrator.metadata from commit %q: blob %q is missing", sha, request)
	}
	var meta HydratorMetadata
	if err := json.Unmarshal(blob.Data, &meta); err != nil {
		return v1alpha1.CommitShaState{}, &MalformedHydratorMetadataError{Revision: sha, Path: p, Err: err}
	}
	return v1alpha1.CommitShaState{
		Sha:        meta.DrySha,
		CommitTime: meta.Date,
		RepoURL:    strings.TrimSuffix(g.repoURL(), ".git"),
		Author:     meta.Author,
		Subject:    meta.Subject,
		Body:       meta.Body,
		References: meta.References,
	}, nil
}

// LoadCommitAndMetadataBlobs prefetches metadata blobs and commit records (B21).
func (g *EnvironmentOperations) LoadCommitAndMetadataBlobs(ctx context.Context, activePath string, shas ...string) error {
	if _, err := g.requireClone(); err != nil {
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
	if err := g.loadBlobs(ctx, requests); err != nil {
		return err
	}
	g.prefetchCommits(ctx, shas)
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Conflicts and merges
// ---------------------------------------------------------------------------------------------------

// HasConflict reports whether merging origin/<proposed> into origin/<active> conflicts (B24).
func (g *EnvironmentOperations) HasConflict(ctx context.Context, proposedBranch, activeBranch string) (bool, error) {
	if _, err := g.requireClone(); err != nil {
		return false, err
	}
	activeRev := "origin/" + activeBranch
	proposedRev := "origin/" + proposedBranch
	var memoKey *conflictKey
	if tips, err := g.readLocalRefs(ctx, trackingRef(activeBranch), trackingRef(proposedBranch)); err == nil {
		activeSha := tips[trackingRef(activeBranch)]
		proposedSha := tips[trackingRef(proposedBranch)]
		if activeSha != "" && proposedSha != "" {
			activeRev, proposedRev = activeSha, proposedSha
			memoKey = &conflictKey{repoURL: g.repoURL(), activeSha: activeSha, proposedSha: proposedSha}
			if v, ok := conflictMemoGet(*memoKey); ok {
				return v, nil
			}
		}
	}

	stdout, stderr, err := g.runGit(ctx, nil, nil, "merge-tree", "--write-tree", activeRev, proposedRev)
	var conflict bool
	switch {
	case err == nil:
		conflict = false
	case strings.Contains(stderr, "refusing to merge unrelated histories"):
		conflict = true
	case strings.Contains(stdout, "CONFLICT"):
		conflict = true
	default:
		return false, fmt.Errorf("failed to run merge-tree for branches %q and %q: %w", activeBranch, proposedBranch, err)
	}
	if memoKey != nil {
		conflictMemoPut(*memoKey, conflict)
	}
	return conflict, nil
}

// pushProposed pushes commit to refs/heads/<proposed> and invalidates the caches (B26).
func (g *EnvironmentOperations) pushProposed(ctx context.Context, commit, proposedBranch string) error {
	_, stderr, err := g.runGitRaw(ctx, nil, "push", "origin", commit+":"+branchRef(proposedBranch))
	delete(g.remoteRefs, branchRef(proposedBranch))
	delete(g.localRefs, trackingRef(proposedBranch))
	if err != nil {
		return fmt.Errorf("failed to push merged branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	return nil
}

// MergeWithOursStrategy records active as merged into proposed while keeping proposed's tree (B26).
func (g *EnvironmentOperations) MergeWithOursStrategy(ctx context.Context, proposedBranch, activeBranch string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	stdout, stderr, err := g.runGitRaw(ctx, nil, "rev-parse", "origin/"+proposedBranch+"^{tree}")
	if err != nil {
		return fmt.Errorf("failed to resolve tree for branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	tree := strings.TrimSpace(stdout)
	stdout, _, err = g.runGit(ctx, nil, nil, "commit-tree", tree,
		"-p", "origin/"+proposedBranch, "-p", "origin/"+activeBranch,
		"-m", fmt.Sprintf("Merge %s into %s (ours)", activeBranch, proposedBranch))
	if err != nil {
		return fmt.Errorf("failed to create 'ours' merge commit for branch %q: %w", proposedBranch, err)
	}
	return g.pushProposed(ctx, strings.TrimSpace(stdout), proposedBranch)
}

// MergeWithOursStrategyForPath merges active into proposed taking proposed's content only at activePath (B27).
func (g *EnvironmentOperations) MergeWithOursStrategyForPath(ctx context.Context, proposedBranch, activeBranch, activePath string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	tree, err := g.overlayTree(ctx, "origin/"+activeBranch, "origin/"+proposedBranch, activePath)
	if err != nil {
		return fmt.Errorf("failed to build path-scoped tree for branch %q: %w", proposedBranch, err)
	}
	stdout, _, err := g.runGit(ctx, nil, nil, "commit-tree", tree,
		"-p", "origin/"+proposedBranch, "-p", "origin/"+activeBranch,
		"-m", "Resolve conflicts for "+activePath)
	if err != nil {
		return fmt.Errorf("failed to create path-scoped merge commit for branch %q: %w", proposedBranch, err)
	}
	return g.pushProposed(ctx, strings.TrimSpace(stdout), proposedBranch)
}

// overlayTree builds a tree equal to base except that p is replaced by source's content at p (B27a).
func (g *EnvironmentOperations) overlayTree(ctx context.Context, base, source, p string) (string, error) {
	f, err := os.CreateTemp("", tempIndexPattern)
	if err != nil {
		return "", fmt.Errorf("failed to create temporary index: %w", err)
	}
	indexPath := f.Name()
	_ = f.Close()
	// git refuses to read an empty file as an index; let it create the file itself.
	_ = os.Remove(indexPath)
	defer func() {
		_ = os.Remove(indexPath)
		_ = os.Remove(indexPath + ".lock")
	}()
	indexEnv := []string{"GIT_INDEX_FILE=" + indexPath}
	pathspec := ":(literal)" + p

	if _, _, err := g.runGit(ctx, nil, indexEnv, "read-tree", base); err != nil {
		return "", fmt.Errorf("read-tree %q: %w", base, err)
	}
	if _, _, err := g.runGit(ctx, nil, indexEnv, "rm", "-r", "-f", "--cached", "--ignore-unmatch", "--", pathspec); err != nil {
		return "", fmt.Errorf("remove %q from index: %w", p, err)
	}
	lsOut, _, err := g.runGit(ctx, nil, nil, "ls-tree", source, "--", pathspec)
	if err != nil {
		return "", fmt.Errorf("ls-tree %q: %w", source, err)
	}
	if strings.TrimSpace(lsOut) != "" {
		if _, _, err := g.runGit(ctx, nil, indexEnv, "read-tree", "-i", "--prefix="+p+"/", source+":"+p); err != nil {
			return "", fmt.Errorf("read-tree %q at %q: %w", source, p, err)
		}
	}
	stdout, _, err := g.runGit(ctx, nil, indexEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write-tree: %w", err)
	}
	return strings.TrimSpace(stdout), nil
}

// GetRevListFirstParent lists up to maxCount first-parent commits starting at revision (B28).
func (g *EnvironmentOperations) GetRevListFirstParent(ctx context.Context, revision string, maxCount int) ([]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	stdout, _, err := g.runGit(ctx, nil, nil, "rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", maxCount), revision)
	if err != nil {
		return nil, fmt.Errorf("failed to get rev-list first parent for %q: %w", revision, err)
	}
	out := strings.TrimSpace(stdout)
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// CommitIsAncestor reports whether ancestor is a strict ancestor of descendant (B29).
func (g *EnvironmentOperations) CommitIsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if ancestor == "" || descendant == "" || ancestor == descendant {
		return false, nil
	}
	if _, err := g.requireClone(); err != nil {
		return false, err
	}
	_, _, err := g.runGit(ctx, nil, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if exitCode(err) == 1 {
		return false, nil
	}
	return false, fmt.Errorf("failed to check whether %q is an ancestor of %q: %w", ancestor, descendant, err)
}

// GetCommitParents returns the parents of sha, first parent first (B30).
func (g *EnvironmentOperations) GetCommitParents(ctx context.Context, sha string) ([]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	stdout, stderr, err := g.runGitRaw(ctx, nil, "log", "-1", "--format=%P", sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get parents for sha %q: %w (stderr: %s)", sha, err, strings.TrimSpace(stderr))
	}
	return strings.Fields(stdout), nil
}

// CommitExists reports whether sha names a commit available to the clone (B31).
func (g *EnvironmentOperations) CommitExists(ctx context.Context, sha string) bool {
	if g.ClonePath() == "" || sha == "" {
		return false
	}
	_, _, err := g.runGit(ctx, nil, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// ---------------------------------------------------------------------------------------------------
// Notes
// ---------------------------------------------------------------------------------------------------

// LoadHistoryNotes prefetches promotion-history notes in one batch; failures are ignored (B33).
func (g *EnvironmentOperations) LoadHistoryNotes(ctx context.Context, shas ...string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	seen := map[string]struct{}{}
	var batch []string
	for _, sha := range shas {
		key := strings.ToLower(sha)
		if _, ok := g.historyNotes[key]; ok {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if !fullObjectID.MatchString(key) {
			continue
		}
		batch = append(batch, key)
	}
	if len(batch) == 0 {
		return nil
	}
	notes, err := g.runNotesBatch(ctx, batch)
	if err != nil {
		log.FromContext(ctx).V(4).Info("best-effort history note prefetch failed", "count", len(batch), "error", err.Error())
		return nil
	}
	for sha, text := range notes {
		g.historyNotes[strings.ToLower(sha)] = text
	}
	return nil
}

// FetchNotes brings both notes refs in line with the remote, fetching only when needed (B34).
func (g *EnvironmentOperations) FetchNotes(ctx context.Context) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	notesRefs := []string{HydratorNotesRef, PromoterHistoryNotesRef}
	remote := map[string]string{}
	var probe []string
	for _, ref := range notesRefs {
		if sha, ok := g.remoteRefs[ref]; ok {
			remote[ref] = sha
			delete(g.remoteRefs, ref)
		} else {
			probe = append(probe, ref)
		}
	}
	if len(probe) > 0 {
		probed, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, probe)
		if err != nil {
			log.FromContext(ctx).V(4).Info("notes ref probe failed, fetching unconditionally", "error", err.Error())
			for _, ref := range notesRefs {
				if err := g.fetchNotesRef(ctx, ref); err != nil {
					return err
				}
			}
			return nil
		}
		maps.Copy(remote, probed)
	}
	local, err := g.readLocalRefs(ctx, notesRefs...)
	if err != nil {
		return err
	}
	for _, ref := range notesRefs {
		remoteSha := remote[ref]
		localSha := local[ref]
		switch {
		case remoteSha == "":
			if localSha != "" {
				if err := g.deleteLocalNotesRef(ctx, ref); err != nil {
					return err
				}
			}
		case strings.EqualFold(remoteSha, localSha):
			// Up to date.
		default:
			if err := g.fetchNotesRef(ctx, ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// fetchNotesRef force-fetches one notes ref (B35).
func (g *EnvironmentOperations) fetchNotesRef(ctx context.Context, ref string) error {
	start := time.Now()
	_, stderr, err := g.runGit(ctx, nil, nil, "fetch", "origin", "+"+ref+":"+ref)
	delete(g.localRefs, ref)
	if err != nil && strings.Contains(stderr, "couldn't find remote ref") {
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultSuccess, time.Since(start))
		return g.deleteLocalNotesRef(ctx, ref)
	}
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return fmt.Errorf("failed to fetch git notes for ref %q: %w", ref, err)
	}
	return nil
}

// deleteLocalNotesRef deletes a local notes ref (B35a).
func (g *EnvironmentOperations) deleteLocalNotesRef(ctx context.Context, ref string) error {
	_, stderr, err := g.runGitRaw(ctx, nil, "update-ref", "-d", ref)
	delete(g.localRefs, ref)
	if ref == PromoterHistoryNotesRef {
		clear(g.historyNotes)
	}
	if err != nil {
		return fmt.Errorf("failed to delete local notes ref %q: %w (stderr: %s)", ref, err, strings.TrimSpace(stderr))
	}
	return nil
}

// PromotionHistoryNotesMatchSnapshot reports whether the local history notes ref equals the snapshot (B36).
func (g *EnvironmentOperations) PromotionHistoryNotesMatchSnapshot(ctx context.Context) (bool, error) {
	remoteSha, ok := g.remoteRefs[PromoterHistoryNotesRef]
	if !ok {
		return false, nil
	}
	localSha, err := g.localRef(ctx, PromoterHistoryNotesRef)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(localSha, remoteSha), nil
}

// isNoNoteError reports whether a `git notes show` failure means "no note".
func isNoNoteError(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "no note found")
}

// GetHydratorNote returns the hydrator note of sha, nil when absent or invalid (B37).
func (g *EnvironmentOperations) GetHydratorNote(ctx context.Context, sha string) (*HydratorMetadata, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	stdout, stderr, err := g.runGit(ctx, nil, nil, "notes", "--ref="+HydratorNotesRef, "show", sha)
	if err != nil {
		if isNoNoteError(stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read git note for sha %q: %w", sha, err)
	}
	var meta HydratorMetadata
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &meta); err != nil {
		return nil, nil
	}
	return &meta, nil
}

// FindMatchingHydratorNote finds the hydrator note for startSha or a first-parent ancestor (B38).
func (g *EnvironmentOperations) FindMatchingHydratorNote(ctx context.Context, startSha, expectedDrySha string, maxAncestors int) (*HydratorMetadata, error) {
	note, err := g.GetHydratorNote(ctx, startSha)
	if err != nil {
		return nil, err
	}
	if note != nil {
		return note, nil
	}
	if expectedDrySha == "" {
		return nil, nil
	}
	stdout, stderr, err := g.runGitRaw(ctx, nil, "notes", "--ref="+HydratorNotesRef, "list")
	if err != nil {
		return nil, fmt.Errorf("failed to list notes in %q: %w (stderr: %s)", HydratorNotesRef, err, strings.TrimSpace(stderr))
	}
	noted := map[string]struct{}{}
	for line := range strings.SplitSeq(stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		noted[strings.ToLower(fields[1])] = struct{}{}
	}
	if len(noted) == 0 {
		return nil, nil
	}
	shas, err := g.GetRevListFirstParent(ctx, startSha, maxAncestors)
	if err != nil {
		return nil, err
	}
	for _, sha := range shas {
		if strings.EqualFold(sha, startSha) {
			continue
		}
		if _, ok := noted[strings.ToLower(sha)]; !ok {
			continue
		}
		candidate, err := g.GetHydratorNote(ctx, sha)
		if err != nil {
			return nil, err
		}
		if candidate != nil && candidate.DrySha == expectedDrySha {
			return candidate, nil
		}
	}
	return nil, nil
}

// GetHistoryNote returns the promotion-history note of sha, nil when absent, blank or invalid (B39).
func (g *EnvironmentOperations) GetHistoryNote(ctx context.Context, sha string) (map[string][]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	text, ok := g.historyNotes[strings.ToLower(sha)]
	if !ok {
		stdout, stderr, err := g.runGit(ctx, nil, nil, "notes", "--ref="+PromoterHistoryNotesRef, "show", sha)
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
	var payload map[string][]string
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return nil, nil
	}
	return payload, nil
}

// isRetryablePushError reports whether a failed notes push was rejected because the remote moved.
func isRetryablePushError(stderr string) bool {
	for _, s := range []string{"non-fast-forward", "fetch first", "[rejected]", "cannot lock ref", "remote rejected"} {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
}

// SetHistoryNote writes and pushes the promotion-history note of sha, retrying rejected pushes (B40).
func (g *EnvironmentOperations) SetHistoryNote(ctx context.Context, sha string, payload map[string][]string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal history note for sha %q: %w", sha, err)
	}
	var lastErr error
	for attempt := 1; attempt <= historyNoteAttempts; attempt++ {
		if err := g.fetchNotesRef(ctx, PromoterHistoryNotesRef); err != nil {
			return err
		}
		_, _, err := g.runGit(ctx, nil, nil, "notes", "--ref="+PromoterHistoryNotesRef, "add", "-f", "-m", string(data), sha)
		delete(g.localRefs, PromoterHistoryNotesRef)
		delete(g.historyNotes, strings.ToLower(sha))
		if err != nil {
			return fmt.Errorf("failed to add history note for sha %q: %w", sha, err)
		}

		start := time.Now()
		_, stderr, err := g.runGit(ctx, nil, nil, "push", "origin", PromoterHistoryNotesRef+":"+PromoterHistoryNotesRef)
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationPushNotes, metrics.GitOperationResultFromError(err), time.Since(start))
		if err == nil {
			delete(g.remoteRefs, PromoterHistoryNotesRef)
			return nil
		}
		if !isRetryablePushError(stderr) {
			return fmt.Errorf("failed to push history note for sha %q: %w", sha, err)
		}
		lastErr = err
		log.FromContext(ctx).V(4).Info("history note push rejected, retrying", "sha", sha, "attempt", attempt, "error", err.Error())
		if attempt == historyNoteAttempts {
			break
		}
		timer := time.NewTimer(wait.Jitter(time.Duration(attempt)*historyNoteBaseDelay, 1.0))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("failed to push history note after %d attempts: %w", historyNoteAttempts, lastErr)
}

// ---------------------------------------------------------------------------------------------------
// Trailers
// ---------------------------------------------------------------------------------------------------

// runInterpretTrailers runs `git interpret-trailers` with no special environment and no clone.
func runInterpretTrailers(ctx context.Context, stdin string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, gitBin, append([]string{"interpret-trailers"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// AddTrailerToCommitMessage appends "key: value" to commitMessage with `git interpret-trailers` (B42).
func AddTrailerToCommitMessage(ctx context.Context, commitMessage, trailerKey, trailerValue string) (string, error) {
	stdout, stderr, err := runInterpretTrailers(ctx, commitMessage, "--trailer", trailerKey+": "+trailerValue)
	if err != nil {
		return "", fmt.Errorf("failed to run git interpret-trailers: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout), nil
}

// ParseTrailersFromMessage parses the trailers of commitMessage with `git interpret-trailers --only-trailers` (B43).
func ParseTrailersFromMessage(ctx context.Context, commitMessage string) (map[string][]string, error) {
	stdout, _, err := runInterpretTrailers(ctx, commitMessage, "--only-trailers")
	if err != nil {
		return nil, fmt.Errorf("failed to run git interpret-trailers: %w", err)
	}
	return parseTrailerLines(stdout), nil
}

// promotionTrailers returns the history note of sha when it is a non-empty map, else its commit
// trailers (B44).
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

func copyTrailers(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in)+1)
	for k, v := range in {
		out[k] = slices.Clone(v)
	}
	return out
}

func firstValue(trailers map[string][]string, key string) string {
	if v := trailers[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func hasNonEmpty(trailers map[string][]string, key string) bool {
	return slices.ContainsFunc(trailers[key], func(s string) bool { return s != "" })
}

// ---------------------------------------------------------------------------------------------------
// Restore
// ---------------------------------------------------------------------------------------------------

// revParse resolves rev with `git rev-parse --verify`.
func (g *EnvironmentOperations) revParse(ctx context.Context, rev string) (string, error) {
	stdout, stderr, err := g.runGitRaw(ctx, nil, "rev-parse", "--verify", rev)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %q: %w (stderr: %s)", rev, err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout), nil
}

// RestoreActiveBranch puts the content of targetSha back on activeBranch as a new restore commit (B45).
func (g *EnvironmentOperations) RestoreActiveBranch(ctx context.Context, activeBranch, activePath, targetSha string) (RestoreResult, error) {
	logger := log.FromContext(ctx)
	if _, err := g.requireClone(); err != nil {
		return RestoreResult{}, err
	}

	// 1. Snapshot.
	if err := g.SnapshotRemoteRefs(ctx, activeBranch); err != nil {
		logger.Info("failed to snapshot remote refs before restore", "branch", activeBranch, "error", err.Error())
	}

	// 2. Active tip.
	activeTip, err := g.GetBranchSha(ctx, activeBranch, "")
	if err != nil {
		return RestoreResult{}, err
	}

	// 3. Target must be in the active branch's history.
	if _, stderr, err := g.runGitRaw(ctx, nil, "cat-file", "-e", targetSha+"^{commit}"); err != nil {
		return RestoreResult{}, fmt.Errorf("%q is not a commit in the history of active branch %q (it is not in the history of active branch %q or is not a commit): %w (stderr: %s)",
			targetSha, activeBranch, activeBranch, err, strings.TrimSpace(stderr))
	}
	if !strings.EqualFold(targetSha, activeTip) {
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
		wantTree, err = g.revParse(ctx, targetSha+"^{tree}")
	} else {
		wantTree, err = g.overlayTree(ctx, "origin/"+activeBranch, targetSha, activePath)
		if err != nil {
			err = fmt.Errorf("failed to build path-scoped tree for restore of %q: %w", targetSha, err)
		}
	}
	if err != nil {
		return RestoreResult{}, err
	}
	tipTree, err := g.revParse(ctx, activeTip+"^{tree}")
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
		if v := firstValue(trailers, constants.TrailerRestoredFrom); v != "" && strings.EqualFold(v, targetSha) {
			already = true
		}
		if !already {
			return RestoreResult{ActiveSha: activeTip, Unchanged: true}, nil
		}
	}

	// 7. Write the restore commit, or accept the existing one.
	var restoreSha string
	if already {
		note, err := g.GetHistoryNote(ctx, activeTip)
		if err != nil {
			return RestoreResult{}, err
		}
		if hasNonEmpty(note, constants.TrailerRestoreUnblockedAt) {
			return RestoreResult{}, &RestoreAlreadyReleasedError{ActiveTip: activeTip, TargetSha: targetSha}
		}
		restoreSha = activeTip
	} else {
		restoreSha, err = g.createRestore(ctx, activeBranch, activeTip, targetSha, wantTree)
		if err != nil {
			return RestoreResult{}, err
		}
	}

	// 8. The dry SHA the restore blocks.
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

// createRestore writes the restore commit, its history note and pushes the active branch (B46–B50).
func (g *EnvironmentOperations) createRestore(ctx context.Context, activeBranch, activeTip, targetSha, wantTree string) (string, error) {
	isRestore, err := g.CommitIsRestore(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("failed to check whether %q is a restore commit: %w", targetSha, err)
	}
	if isRestore {
		return "", fmt.Errorf("commit %q carries %s and cannot be restored to", targetSha, constants.TrailerRestoredFrom)
	}

	commitTrailers, err := g.GetTrailers(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("read commit trailers for %q: %w", targetSha, err)
	}

	short := targetSha
	if len(short) > 7 {
		short = short[:7]
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "Restore %s to %s\n\n", activeBranch, short)
	keys := slices.Sorted(maps.Keys(commitTrailers))
	for _, k := range keys {
		if k == constants.TrailerRestoredFrom {
			continue
		}
		for _, v := range commitTrailers[k] {
			fmt.Fprintf(&msg, "%s: %s\n", k, v)
		}
	}
	fmt.Fprintf(&msg, "%s: %s\n", constants.TrailerRestoredFrom, targetSha)

	stdout, stderr, err := g.runGitRaw(ctx, nil, "commit-tree", wantTree, "-p", activeTip, "-m", msg.String())
	if err != nil {
		return "", fmt.Errorf("failed to create restore commit for %q: commit-tree: %w (stderr: %s)", activeBranch, err, strings.TrimSpace(stderr))
	}
	restoreSha := strings.TrimSpace(stdout)

	// The note is written before the branch is pushed (B48).
	base, err := g.GetHistoryNote(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("read promotion-history note for %q: %w", targetSha, err)
	}
	if len(base) == 0 {
		base = commitTrailers
	}
	note := copyTrailers(base)
	note[constants.TrailerRestoredFrom] = []string{targetSha}
	if err := g.SetHistoryNote(ctx, restoreSha, note); err != nil {
		return "", fmt.Errorf("write restore note for %q: %w", restoreSha, err)
	}

	_, stderr, err = g.runGitRaw(ctx, nil, "push",
		"--force-with-lease="+branchRef(activeBranch)+":"+activeTip,
		"origin", restoreSha+":"+branchRef(activeBranch))
	delete(g.remoteRefs, branchRef(activeBranch))
	delete(g.localRefs, trackingRef(activeBranch))
	if err != nil {
		return "", fmt.Errorf("failed to push %s to %q: %w (stderr: %s)", restoreSha, activeBranch, err, strings.TrimSpace(stderr))
	}
	return restoreSha, nil
}

// CommitIsRestore reports whether sha's promotion trailers carry Promoter-restored-from (B56).
func (g *EnvironmentOperations) CommitIsRestore(ctx context.Context, sha string) (bool, error) {
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return false, err
	}
	return hasNonEmpty(trailers, constants.TrailerRestoredFrom), nil
}

// RestoreBlockState describes the restore state of sha (B57).
func (g *EnvironmentOperations) RestoreBlockState(ctx context.Context, sha, activePath string) (RestoreBlock, error) {
	if sha == "" {
		return RestoreBlock{}, nil
	}
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	if !hasNonEmpty(trailers, constants.TrailerRestoredFrom) {
		return RestoreBlock{}, nil
	}
	state := RestoreBlock{IsRestore: true, RestoredFrom: firstValue(trailers, constants.TrailerRestoredFrom)}

	note, err := g.GetHistoryNote(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	state.Unblocked = hasNonEmpty(note, constants.TrailerRestoreUnblockedAt)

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

// UnblockRestore records Promoter-restore-unblocked-at in the restore commit's history note (B58).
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
	if hasNonEmpty(note, constants.TrailerRestoreUnblockedAt) {
		return true, nil
	}
	base := note
	if len(base) == 0 {
		base, err = g.GetTrailers(ctx, restoreSha)
		if err != nil {
			return false, fmt.Errorf("read commit trailers for %q: %w", restoreSha, err)
		}
	}
	payload := copyTrailers(base)
	payload[constants.TrailerRestoreUnblockedAt] = []string{at.UTC().Format(time.RFC3339)}
	if err := g.SetHistoryNote(ctx, restoreSha, payload); err != nil {
		return false, fmt.Errorf("write %s for %q: %w", constants.TrailerRestoreUnblockedAt, restoreSha, err)
	}
	return true, nil
}
