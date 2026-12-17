// Package git implements every git access of the promoter by shelling out to the git CLI against bare partial
// clones that are private to one caller identity.
//
// Maintainer rule: a clone never gets a work tree. Never run checkout, switch, reset, pull, merge, add or commit in
// it; everything here is object-database plumbing (fetch, rev-parse, cat-file, merge-tree, read-tree, write-tree,
// commit-tree, notes, push).
package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
)

// HydratorMetadata is the content of a hydrator.metadata file or hydrator note.
type HydratorMetadata = v1alpha1.HydratorMetadata

const (
	// HydratorNotesRef is the git-notes ref the hydrator writes its metadata to.
	HydratorNotesRef = "refs/notes/hydrator.metadata"
	// PromoterHistoryNotesRef is the git-notes ref the promoter writes promotion history to.
	PromoterHistoryNotesRef = "refs/notes/promoter.history"
	// MaxHydratorNoteFirstParentWalk is the default maxAncestors for FindMatchingHydratorNote.
	MaxHydratorNoteFirstParentWalk = 32
)

const (
	trackingRefPrefix  = "refs/remotes/origin/"
	branchRefPrefix    = "refs/heads/"
	metadataFileName   = "hydrator.metadata"
	conflictMemoMax    = 4096
	historyNoteRetries = 3
	historyNoteBackoff = 50 * time.Millisecond
	// cloneConfigSuffix is appended verbatim to the config of every new clone.
	cloneConfigSuffix = "[remote \"origin\"]\n" +
		"\tpromisor = true\n" +
		"\tpartialclonefilter = blob:none\n" +
		"[extensions]\n" +
		"\tpartialClone = origin\n" +
		"[user]\n" +
		"\tname = GitOps Promoter\n" +
		"\temail = GitOpsPromoter@argoproj.io\n"
)

// proxyRelatedEnvVars are the process environment variables passed through to git subprocesses when non-empty.
var proxyRelatedEnvVars = []string{
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "GIT_SSL_CAINFO", "SSL_CERT_FILE",
}

// gitBin is the absolute path of the git executable. All git subprocesses run it.
var gitBin = mustLookPathGit()

// fullObjectID matches a complete lowercase SHA-1 or SHA-256 object ID.
var fullObjectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

var (
	referenceShaPattern     = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)
	referenceRepoURLPattern = regexp.MustCompile(`^(https?://.*)?$`)
)

func mustLookPathGit() string {
	p, err := exec.LookPath("git")
	if err != nil {
		panic(fmt.Sprintf("git executable not found in PATH: %v", err))
	}
	return p
}

// TrackingRef returns the full name of the clone's remote-tracking ref for branch.
func TrackingRef(branch string) string {
	return trackingRefPrefix + branch
}

func branchRef(branch string) string {
	return branchRefPrefix + branch
}

// EnvironmentOperations operates on one identity's clone of a repository. It is not safe for concurrent use; distinct
// identities are independent.
type EnvironmentOperations struct {
	gap      scms.GitOperationsProvider
	gitRepo  *v1alpha1.GitRepository
	identity string

	// remoteSnapshot maps full ref names to remote SHAs ("" = probed and absent).
	remoteSnapshot map[string]string
	// localRefs maps full ref names to local SHAs ("" = absent).
	localRefs map[string]string
	// commitCache is keyed by lowercase SHA.
	commitCache map[string]commitObject
	// blobCache is keyed by the cat-file request "<rev>:<path>".
	blobCache map[string]blobObject
	// historyNotes is keyed by lowercase SHA and holds the raw note text ("" = no note).
	historyNotes map[string]string
}

// NewEnvironmentOperations returns an EnvironmentOperations with empty caches. It does no I/O.
func NewEnvironmentOperations(gitRepo *v1alpha1.GitRepository, gap scms.GitOperationsProvider, identity string) *EnvironmentOperations {
	return &EnvironmentOperations{
		gap:            gap,
		gitRepo:        gitRepo,
		identity:       identity,
		remoteSnapshot: map[string]string{},
		localRefs:      map[string]string{},
		commitCache:    map[string]commitObject{},
		blobCache:      map[string]blobObject{},
		historyNotes:   map[string]string{},
	}
}

func (g *EnvironmentOperations) repoURL() string {
	return g.gap.GetGitHttpsRepoUrl(*g.gitRepo)
}

func (g *EnvironmentOperations) key() gitpaths.Key {
	return gitpaths.Key{RepoURL: g.repoURL(), Identity: g.identity}
}

func (g *EnvironmentOperations) noRepoPathError() error {
	return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
}

// requireClone returns the clone path or the "no repo path" error.
func (g *EnvironmentOperations) requireClone() (string, error) {
	p := g.ClonePath()
	if p == "" {
		return "", g.noRepoPathError()
	}
	return p, nil
}

// ClonePath returns the path of this identity's clone, or "" when there is none.
func (g *EnvironmentOperations) ClonePath() string {
	return gitpaths.Get(g.key())
}

// ---------------------------------------------------------------------------------------------------------------
// Process execution
// ---------------------------------------------------------------------------------------------------------------

// gitChildEnv builds the complete environment of a git subprocess.
func gitChildEnv(user, token string, extraEnv []string) []string {
	env := []string{
		"GIT_ASKPASS=promoter_askpass.sh",
		"GIT_USERNAME=" + user,
		"GIT_PASSWORD=" + token,
		"PATH=" + os.Getenv("PATH"),
		"GIT_TERMINAL_PROMPT=0",
	}
	for _, k := range proxyRelatedEnvVars {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return append(env, extraEnv...)
}

// gitHTTPHeaderEnv returns the environment entries that make git send header to URLs under urlPrefix.
func gitHTTPHeaderEnv(urlPrefix, header string) []string {
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + urlPrefix + ".extraHeader",
		"GIT_CONFIG_VALUE_0=" + header,
	}
}

// buildEnv resolves credentials (and the optional HTTP header) and returns the subprocess environment.
func buildEnv(ctx context.Context, gap scms.GitOperationsProvider, extraEnv []string) ([]string, error) {
	user, err := gap.GetUser(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get user: %w", err)
	}
	token, err := gap.GetToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get token: %w", err)
	}
	env := gitChildEnv(user, token, extraEnv)
	if hp, ok := gap.(scms.GitHTTPHeaderProvider); ok {
		urlPrefix, header, err := hp.GetGitHTTPHeader(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get git HTTP header: %w", err)
		}
		if header != "" {
			env = append(env, gitHTTPHeaderEnv(urlPrefix, header)...)
		}
	}
	return env, nil
}

// execGit runs git and returns stdout, stderr and the unwrapped error (exec error without stderr).
func execGit(ctx context.Context, gap scms.GitOperationsProvider, directory string, stdin io.Reader, extraEnv []string, args ...string) (string, string, error) {
	env, err := buildEnv(ctx, gap, extraEnv)
	if err != nil {
		return "", "", err
	}
	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = directory
	cmd.Env = env
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", "failed to start", fmt.Errorf("failed to start git command: %w", err)
	}
	err = cmd.Wait()
	return stdout.String(), stderr.String(), err
}

// runCmd runs git; a failing command's error carries git's stderr.
func runCmd(ctx context.Context, gap scms.GitOperationsProvider, directory string, stdin io.Reader, extraEnv []string, args ...string) (string, string, error) {
	stdout, stderr, err := execGit(ctx, gap, directory, stdin, extraEnv, args...)
	if err != nil {
		var exitErr *exec.ExitError
		if stderr != "" && errors.As(err, &exitErr) {
			return stdout, stderr, fmt.Errorf("%w: %s", err, stderr)
		}
		return stdout, stderr, err
	}
	return stdout, stderr, nil
}

// runCmdWithEnv runs `git <args...>` in directory with gitChildEnv(user, token, extraEnv) plus the optional header env.
func runCmdWithEnv(ctx context.Context, gap scms.GitOperationsProvider, directory string, extraEnv []string, args ...string) (string, string, error) {
	return runCmd(ctx, gap, directory, nil, extraEnv, args...)
}

// git runs a git command in this identity's clone.
func (g *EnvironmentOperations) git(ctx context.Context, args ...string) (string, string, error) {
	repoPath, err := g.requireClone()
	if err != nil {
		return "", "", err
	}
	return runCmd(ctx, g.gap, repoPath, nil, nil, args...)
}

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// ---------------------------------------------------------------------------------------------------------------
// Clone
// ---------------------------------------------------------------------------------------------------------------

// CloneRepo creates this identity's bare partial clone unless one is registered already. Nothing is fetched.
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
		return fmt.Errorf("failed to create clone directory: %w", err)
	}
	if err := g.initClone(ctx, dir); err != nil {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return fmt.Errorf("%w (failed to remove incomplete clone %q: %w)", err, dir, rmErr)
		}
		return err
	}
	gitpaths.Set(g.key(), dir)
	log.FromContext(ctx).V(4).Info("Created bare partial clone", "repo", g.gitRepo.Name, "identity", g.identity, "path", dir)
	return nil
}

func (g *EnvironmentOperations) initClone(ctx context.Context, dir string) error {
	if _, _, err := execGit(ctx, g.gap, dir, nil, nil, "init", "--bare"); err != nil {
		return fmt.Errorf("git init --bare failed: %w", err)
	}
	if _, _, err := execGit(ctx, g.gap, dir, nil, nil, "config", "remote.origin.url", g.repoURL()); err != nil {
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
		return fmt.Errorf("failed to write clone config: %w", err)
	}
	return nil
}

// RemoveClone unregisters and deletes this identity's clone. It is a no-op without a clone.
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

// ---------------------------------------------------------------------------------------------------------------
// Branches and remote probing
// ---------------------------------------------------------------------------------------------------------------

// lsRemoteRefs runs one `git ls-remote <url> <refs...>` and returns the exact matches of refs.
func lsRemoteRefs(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, refs []string) (map[string]string, error) {
	start := time.Now()
	args := append([]string{"ls-remote", gap.GetGitHttpsRepoUrl(*gitRepo)}, refs...)
	stdout, _, err := runCmd(ctx, gap, "", nil, nil, args...)
	metrics.RecordGitOperation(gitRepo, metrics.GitOperationLsRemote, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]struct{}, len(refs))
	for _, r := range refs {
		wanted[r] = struct{}{}
	}
	result := make(map[string]string, len(refs))
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		ref = strings.TrimSpace(ref)
		if _, ok := wanted[ref]; !ok {
			continue
		}
		result[ref] = strings.TrimSpace(sha)
	}
	return result, nil
}

// LsRemote resolves branch names to SHAs with one `git ls-remote` of their full ref names. Uses no clone.
func LsRemote(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, branches ...string) (map[string]string, error) {
	refs := make([]string, len(branches))
	for i, b := range branches {
		refs[i] = branchRef(b)
	}
	found, err := lsRemoteRefs(ctx, gap, gitRepo, refs)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(branches))
	var missing []string
	for _, b := range branches {
		sha, ok := found[branchRef(b)]
		if !ok {
			missing = append(missing, b)
			continue
		}
		result[b] = sha
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing branches: [%s] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)", strings.Join(missing, ", "))
	}
	return result, nil
}

// SnapshotRemoteRefs records the remote tips of the given branches and of both notes refs with one ls-remote.
func (g *EnvironmentOperations) SnapshotRemoteRefs(ctx context.Context, branches ...string) error {
	refs := make([]string, 0, len(branches)+2)
	for _, b := range branches {
		refs = append(refs, branchRef(b))
	}
	refs = append(refs, HydratorNotesRef, PromoterHistoryNotesRef)
	found, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, refs)
	if err != nil {
		return err
	}
	for _, r := range refs {
		g.remoteSnapshot[r] = found[r]
	}
	if g.ClonePath() != "" {
		local := make([]string, 0, len(branches)+2)
		for _, b := range branches {
			local = append(local, TrackingRef(b))
		}
		local = append(local, HydratorNotesRef, PromoterHistoryNotesRef)
		if _, err := g.readLocalRefs(ctx, local...); err != nil {
			log.FromContext(ctx).V(4).Info("Failed to read local refs after remote snapshot", "error", err.Error())
		}
	}
	return nil
}

// readLocalRefs returns the local SHAs of refs ("" = absent), reading uncached refs with one for-each-ref.
func (g *EnvironmentOperations) readLocalRefs(ctx context.Context, refs ...string) (map[string]string, error) {
	repoPath := g.ClonePath()
	if repoPath == "" {
		return nil, g.noRepoPathError()
	}
	var todo []string
	for _, r := range refs {
		if _, ok := g.localRefs[r]; ok {
			continue
		}
		if slices.Contains(todo, r) {
			continue
		}
		todo = append(todo, r)
	}
	if len(todo) > 0 {
		args := append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, todo...)
		stdout, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to read local refs: %w", err)
		}
		found := map[string]string{}
		for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
			sha, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
			if !ok {
				continue
			}
			found[ref] = sha
		}
		for _, r := range todo {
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
	m, err := g.readLocalRefs(ctx, ref)
	if err != nil {
		return "", err
	}
	return m[ref], nil
}

// FetchBranch fetches one branch into its remote-tracking ref.
func (g *EnvironmentOperations) FetchBranch(ctx context.Context, branch string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	start := time.Now()
	_, _, err := g.git(ctx, "fetch", "--no-tags", "origin", "+"+branchRef(branch)+":"+TrackingRef(branch))
	delete(g.localRefs, TrackingRef(branch))
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetch, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return fmt.Errorf("failed to fetch branch %q: %w", branch, err)
	}
	return nil
}

// GetBranchSha returns the tip of origin/<branch>, fetching only when the clone may be behind the remote.
func (g *EnvironmentOperations) GetBranchSha(ctx context.Context, branch, lastKnownHydratedSha string) (string, error) {
	if _, err := g.requireClone(); err != nil {
		return "", err
	}
	logger := log.FromContext(ctx)
	remoteSha, ok := g.remoteSnapshot[branchRef(branch)]
	if !ok && lastKnownHydratedSha != "" {
		probed, err := LsRemote(ctx, g.gap, g.gitRepo, branch)
		if err != nil {
			logger.V(4).Info("ls-remote probe failed, falling back to fetch", "branch", branch, "error", err.Error())
		} else {
			remoteSha = probed[branch]
		}
	}
	if remoteSha != "" {
		local, err := g.localRef(ctx, TrackingRef(branch))
		if err == nil && local == remoteSha {
			return remoteSha, nil
		}
	}
	if err := g.FetchBranch(ctx, branch); err != nil {
		return "", err
	}
	stdout, _, err := g.git(ctx, "rev-parse", "--verify", TrackingRef(branch))
	if err != nil {
		return "", fmt.Errorf("failed to get SHA for branch %q: %w", branch, err)
	}
	return strings.TrimSpace(stdout), nil
}

// ---------------------------------------------------------------------------------------------------------------
// Commits
// ---------------------------------------------------------------------------------------------------------------

// commitObject is one parsed commit of the commit batch.
type commitObject struct {
	trailers map[string][]string
	Message  string
	State    v1alpha1.CommitShaState
}

const commitLogFormat = "--pretty=format:%H%x00%an%x00%cI%x00%s%x00%b%x00%B%x00%(trailers:only)"

const commitLogFields = 7

// parseTrailerLines parses "Key: value" lines; the result is never nil.
func parseTrailerLines(text string) map[string][]string {
	result := map[string][]string{}
	text = strings.TrimSpace(text)
	if text == "" {
		return result
	}
	for line := range strings.SplitSeq(text, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		result[key] = append(result[key], strings.TrimSpace(value))
	}
	return result
}

// parseCommitLogOutput parses the NUL-separated output of the commit batch.
func parseCommitLogOutput(stdout string) (map[string]commitObject, error) {
	result := map[string]commitObject{}
	if stdout == "" {
		return result, nil
	}
	fields := strings.Split(stdout, "\x00")
	if len(fields)%commitLogFields != 0 {
		return nil, fmt.Errorf("expected a multiple of %d fields in git log output, got %d", commitLogFields, len(fields))
	}
	for i := 0; i < len(fields); i += commitLogFields {
		sha := fields[i]
		author := fields[i+1]
		committed := fields[i+2]
		subject := fields[i+3]
		body := fields[i+4]
		message := fields[i+5]
		trailers := fields[i+6]
		t, err := time.Parse(time.RFC3339, committed)
		if err != nil {
			return nil, fmt.Errorf("parse committer time %q for commit %q: %w", committed, sha, err)
		}
		result[sha] = commitObject{
			trailers: parseTrailerLines(trailers),
			Message:  message,
			State: v1alpha1.CommitShaState{
				Sha:        sha,
				CommitTime: metav1.Time{Time: t},
				Author:     author,
				Subject:    subject,
				Body:       strings.TrimSpace(body),
			},
		}
	}
	return result, nil
}

// shaStdin renders SHAs for `git log --stdin`.
func shaStdin(shas []string) io.Reader {
	var b strings.Builder
	for _, s := range shas {
		b.WriteString(s)
		b.WriteByte('\n')
	}
	return strings.NewReader(b.String())
}

// runCommitBatch reads the given full SHAs with one git log.
func (g *EnvironmentOperations) runCommitBatch(ctx context.Context, shas []string) (map[string]commitObject, error) {
	repoPath, err := g.requireClone()
	if err != nil {
		return nil, err
	}
	stdout, _, err := runCmd(ctx, g.gap, repoPath, shaStdin(shas), nil,
		"log", "--no-walk=unsorted", "--stdin", "-z", commitLogFormat)
	if err != nil {
		return nil, err
	}
	return parseCommitLogOutput(stdout)
}

// LoadCommits prefetches commit metadata for shas into the commit cache. Failures are logged and ignored.
func (g *EnvironmentOperations) LoadCommits(ctx context.Context, shas ...string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	var todo []string
	seen := map[string]struct{}{}
	for _, s := range shas {
		k := strings.ToLower(s)
		if k == "" {
			continue
		}
		if _, ok := g.commitCache[k]; ok {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		if !fullObjectID.MatchString(k) {
			continue
		}
		todo = append(todo, k)
	}
	if len(todo) == 0 {
		return nil
	}
	commits, err := g.runCommitBatch(ctx, todo)
	if err != nil {
		log.FromContext(ctx).V(4).Info("Commit prefetch failed; commits will be read one at a time", "error", err.Error())
		return nil
	}
	for sha, c := range commits {
		g.commitCache[strings.ToLower(sha)] = c
	}
	return nil
}

// getCommit returns one commit, from the cache or from a one-commit batch.
func (g *EnvironmentOperations) getCommit(ctx context.Context, sha string) (commitObject, error) {
	k := strings.ToLower(sha)
	if c, ok := g.commitCache[k]; ok {
		return c, nil
	}
	if !fullObjectID.MatchString(k) {
		return commitObject{}, fmt.Errorf("refusing to look up commit %q: not a full git object ID", sha)
	}
	commits, err := g.runCommitBatch(ctx, []string{k})
	if err != nil {
		return commitObject{}, fmt.Errorf("git log failed: %w", err)
	}
	c, ok := commits[k]
	if !ok {
		return commitObject{}, fmt.Errorf("git log did not return a record for commit %q", sha)
	}
	g.commitCache[k] = c
	return c, nil
}

// GetShaMetadataFromGit returns the commit metadata of sha as git records it.
func (g *EnvironmentOperations) GetShaMetadataFromGit(ctx context.Context, sha string) (v1alpha1.CommitShaState, error) {
	if _, err := g.requireClone(); err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	c, err := g.getCommit(ctx, sha)
	if err != nil {
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to get commit metadata for hydrated SHA %q: %w", sha, err)
	}
	return c.State, nil
}

// GetTrailers returns the commit-message trailers of sha. Callers must treat the map as read-only.
func (g *EnvironmentOperations) GetTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	c, err := g.getCommit(ctx, sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get commit message for sha %q: %w", sha, err)
	}
	return c.trailers, nil
}

// ---------------------------------------------------------------------------------------------------------------
// hydrator.metadata files
// ---------------------------------------------------------------------------------------------------------------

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

// Unwrap returns the JSON error.
func (e *MalformedHydratorMetadataError) Unwrap() error {
	return e.Err
}

func metadataPath(activePath string) string {
	if activePath == "" {
		return metadataFileName
	}
	return path.Join(activePath, metadataFileName)
}

// GetShaMetadataFromFile reads the hydrator.metadata file of sha (under activePath).
func (g *EnvironmentOperations) GetShaMetadataFromFile(ctx context.Context, sha, activePath string) (v1alpha1.CommitShaState, error) {
	if _, err := g.requireClone(); err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	p := metadataPath(activePath)
	blob, err := g.getBlob(ctx, sha, p)
	if err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	if blob.Missing {
		if _, ok := g.commitCache[strings.ToLower(sha)]; ok || g.CommitExists(ctx, sha) {
			return v1alpha1.CommitShaState{}, nil
		}
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to read hydrator.metadata from commit %q: blob %q is missing", sha, blobRequest(sha, p))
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
		References: SanitizeReferences(ctx, md.References),
	}, nil
}

// LoadCommitAndMetadataBlobs prefetches the hydrator.metadata blobs and the commit metadata of shas.
func (g *EnvironmentOperations) LoadCommitAndMetadataBlobs(ctx context.Context, activePath string, shas ...string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	p := metadataPath(activePath)
	requests := make([]string, 0, len(shas))
	for _, s := range shas {
		if s == "" {
			continue
		}
		requests = append(requests, blobRequest(s, p))
	}
	if err := g.loadBlobs(ctx, requests...); err != nil {
		return err
	}
	return g.LoadCommits(ctx, shas...)
}

// ---------------------------------------------------------------------------------------------------------------
// Conflicts and merges
// ---------------------------------------------------------------------------------------------------------------

type conflictKey struct {
	repoURL     string
	activeSha   string
	proposedSha string
}

// conflictMemo caches HasConflict results by (repo URL, active tip, proposed tip) across all instances.
var conflictMemo = struct {
	sync.Mutex
	m map[conflictKey]bool
}{m: map[conflictKey]bool{}}

func conflictMemoGet(k conflictKey) (bool, bool) {
	conflictMemo.Lock()
	defer conflictMemo.Unlock()
	v, ok := conflictMemo.m[k]
	return v, ok
}

func conflictMemoPut(k conflictKey, v bool) {
	conflictMemo.Lock()
	defer conflictMemo.Unlock()
	if _, ok := conflictMemo.m[k]; !ok && len(conflictMemo.m) >= conflictMemoMax {
		conflictMemo.m = make(map[conflictKey]bool, conflictMemoMax)
	}
	conflictMemo.m[k] = v
}

// HasConflict reports whether merging proposedBranch into activeBranch would conflict. Both branches must have
// been fetched before.
func (g *EnvironmentOperations) HasConflict(ctx context.Context, proposedBranch, activeBranch string) (bool, error) {
	activeRef := TrackingRef(activeBranch)
	proposedRef := TrackingRef(proposedBranch)
	local, err := g.readLocalRefs(ctx, activeRef, proposedRef)
	if err != nil {
		return false, err
	}
	activeRev, proposedRev := activeRef, proposedRef
	var key *conflictKey
	if local[activeRef] != "" && local[proposedRef] != "" {
		activeRev, proposedRev = local[activeRef], local[proposedRef]
		key = &conflictKey{repoURL: g.repoURL(), activeSha: activeRev, proposedSha: proposedRev}
		if v, ok := conflictMemoGet(*key); ok {
			return v, nil
		}
	}
	stdout, stderr, err := g.git(ctx, "merge-tree", "--write-tree", activeRev, proposedRev)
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
	if key != nil {
		conflictMemoPut(*key, conflict)
	}
	return conflict, nil
}

// revParse resolves rev with `git rev-parse --verify`.
func (g *EnvironmentOperations) revParse(ctx context.Context, rev string) (string, error) {
	stdout, stderr, err := g.git(ctx, "rev-parse", "--verify", rev)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %q: %w (stderr: %s)", rev, err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout), nil
}

// pushMerge pushes commit to refs/heads/<branch> and invalidates the cached tips of branch.
func (g *EnvironmentOperations) pushMerge(ctx context.Context, commit, branch string) error {
	_, stderr, err := g.git(ctx, "push", "origin", commit+":"+branchRef(branch))
	delete(g.remoteSnapshot, branchRef(branch))
	delete(g.localRefs, TrackingRef(branch))
	if err != nil {
		return fmt.Errorf("failed to push merged branch %q: %w (stderr: %s)", branch, err, strings.TrimSpace(stderr))
	}
	return nil
}

// MergeWithOursStrategy records activeBranch as merged into proposedBranch while keeping proposedBranch's tree,
// and pushes the merge commit to proposedBranch.
func (g *EnvironmentOperations) MergeWithOursStrategy(ctx context.Context, proposedBranch, activeBranch string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	proposedRef := TrackingRef(proposedBranch)
	activeRef := TrackingRef(activeBranch)
	treeOut, stderr, err := g.git(ctx, "rev-parse", proposedRef+"^{tree}")
	if err != nil {
		return fmt.Errorf("failed to resolve tree for branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	tree := strings.TrimSpace(treeOut)
	commitOut, _, err := g.git(ctx, "commit-tree", tree, "-p", proposedRef, "-p", activeRef,
		"-m", fmt.Sprintf("Merge %s into %s (ours)", activeBranch, proposedBranch))
	if err != nil {
		return fmt.Errorf("failed to create 'ours' merge commit for branch %q: %w", proposedBranch, err)
	}
	return g.pushMerge(ctx, strings.TrimSpace(commitOut), proposedBranch)
}

// MergeWithOursStrategyForPath merges activeBranch into proposedBranch, taking proposedBranch's content inside
// activePath and activeBranch's content everywhere else, and pushes the merge commit to proposedBranch.
func (g *EnvironmentOperations) MergeWithOursStrategyForPath(ctx context.Context, proposedBranch, activeBranch, activePath string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	proposedRef := TrackingRef(proposedBranch)
	activeRef := TrackingRef(activeBranch)
	tree, err := g.overlayTree(ctx, activeRef, proposedRef, activePath)
	if err != nil {
		return fmt.Errorf("failed to build path-scoped tree for branch %q: %w", proposedBranch, err)
	}
	commitOut, _, err := g.git(ctx, "commit-tree", tree, "-p", proposedRef, "-p", activeRef,
		"-m", "Resolve conflicts for "+activePath)
	if err != nil {
		return fmt.Errorf("failed to create path-scoped merge commit for branch %q: %w", proposedBranch, err)
	}
	return g.pushMerge(ctx, strings.TrimSpace(commitOut), proposedBranch)
}

// overlayTree returns the tree of base with the subtree at p replaced by source's subtree at p (removed when
// source has nothing there). It uses a throwaway index file; the clone has no work tree.
func (g *EnvironmentOperations) overlayTree(ctx context.Context, base, source, p string) (string, error) {
	repoPath, err := g.requireClone()
	if err != nil {
		return "", err
	}
	idx, err := os.CreateTemp("", "promoter-index-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temporary index: %w", err)
	}
	idxPath := idx.Name()
	defer func() { _ = os.Remove(idxPath) }()
	if err := idx.Close(); err != nil {
		return "", fmt.Errorf("failed to create temporary index: %w", err)
	}
	indexEnv := []string{"GIT_INDEX_FILE=" + idxPath}
	pathspec := ":(literal)" + p

	if _, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "read-tree", base); err != nil {
		return "", fmt.Errorf("read-tree %q: %w", base, err)
	}
	if _, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "rm", "-r", "-f", "--cached", "--ignore-unmatch", "--", pathspec); err != nil {
		return "", fmt.Errorf("remove %q from index: %w", p, err)
	}
	lsOut, _, err := runCmd(ctx, g.gap, repoPath, nil, nil, "ls-tree", source, "--", pathspec)
	if err != nil {
		return "", fmt.Errorf("ls-tree %q: %w", source, err)
	}
	if strings.TrimSpace(lsOut) != "" {
		if _, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "read-tree", "-i", "--prefix="+p+"/", source+":"+p); err != nil {
			return "", fmt.Errorf("read-tree %q at %q: %w", source, p, err)
		}
	}
	treeOut, _, err := runCmd(ctx, g.gap, repoPath, nil, indexEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write-tree: %w", err)
	}
	return strings.TrimSpace(treeOut), nil
}

// GetRevListFirstParent returns up to maxCount first-parent commits starting at revision.
func (g *EnvironmentOperations) GetRevListFirstParent(ctx context.Context, revision string, maxCount int) ([]string, error) {
	stdout, _, err := g.git(ctx, "rev-list", "--first-parent", "--max-count="+strconv.Itoa(maxCount), revision)
	if err != nil {
		return nil, fmt.Errorf("failed to get rev-list first parent for %q: %w", revision, err)
	}
	out := strings.TrimSpace(stdout)
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// CommitIsAncestor reports whether ancestor is a proper ancestor of descendant.
func (g *EnvironmentOperations) CommitIsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if ancestor == "" || descendant == "" || ancestor == descendant {
		return false, nil
	}
	_, _, err := g.git(ctx, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if exitCode(err) == 1 {
		return false, nil
	}
	return false, fmt.Errorf("failed to check whether %q is an ancestor of %q: %w", ancestor, descendant, err)
}

// GetCommitParents returns the parents of sha, first parent first.
func (g *EnvironmentOperations) GetCommitParents(ctx context.Context, sha string) ([]string, error) {
	stdout, stderr, err := g.git(ctx, "log", "-1", "--format=%P", sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get parents for sha %q: %w (stderr: %s)", sha, err, strings.TrimSpace(stderr))
	}
	return strings.Fields(stdout), nil
}

// CommitExists reports whether sha names a commit in (or lazily fetchable into) the clone.
func (g *EnvironmentOperations) CommitExists(ctx context.Context, sha string) bool {
	if g.ClonePath() == "" {
		return false
	}
	_, _, err := g.git(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// ---------------------------------------------------------------------------------------------------------------
// Notes
// ---------------------------------------------------------------------------------------------------------------

// parseNotesLogOutput parses `%H%x00%N` batch output into sha -> raw note text.
func parseNotesLogOutput(stdout string) (map[string]string, error) {
	result := map[string]string{}
	if stdout == "" {
		return result, nil
	}
	fields := strings.Split(stdout, "\x00")
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("expected a multiple of 2 fields in git log notes output, got %d", len(fields))
	}
	for i := 0; i < len(fields); i += 2 {
		result[fields[i]] = fields[i+1]
	}
	return result, nil
}

// LoadHistoryNotes prefetches the promotion-history notes of shas. Failures are logged and ignored.
func (g *EnvironmentOperations) LoadHistoryNotes(ctx context.Context, shas ...string) error {
	repoPath, err := g.requireClone()
	if err != nil {
		return err
	}
	var todo []string
	seen := map[string]struct{}{}
	for _, s := range shas {
		k := strings.ToLower(s)
		if _, ok := g.historyNotes[k]; ok {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		if !fullObjectID.MatchString(k) {
			continue
		}
		todo = append(todo, k)
	}
	if len(todo) == 0 {
		return nil
	}
	stdout, _, err := runCmd(ctx, g.gap, repoPath, shaStdin(todo), nil,
		"log", "--no-walk=unsorted", "--stdin", "-z", "--no-notes", "--notes="+PromoterHistoryNotesRef, "--pretty=format:%H%x00%N")
	if err != nil {
		log.FromContext(ctx).V(4).Info("History note prefetch failed", "error", err.Error())
		return nil
	}
	notes, err := parseNotesLogOutput(stdout)
	if err != nil {
		log.FromContext(ctx).V(4).Info("History note prefetch returned unparsable output", "error", err.Error())
		return nil
	}
	for sha, text := range notes {
		g.historyNotes[strings.ToLower(sha)] = text
	}
	return nil
}

// FetchNotes brings both notes refs of the clone up to date with the remote, fetching only refs that differ.
func (g *EnvironmentOperations) FetchNotes(ctx context.Context) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	refs := []string{HydratorNotesRef, PromoterHistoryNotesRef}
	remote := make(map[string]string, len(refs))
	var probe []string
	for _, r := range refs {
		if sha, ok := g.remoteSnapshot[r]; ok {
			remote[r] = sha
			delete(g.remoteSnapshot, r)
			continue
		}
		probe = append(probe, r)
	}
	if len(probe) > 0 {
		found, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, probe)
		if err != nil {
			log.FromContext(ctx).V(4).Info("Notes probe failed; fetching notes unconditionally", "error", err.Error())
			for _, r := range refs {
				if err := g.fetchNotesRef(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}
		for _, r := range probe {
			remote[r] = found[r]
		}
	}
	local, err := g.readLocalRefs(ctx, refs...)
	if err != nil {
		return err
	}
	for _, r := range refs {
		switch {
		case remote[r] == "":
			if local[r] != "" {
				if err := g.deleteLocalNotesRef(ctx, r); err != nil {
					return err
				}
			}
		case remote[r] == local[r]:
			// Up to date.
		default:
			if err := g.fetchNotesRef(ctx, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// fetchNotesRef force-fetches one notes ref; a ref missing on the remote is deleted locally.
func (g *EnvironmentOperations) fetchNotesRef(ctx context.Context, ref string) error {
	start := time.Now()
	_, stderr, err := g.git(ctx, "fetch", "--no-tags", "origin", "+"+ref+":"+ref)
	delete(g.localRefs, ref)
	if err != nil && strings.Contains(stderr, "couldn't find remote ref") {
		delErr := g.deleteLocalNotesRef(ctx, ref)
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultSuccess, time.Since(start))
		return delErr
	}
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return fmt.Errorf("failed to fetch git notes for ref %q: %w", ref, err)
	}
	return nil
}

// deleteLocalNotesRef deletes a local notes ref (no-op when absent).
func (g *EnvironmentOperations) deleteLocalNotesRef(ctx context.Context, ref string) error {
	_, stderr, err := g.git(ctx, "update-ref", "-d", ref)
	delete(g.localRefs, ref)
	if ref == PromoterHistoryNotesRef {
		g.historyNotes = map[string]string{}
	}
	if err != nil {
		return fmt.Errorf("failed to delete local notes ref %q: %w (stderr: %s)", ref, err, strings.TrimSpace(stderr))
	}
	return nil
}

// PromotionHistoryNotesMatchSnapshot reports whether the local promotion-history notes ref equals the remote tip
// recorded by SnapshotRemoteRefs. It is false when no snapshot entry exists.
func (g *EnvironmentOperations) PromotionHistoryNotesMatchSnapshot(ctx context.Context) (bool, error) {
	remote, ok := g.remoteSnapshot[PromoterHistoryNotesRef]
	if !ok {
		return false, nil
	}
	local, err := g.localRef(ctx, PromoterHistoryNotesRef)
	if err != nil {
		return false, err
	}
	return local == remote, nil
}

func isNoNoteError(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "no note found")
}

// GetHydratorNote returns the hydrator note of sha, or nil when there is none or it is not valid JSON.
func (g *EnvironmentOperations) GetHydratorNote(ctx context.Context, sha string) (*HydratorMetadata, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	stdout, stderr, err := g.git(ctx, "notes", "--ref="+HydratorNotesRef, "show", sha)
	if err != nil {
		if isNoNoteError(stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read git note for sha %q: %w", sha, err)
	}
	var md HydratorMetadata
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &md); err != nil {
		log.FromContext(ctx).V(4).Info("Ignoring hydrator note that is not valid JSON", "sha", sha, "error", err.Error())
		return nil, nil
	}
	return &md, nil
}

// FindMatchingHydratorNote returns the hydrator note of startSha or, when it has none, the note of the nearest
// first-parent ancestor (at most maxAncestors commits) whose DrySha equals expectedDrySha.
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
	stdout, stderr, err := g.git(ctx, "notes", "--ref="+HydratorNotesRef, "list")
	if err != nil {
		return nil, fmt.Errorf("failed to list notes in %q: %w (stderr: %s)", HydratorNotesRef, err, strings.TrimSpace(stderr))
	}
	noted := map[string]struct{}{}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		noted[strings.ToLower(fields[1])] = struct{}{}
	}
	if len(noted) == 0 {
		return nil, nil
	}
	commits, err := g.GetRevListFirstParent(ctx, startSha, maxAncestors)
	if err != nil {
		return nil, err
	}
	for _, c := range commits {
		if strings.EqualFold(c, startSha) {
			continue
		}
		if _, ok := noted[strings.ToLower(c)]; !ok {
			continue
		}
		n, err := g.GetHydratorNote(ctx, c)
		if err != nil {
			return nil, err
		}
		if n != nil && n.DrySha == expectedDrySha {
			return n, nil
		}
	}
	return nil, nil
}

// GetHistoryNote returns the promotion-history note of sha, or nil when it is absent, blank or not valid JSON.
func (g *EnvironmentOperations) GetHistoryNote(ctx context.Context, sha string) (map[string][]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	text, ok := g.historyNotes[strings.ToLower(sha)]
	if !ok {
		stdout, stderr, err := g.git(ctx, "notes", "--ref="+PromoterHistoryNotesRef, "show", sha)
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
	var note map[string][]string
	if err := json.Unmarshal([]byte(text), &note); err != nil {
		log.FromContext(ctx).V(4).Info("Ignoring history note that is not valid JSON", "sha", sha, "error", err.Error())
		return nil, nil
	}
	return note, nil
}

func isRetryablePushRejection(stderr string) bool {
	for _, s := range []string{"non-fast-forward", "fetch first", "[rejected]", "cannot lock ref", "remote rejected"} {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
}

// SetHistoryNote writes payload as the promotion-history note of sha and pushes the notes ref, retrying when the
// push is rejected because another writer moved the remote ref.
func (g *EnvironmentOperations) SetHistoryNote(ctx context.Context, sha string, payload map[string][]string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal history note for sha %q: %w", sha, err)
	}
	var lastErr error
	for attempt := 1; attempt <= historyNoteRetries; attempt++ {
		if err := g.fetchNotesRef(ctx, PromoterHistoryNotesRef); err != nil {
			return err
		}
		_, _, err := g.git(ctx, "notes", "--ref="+PromoterHistoryNotesRef, "add", "-f", "-m", string(data), sha)
		delete(g.localRefs, PromoterHistoryNotesRef)
		delete(g.historyNotes, strings.ToLower(sha))
		if err != nil {
			return fmt.Errorf("failed to add history note for sha %q: %w", sha, err)
		}

		start := time.Now()
		_, stderr, err := g.git(ctx, "push", "origin", PromoterHistoryNotesRef+":"+PromoterHistoryNotesRef)
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationPushNotes, metrics.GitOperationResultFromError(err), time.Since(start))
		if err == nil {
			delete(g.remoteSnapshot, PromoterHistoryNotesRef)
			return nil
		}
		if !isRetryablePushRejection(stderr) {
			return fmt.Errorf("failed to push history note for sha %q: %w", sha, err)
		}
		lastErr = err
		if attempt == historyNoteRetries {
			break
		}
		log.FromContext(ctx).V(4).Info("History note push rejected; retrying", "sha", sha, "attempt", attempt)
		timer := time.NewTimer(wait.Jitter(time.Duration(attempt)*historyNoteBackoff, 1.0))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("failed to push history note after %d attempts: %w", historyNoteRetries, lastErr)
}

// AddTrailerToCommitMessage appends "trailerKey: trailerValue" to commitMessage with `git interpret-trailers`.
func AddTrailerToCommitMessage(ctx context.Context, commitMessage, trailerKey, trailerValue string) (string, error) {
	cmd := exec.CommandContext(ctx, gitBin, "interpret-trailers", "--trailer", trailerKey+": "+trailerValue)
	cmd.Stdin = strings.NewReader(commitMessage)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to run git interpret-trailers: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// ParseTrailersFromMessage returns the trailers of commitMessage as parsed by `git interpret-trailers --only-trailers`.
func ParseTrailersFromMessage(ctx context.Context, commitMessage string) (map[string][]string, error) {
	cmd := exec.CommandContext(ctx, gitBin, "interpret-trailers", "--only-trailers")
	cmd.Stdin = strings.NewReader(commitMessage)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("failed to run git interpret-trailers: %w", err)
	}
	return parseTrailerLines(stdout.String()), nil
}

// promotionTrailers returns the history note of sha when it parses to a non-empty map, otherwise its commit trailers.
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

func firstValue(m map[string][]string, key string) string {
	if v := m[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func copyTrailers(m map[string][]string) map[string][]string {
	out := make(map[string][]string, len(m)+1)
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// ---------------------------------------------------------------------------------------------------------------
// Restore
// ---------------------------------------------------------------------------------------------------------------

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

// Error implements error.
func (e *RestoreAlreadyReleasedError) Error() string {
	return fmt.Sprintf("active tip %q already restores %q and carries %s; it cannot be restored again until the active branch moves",
		e.ActiveTip, e.TargetSha, constants.TrailerRestoreUnblockedAt)
}

// RestoreActiveBranch puts the content of targetSha (inside activePath, or the whole tree) back on activeBranch with
// a new restore commit on top of the active tip, writes its promotion-history note and pushes the branch.
func (g *EnvironmentOperations) RestoreActiveBranch(ctx context.Context, activeBranch, activePath, targetSha string) (RestoreResult, error) {
	if _, err := g.requireClone(); err != nil {
		return RestoreResult{}, err
	}
	logger := log.FromContext(ctx)

	if err := g.SnapshotRemoteRefs(ctx, activeBranch); err != nil {
		logger.V(4).Info("Failed to snapshot remote refs before restore", "branch", activeBranch, "error", err.Error())
	}
	activeTip, err := g.GetBranchSha(ctx, activeBranch, "")
	if err != nil {
		return RestoreResult{}, err
	}

	if _, stderr, err := g.git(ctx, "cat-file", "-e", targetSha+"^{commit}"); err != nil {
		return RestoreResult{}, fmt.Errorf("%q is not a commit in the history of active branch %q (it is not in the history of active branch %q): %w (stderr: %s)",
			targetSha, activeBranch, activeBranch, err, strings.TrimSpace(stderr))
	}
	if targetSha != activeTip {
		isAncestor, err := g.CommitIsAncestor(ctx, targetSha, activeTip)
		if err != nil {
			return RestoreResult{}, err
		}
		if !isAncestor {
			return RestoreResult{}, fmt.Errorf("commit %q is not in the history of active branch %q; only a version that was on the active branch can be restored", targetSha, activeBranch)
		}
	}

	if err := g.FetchNotes(ctx); err != nil {
		return RestoreResult{}, fmt.Errorf("failed to fetch git notes: %w", err)
	}
	if err := g.LoadHistoryNotes(ctx, activeTip, targetSha); err != nil {
		return RestoreResult{}, fmt.Errorf("failed to prefetch history notes: %w", err)
	}

	var wantTree string
	if activePath == "" {
		wantTree, err = g.revParse(ctx, targetSha+"^{tree}")
	} else {
		wantTree, err = g.overlayTree(ctx, TrackingRef(activeBranch), targetSha, activePath)
	}
	if err != nil {
		return RestoreResult{}, err
	}
	tipTree, err := g.revParse(ctx, activeTip+"^{tree}")
	if err != nil {
		return RestoreResult{}, err
	}

	already := false
	if tipTree == wantTree {
		trailers, err := g.promotionTrailers(ctx, activeTip)
		if err != nil {
			return RestoreResult{}, fmt.Errorf("failed to read promotion trailers of active tip %q: %w", activeTip, err)
		}
		already = firstValue(trailers, constants.TrailerRestoredFrom) == targetSha
		if !already {
			return RestoreResult{ActiveSha: activeTip, Unchanged: true}, nil
		}
	}

	var restoreSha string
	if already {
		note, err := g.GetHistoryNote(ctx, activeTip)
		if err != nil {
			return RestoreResult{}, err
		}
		if firstValue(note, constants.TrailerRestoreUnblockedAt) != "" {
			return RestoreResult{}, &RestoreAlreadyReleasedError{ActiveTip: activeTip, TargetSha: targetSha}
		}
		restoreSha = activeTip
	} else {
		restoreSha, err = g.createRestore(ctx, activeBranch, targetSha, activeTip, wantTree)
		if err != nil {
			return RestoreResult{}, err
		}
	}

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
	state, err := g.GetShaMetadataFromFile(ctx, rolledBack, activePath)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("failed to read hydrator metadata for active branch %q at %q: %w", activeBranch, rolledBack, err)
	}
	return RestoreResult{ActiveSha: restoreSha, BlockedDrySha: state.Sha}, nil
}

// createRestore creates the restore commit on top of activeTip, writes its note and pushes it to activeBranch.
func (g *EnvironmentOperations) createRestore(ctx context.Context, activeBranch, targetSha, activeTip, tree string) (string, error) {
	isRestore, err := g.CommitIsRestore(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("failed to check whether %q is a restore commit: %w", targetSha, err)
	}
	if isRestore {
		return "", fmt.Errorf("commit %q carries %s and cannot be restored to", targetSha, constants.TrailerRestoredFrom)
	}

	trailers, err := g.GetTrailers(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("read commit trailers for %q: %w", targetSha, err)
	}
	short := targetSha
	if len(short) > 7 {
		short = short[:7]
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "Restore %s to %s\n\n", activeBranch, short)
	keys := make([]string, 0, len(trailers))
	for k := range trailers {
		if k == constants.TrailerRestoredFrom {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range trailers[k] {
			fmt.Fprintf(&msg, "%s: %s\n", k, v)
		}
	}
	fmt.Fprintf(&msg, "%s: %s\n", constants.TrailerRestoredFrom, targetSha)

	stdout, stderr, err := g.git(ctx, "commit-tree", tree, "-p", activeTip, "-m", msg.String())
	if err != nil {
		return "", fmt.Errorf("failed to create restore commit for %q: commit-tree: %w (stderr: %s)", activeBranch, err, strings.TrimSpace(stderr))
	}
	restoreSha := strings.TrimSpace(stdout)

	// The note is written before the branch moves, so a restore commit on the branch always carries its note.
	note, err := g.GetHistoryNote(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("read promotion-history note for %q: %w", targetSha, err)
	}
	base := note
	if len(base) == 0 {
		base = trailers
	}
	payload := copyTrailers(base)
	payload[constants.TrailerRestoredFrom] = []string{targetSha}
	if err := g.SetHistoryNote(ctx, restoreSha, payload); err != nil {
		return "", fmt.Errorf("write restore note for %q: %w", restoreSha, err)
	}

	_, stderr, err = g.git(ctx, "push", "--force-with-lease="+branchRef(activeBranch)+":"+activeTip, "origin", restoreSha+":"+branchRef(activeBranch))
	delete(g.remoteSnapshot, branchRef(activeBranch))
	delete(g.localRefs, TrackingRef(activeBranch))
	if err != nil {
		return "", fmt.Errorf("failed to push %s to %q: %w (stderr: %s)", restoreSha, activeBranch, err, strings.TrimSpace(stderr))
	}
	return restoreSha, nil
}

// CommitIsRestore reports whether the promotion trailers of sha carry Promoter-restored-from.
func (g *EnvironmentOperations) CommitIsRestore(ctx context.Context, sha string) (bool, error) {
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return false, err
	}
	return firstValue(trailers, constants.TrailerRestoredFrom) != "", nil
}

// RestoreBlockState reports whether sha is a restore commit, what it restored, whether it was unblocked and which
// dry SHA it rolled back.
func (g *EnvironmentOperations) RestoreBlockState(ctx context.Context, sha, activePath string) (RestoreBlock, error) {
	if sha == "" {
		return RestoreBlock{}, nil
	}
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	restoredFrom := firstValue(trailers, constants.TrailerRestoredFrom)
	if restoredFrom == "" {
		return RestoreBlock{}, nil
	}
	block := RestoreBlock{IsRestore: true, RestoredFrom: restoredFrom}
	note, err := g.GetHistoryNote(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	block.Unblocked = firstValue(note, constants.TrailerRestoreUnblockedAt) != ""
	parents, err := g.GetCommitParents(ctx, sha)
	if err != nil {
		return RestoreBlock{}, err
	}
	if len(parents) > 0 {
		state, err := g.GetShaMetadataFromFile(ctx, parents[0], activePath)
		if err != nil {
			return RestoreBlock{}, fmt.Errorf("failed to read hydrator metadata for restore parent %q: %w", parents[0], err)
		}
		block.BlockedDrySha = state.Sha
	}
	return block, nil
}

// UnblockRestore records Promoter-restore-unblocked-at in the history note of restoreSha. It returns false when
// restoreSha is not a restore commit, and true without writing when the note already carries the marker.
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
	if firstValue(note, constants.TrailerRestoreUnblockedAt) != "" {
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

// ---------------------------------------------------------------------------------------------------------------
// Reference sanitization
// ---------------------------------------------------------------------------------------------------------------

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func validReferenceRepoURL(s string) bool {
	if !referenceRepoURLPattern.MatchString(s) {
		return false
	}
	u, err := url.ParseRequestURI(s)
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// SanitizeReferences clears invalid Sha and RepoURL fields of hydrator.metadata references in place and returns
// the same slice.
func SanitizeReferences(ctx context.Context, refs []v1alpha1.RevisionReference) []v1alpha1.RevisionReference {
	logger := log.FromContext(ctx)
	for i := range refs {
		c := refs[i].Commit
		if c == nil {
			continue
		}
		if c.Sha != "" && !referenceShaPattern.MatchString(c.Sha) {
			logger.Info("Clearing invalid commit SHA in hydrator.metadata reference", "index", i, "sha", truncate(c.Sha, 64))
			c.Sha = ""
		}
		if c.RepoURL != "" && !validReferenceRepoURL(c.RepoURL) {
			logger.Info("Clearing invalid repo URL in hydrator.metadata reference", "index", i, "repoURL", truncate(c.RepoURL, 100))
			c.RepoURL = ""
		}
	}
	return refs
}
