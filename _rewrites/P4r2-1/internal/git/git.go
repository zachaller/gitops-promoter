// Package git implements every git operation of the promoter by shelling out to the git CLI against a bare
// partial clone that is private to one caller identity.
//
// Maintainer rule: never add a work tree to a clone, and never run checkout, switch, reset, pull, merge, add
// or commit in it. Everything here is object-database plumbing (fetch, rev-parse, merge-tree, read-tree,
// write-tree, commit-tree, notes, push).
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
	"regexp"
	"slices"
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

// HydratorMetadata is the content of a hydrator.metadata file or hydrator git note.
type HydratorMetadata = v1alpha1.HydratorMetadata

// HydratorNotesRef is the git notes ref holding hydrator metadata notes.
const HydratorNotesRef = "refs/notes/hydrator.metadata"

// PromoterHistoryNotesRef is the git notes ref holding promotion history notes.
const PromoterHistoryNotesRef = "refs/notes/promoter.history"

// MaxHydratorNoteFirstParentWalk is the default maxAncestors for FindMatchingHydratorNote.
const MaxHydratorNoteFirstParentWalk = 32

const (
	trackingRefPrefix    = "refs/remotes/origin/"
	branchRefPrefix      = "refs/heads/"
	hydratorMetadataFile = "hydrator.metadata"
	conflictMemoMaxSize  = 4096
	historyNoteAttempts  = 3
	historyNoteBaseWait  = 50 * time.Millisecond
)

// cloneConfig is appended to the clone's config file after `git config remote.origin.url` (B4).
const cloneConfig = `[remote "origin"]
	promisor = true
	partialclonefilter = blob:none
[extensions]
	partialClone = origin
[user]
	name = GitOps Promoter
	email = GitOpsPromoter@argoproj.io
`

// gitBin is the path of the git executable.
var gitBin = mustLookPathGit()

// fullObjectID matches a complete lowercase SHA-1 or SHA-256 object ID.
var fullObjectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// referenceShaPattern and referenceRepoURLPattern mirror the CommitMetadata CRD validation (B59).
var (
	referenceShaPattern     = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)
	referenceRepoURLPattern = regexp.MustCompile(`^(https?://.*)?$`)
)

func mustLookPathGit() string {
	p, err := exec.LookPath("git")
	if err != nil {
		panic(fmt.Sprintf("git executable not found: %v", err))
	}
	return p
}

// conflictMemoKey identifies one HasConflict computation between two exact commits.
type conflictMemoKey struct {
	repoURL     string
	activeSha   string
	proposedSha string
}

// conflictMemo is the process-wide HasConflict memo (B24, B25).
var conflictMemo = struct {
	sync.Mutex
	entries map[conflictMemoKey]bool
}{entries: map[conflictMemoKey]bool{}}

func conflictMemoGet(key conflictMemoKey) (bool, bool) {
	conflictMemo.Lock()
	defer conflictMemo.Unlock()
	v, ok := conflictMemo.entries[key]
	return v, ok
}

func conflictMemoPut(key conflictMemoKey, value bool) {
	conflictMemo.Lock()
	defer conflictMemo.Unlock()
	if len(conflictMemo.entries) >= conflictMemoMaxSize {
		conflictMemo.entries = map[conflictMemoKey]bool{}
	}
	conflictMemo.entries[key] = value
}

// EnvironmentOperations operates on one identity's clone. Not safe for concurrent use within an identity.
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
	// blobs is the blob cache keyed by `<rev>:<path>`.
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

// TrackingRef returns the full name of the clone's remote-tracking ref for branch.
func TrackingRef(branch string) string {
	return trackingRefPrefix + branch
}

func branchRef(branch string) string {
	return branchRefPrefix + branch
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

// requireClone returns the clone path or the E2 error.
func (g *EnvironmentOperations) requireClone() (string, error) {
	p := g.ClonePath()
	if p == "" {
		return "", g.noRepoPathError()
	}
	return p, nil
}

// ClonePath returns the path of this identity's clone, or "" when none is registered.
func (g *EnvironmentOperations) ClonePath() string {
	return gitpaths.Get(g.key())
}

// ---------------------------------------------------------------------------------------------------------
// Process execution

// gitChildEnv builds the complete environment for a git subprocess (B8).
func gitChildEnv(user, token string, extraEnv []string) []string {
	env := []string{
		"GIT_ASKPASS=promoter_askpass.sh",
		"GIT_USERNAME=" + user,
		"GIT_PASSWORD=" + token,
		"PATH=" + os.Getenv("PATH"),
		"GIT_TERMINAL_PROMPT=0",
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "GIT_SSL_CAINFO", "SSL_CERT_FILE"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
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

// execGit runs `git <args...>`. It returns stdout, stderr, whether the process ran to completion (false for
// credential lookups and start failures) and the unformatted error.
func execGit(ctx context.Context, gap scms.GitOperationsProvider, directory string, stdin io.Reader, extraEnv []string, args ...string) (string, string, bool, error) {
	user, err := gap.GetUser(ctx)
	if err != nil {
		return "", "", false, fmt.Errorf("failed to get user: %w", err)
	}
	token, err := gap.GetToken(ctx)
	if err != nil {
		return "", "", false, fmt.Errorf("failed to get token: %w", err)
	}
	env := gitChildEnv(user, token, extraEnv)
	if hp, ok := gap.(scms.GitHTTPHeaderProvider); ok {
		urlPrefix, header, err := hp.GetGitHTTPHeader(ctx)
		if err != nil {
			return "", "", false, fmt.Errorf("failed to get git HTTP header: %w", err)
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
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", "failed to start", false, fmt.Errorf("failed to start git command: %w", err)
	}
	err = cmd.Wait()
	return stdout.String(), stderr.String(), true, err
}

// runGit runs `git <args...>` and formats a failure per E1: `<exec error>: <stderr>` when stderr is not empty.
func runGit(ctx context.Context, gap scms.GitOperationsProvider, directory string, stdin io.Reader, extraEnv []string, args ...string) (string, string, error) {
	stdout, stderr, ran, err := execGit(ctx, gap, directory, stdin, extraEnv, args...)
	if err != nil && ran {
		if msg := strings.TrimSpace(stderr); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return stdout, stderr, err
}

// runCmdWithEnv runs `git <args...>` in directory with gitChildEnv(user, token, extraEnv) plus the optional
// header env; returns stdout, stderr, error.
func runCmdWithEnv(ctx context.Context, gap scms.GitOperationsProvider, directory string, extraEnv []string, args ...string) (string, string, error) {
	return runGit(ctx, gap, directory, nil, extraEnv, args...)
}

// run runs a git command in this instance's clone.
func (g *EnvironmentOperations) run(ctx context.Context, args ...string) (string, string, error) {
	repoPath, err := g.requireClone()
	if err != nil {
		return "", "", err
	}
	return runGit(ctx, g.gap, repoPath, nil, nil, args...)
}

// runWithInput runs a git command in this instance's clone with stdin.
func (g *EnvironmentOperations) runWithInput(ctx context.Context, stdin string, args ...string) (string, string, error) {
	repoPath, err := g.requireClone()
	if err != nil {
		return "", "", err
	}
	return runGit(ctx, g.gap, repoPath, strings.NewReader(stdin), nil, args...)
}

// ---------------------------------------------------------------------------------------------------------
// Clone lifecycle

// CloneRepo creates and registers this identity's bare partial clone, unless one is already registered.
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
	logger := log.FromContext(ctx)
	dir, err := os.MkdirTemp("", "*")
	if err != nil {
		return fmt.Errorf("failed to create clone directory: %w", err)
	}

	fail := func(err error) error {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return fmt.Errorf("%w (failed to remove incomplete clone %q: %w)", err, dir, rmErr)
		}
		return err
	}

	if _, _, _, err := execGit(ctx, g.gap, dir, nil, nil, "init", "--bare"); err != nil {
		return fail(fmt.Errorf("git init --bare failed: %w", err))
	}
	repoURL := g.repoURL()
	if _, _, _, err := execGit(ctx, g.gap, dir, nil, nil, "config", "remote.origin.url", repoURL); err != nil {
		return fail(fmt.Errorf("git config remote.origin.url failed: %w", err))
	}
	if err := appendFile(path.Join(dir, "config"), cloneConfig); err != nil {
		return fail(fmt.Errorf("failed to write clone config: %w", err))
	}

	gitpaths.Set(g.key(), dir)
	logger.V(4).Info("Created bare partial clone", "path", dir, "identity", g.identity)
	return nil
}

func appendFile(name, content string) error {
	f, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by caller
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		return err //nolint:wrapcheck // wrapped by caller
	}
	return f.Close() //nolint:wrapcheck // wrapped by caller
}

// RemoveClone unregisters and deletes this identity's clone. It is a no-op when there is none.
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

// ---------------------------------------------------------------------------------------------------------
// Remote probing and local refs

// lsRemoteRefs runs one `git ls-remote <url> <refs...>` and returns the exact matches of the requested refs.
func lsRemoteRefs(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, refs []string) (map[string]string, error) {
	args := append([]string{"ls-remote", gap.GetGitHttpsRepoUrl(*gitRepo)}, refs...)
	start := time.Now()
	stdout, _, err := runGit(ctx, gap, "", nil, nil, args...)
	metrics.RecordGitOperation(gitRepo, metrics.GitOperationLsRemote, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]struct{}, len(refs))
	for _, r := range refs {
		wanted[r] = struct{}{}
	}
	found := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		ref = strings.TrimSpace(ref)
		if _, want := wanted[ref]; !want {
			continue
		}
		found[ref] = strings.TrimSpace(sha)
	}
	return found, nil
}

// LsRemote resolves branch names to SHAs with one `git ls-remote` of their full ref names. Uses no clone.
func LsRemote(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, branches ...string) (map[string]string, error) {
	refs := make([]string, 0, len(branches))
	for _, b := range branches {
		refs = append(refs, branchRef(b))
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

// SnapshotRemoteRefs records the remote tips of the given branches and both notes refs with one ls-remote.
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
		g.remoteRefs[r] = found[r]
	}

	if g.ClonePath() != "" {
		local := make([]string, 0, len(branches)+2)
		for _, b := range branches {
			local = append(local, TrackingRef(b))
		}
		local = append(local, HydratorNotesRef, PromoterHistoryNotesRef)
		if _, err := g.readLocalRefs(ctx, local...); err != nil {
			log.FromContext(ctx).V(4).Info("Failed to read local refs", "error", err.Error())
		}
	}
	return nil
}

// readLocalRefs returns the local SHAs of refs ("" = absent), reading uncached refs with one for-each-ref.
func (g *EnvironmentOperations) readLocalRefs(ctx context.Context, refs ...string) (map[string]string, error) {
	repoPath, err := g.requireClone()
	if err != nil {
		return nil, err
	}
	var pending []string
	for _, r := range refs {
		if _, ok := g.localRefs[r]; ok {
			continue
		}
		if slices.Contains(pending, r) {
			continue
		}
		pending = append(pending, r)
	}
	if len(pending) > 0 {
		args := append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, pending...)
		stdout, _, err := runGit(ctx, g.gap, repoPath, nil, nil, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to read local refs: %w", err)
		}
		found := map[string]string{}
		for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
			sha, ref, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			found[strings.TrimSpace(ref)] = strings.TrimSpace(sha)
		}
		for _, r := range pending {
			g.localRefs[r] = found[r]
		}
	}
	result := make(map[string]string, len(refs))
	for _, r := range refs {
		result[r] = g.localRefs[r]
	}
	return result, nil
}

// localRef returns the local SHA of one ref ("" = absent).
func (g *EnvironmentOperations) localRef(ctx context.Context, ref string) (string, error) {
	refs, err := g.readLocalRefs(ctx, ref)
	if err != nil {
		return "", err
	}
	return refs[ref], nil
}

// FetchBranch fetches one branch into its tracking ref.
func (g *EnvironmentOperations) FetchBranch(ctx context.Context, branch string) error {
	repoPath, err := g.requireClone()
	if err != nil {
		return err
	}
	tracking := TrackingRef(branch)
	start := time.Now()
	_, _, err = runGit(ctx, g.gap, repoPath, nil, nil, "fetch", "--no-tags", "origin", "+"+branchRef(branch)+":"+tracking)
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetch, metrics.GitOperationResultFromError(err), time.Since(start))
	delete(g.localRefs, tracking)
	if err != nil {
		return fmt.Errorf("failed to fetch branch %q: %w", branch, err)
	}
	return nil
}

// GetBranchSha returns the tip SHA of origin/<branch>, fetching only when the clone may be behind.
func (g *EnvironmentOperations) GetBranchSha(ctx context.Context, branch, lastKnownHydratedSha string) (string, error) {
	logger := log.FromContext(ctx)
	if _, err := g.requireClone(); err != nil {
		return "", err
	}
	tracking := TrackingRef(branch)

	remoteSha, ok := g.remoteRefs[branchRef(branch)]
	if !ok && lastKnownHydratedSha != "" {
		probed, err := LsRemote(ctx, g.gap, g.gitRepo, branch)
		if err != nil {
			logger.V(4).Info("ls-remote probe failed, fetching", "branch", branch, "error", err.Error())
		} else {
			remoteSha = probed[branch]
		}
	}

	if remoteSha != "" {
		local, err := g.localRef(ctx, tracking)
		if err == nil && local == remoteSha {
			return remoteSha, nil
		}
	}

	if err := g.FetchBranch(ctx, branch); err != nil {
		return "", err
	}
	stdout, _, err := g.run(ctx, "rev-parse", "--verify", tracking)
	if err != nil {
		return "", fmt.Errorf("failed to get SHA for branch %q: %w", branch, err)
	}
	return strings.TrimSpace(stdout), nil
}

// ---------------------------------------------------------------------------------------------------------
// Commits

const commitLogFormat = "--pretty=format:%H%x00%an%x00%cI%x00%s%x00%b%x00%B%x00%(trailers:only)"

// commitObject is one parsed commit.
type commitObject struct {
	trailers map[string][]string // never nil once parsed
	Message  string
	State    v1alpha1.CommitShaState
}

// parseTrailerLines parses `Key: value` lines (B14a).
func parseTrailerLines(text string) map[string][]string {
	result := map[string][]string{}
	text = strings.TrimSpace(text)
	if text == "" {
		return result
	}
	for line := range strings.SplitSeq(text, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		result[k] = append(result[k], v)
	}
	return result
}

// parseCommitLogOutput parses the commit batch output (B14).
func parseCommitLogOutput(stdout string) (map[string]commitObject, error) {
	result := map[string]commitObject{}
	if stdout == "" {
		return result, nil
	}
	fields := strings.Split(stdout, "\x00")
	if len(fields)%7 != 0 {
		return nil, fmt.Errorf("expected a multiple of 7 fields in git log output, got %d", len(fields))
	}
	for i := 0; i < len(fields); i += 7 {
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

// runCommitBatch runs the commit batch (B14) for full lowercase SHAs.
func (g *EnvironmentOperations) runCommitBatch(ctx context.Context, shas []string) (map[string]commitObject, error) {
	stdout, _, err := g.runWithInput(ctx, strings.Join(shas, "\n")+"\n",
		"log", "--no-walk=unsorted", "--stdin", "-z", commitLogFormat)
	if err != nil {
		return nil, err
	}
	return parseCommitLogOutput(stdout)
}

// LoadCommits prefetches commit metadata for the given SHAs into the commit cache (best effort).
func (g *EnvironmentOperations) LoadCommits(ctx context.Context, shas ...string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	g.prefetchCommits(ctx, shas)
	return nil
}

func (g *EnvironmentOperations) prefetchCommits(ctx context.Context, shas []string) {
	seen := map[string]struct{}{}
	var pending []string
	for _, s := range shas {
		k := strings.ToLower(s)
		if k == "" {
			continue
		}
		if _, ok := g.commits[k]; ok {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		if !fullObjectID.MatchString(k) {
			continue
		}
		pending = append(pending, k)
	}
	if len(pending) == 0 {
		return
	}
	parsed, err := g.runCommitBatch(ctx, pending)
	if err != nil {
		log.FromContext(ctx).V(4).Info("Commit prefetch failed; falling back to single lookups", "error", err.Error())
		return
	}
	for k, c := range parsed {
		g.commits[strings.ToLower(k)] = c
	}
}

// getCommit returns one commit, through the commit cache (B17).
func (g *EnvironmentOperations) getCommit(ctx context.Context, sha string) (commitObject, error) {
	k := strings.ToLower(sha)
	if c, ok := g.commits[k]; ok {
		return c, nil
	}
	if !fullObjectID.MatchString(k) {
		return commitObject{}, fmt.Errorf("refusing to look up commit %q: not a full git object ID", sha)
	}
	parsed, err := g.runCommitBatch(ctx, []string{k})
	if err != nil {
		return commitObject{}, fmt.Errorf("git log failed: %w", err)
	}
	for pk, c := range parsed {
		g.commits[strings.ToLower(pk)] = c
	}
	c, ok := g.commits[k]
	if !ok {
		return commitObject{}, fmt.Errorf("git log did not return a record for commit %q", sha)
	}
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

// GetTrailers returns the commit-message trailers of sha. The returned map must be treated as read-only.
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

// ---------------------------------------------------------------------------------------------------------
// hydrator.metadata files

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

// Unwrap returns the underlying JSON error.
func (e *MalformedHydratorMetadataError) Unwrap() error {
	return e.Err
}

func metadataPath(activePath string) string {
	if activePath == "" {
		return hydratorMetadataFile
	}
	return path.Join(activePath, hydratorMetadataFile)
}

// GetShaMetadataFromFile reads the hydrator.metadata file of sha (at activePath).
func (g *EnvironmentOperations) GetShaMetadataFromFile(ctx context.Context, sha, activePath string) (v1alpha1.CommitShaState, error) {
	if _, err := g.requireClone(); err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	p := metadataPath(activePath)
	req := sha + ":" + p
	blob, err := g.getBlob(ctx, req)
	if err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	if blob.Missing {
		if _, cached := g.commits[strings.ToLower(sha)]; cached || g.CommitExists(ctx, sha) {
			return v1alpha1.CommitShaState{}, nil
		}
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to read hydrator.metadata from commit %q: blob %q is missing", sha, req)
	}
	var file HydratorMetadata
	if err := json.Unmarshal(blob.Data, &file); err != nil {
		return v1alpha1.CommitShaState{}, &MalformedHydratorMetadataError{Revision: sha, Path: p, Err: err}
	}
	return v1alpha1.CommitShaState{
		Sha:        file.DrySha,
		CommitTime: file.Date,
		RepoURL:    strings.TrimSuffix(g.repoURL(), ".git"),
		Author:     file.Author,
		Subject:    file.Subject,
		Body:       file.Body,
		References: SanitizeReferences(ctx, file.References),
	}, nil
}

// LoadCommitAndMetadataBlobs prefetches the hydrator.metadata blobs and commit metadata of shas.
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
		requests = append(requests, s+":"+p)
	}
	if err := g.loadBlobs(ctx, requests...); err != nil {
		return fmt.Errorf("git cat-file --batch failed: %w", err)
	}
	g.prefetchCommits(ctx, shas)
	return nil
}

// ---------------------------------------------------------------------------------------------------------
// Conflicts and merges

// HasConflict reports whether merging the proposed branch into the active branch conflicts.
func (g *EnvironmentOperations) HasConflict(ctx context.Context, proposedBranch, activeBranch string) (bool, error) {
	if _, err := g.requireClone(); err != nil {
		return false, err
	}
	activeRev := TrackingRef(activeBranch)
	proposedRev := TrackingRef(proposedBranch)
	var memoKey *conflictMemoKey
	if refs, err := g.readLocalRefs(ctx, activeRev, proposedRev); err == nil {
		activeSha, proposedSha := refs[activeRev], refs[proposedRev]
		if activeSha != "" && proposedSha != "" {
			memoKey = &conflictMemoKey{repoURL: g.repoURL(), activeSha: activeSha, proposedSha: proposedSha}
			if v, ok := conflictMemoGet(*memoKey); ok {
				return v, nil
			}
			activeRev, proposedRev = activeSha, proposedSha
		}
	}

	stdout, stderr, err := g.run(ctx, "merge-tree", "--write-tree", activeRev, proposedRev)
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

// pushBranch pushes commit to refs/heads/<branch> and invalidates the caches of that branch.
func (g *EnvironmentOperations) pushBranch(ctx context.Context, commit, branch string, extraArgs ...string) (string, error) {
	args := append([]string{"push"}, extraArgs...)
	args = append(args, "origin", commit+":"+branchRef(branch))
	_, stderr, err := g.run(ctx, args...)
	delete(g.remoteRefs, branchRef(branch))
	delete(g.localRefs, TrackingRef(branch))
	return stderr, err
}

// MergeWithOursStrategy pushes a merge of active into proposed that keeps the proposed tree.
func (g *EnvironmentOperations) MergeWithOursStrategy(ctx context.Context, proposedBranch, activeBranch string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	proposedRef := TrackingRef(proposedBranch)
	activeRef := TrackingRef(activeBranch)
	stdout, stderr, err := g.run(ctx, "rev-parse", proposedRef+"^{tree}")
	if err != nil {
		return fmt.Errorf("failed to resolve tree for branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	tree := strings.TrimSpace(stdout)
	msg := fmt.Sprintf("Merge %s into %s (ours)", activeBranch, proposedBranch)
	stdout, _, err = g.run(ctx, "commit-tree", tree, "-p", proposedRef, "-p", activeRef, "-m", msg)
	if err != nil {
		return fmt.Errorf("failed to create 'ours' merge commit for branch %q: %w", proposedBranch, err)
	}
	commit := strings.TrimSpace(stdout)
	if stderr, err := g.pushBranch(ctx, commit, proposedBranch); err != nil {
		return fmt.Errorf("failed to push merged branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	return nil
}

// MergeWithOursStrategyForPath pushes a merge of active into proposed whose tree is the active tree with
// activePath replaced by the proposed content.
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
	msg := "Resolve conflicts for " + activePath
	stdout, _, err := g.run(ctx, "commit-tree", tree, "-p", proposedRef, "-p", activeRef, "-m", msg)
	if err != nil {
		return fmt.Errorf("failed to create path-scoped merge commit for branch %q: %w", proposedBranch, err)
	}
	commit := strings.TrimSpace(stdout)
	if stderr, err := g.pushBranch(ctx, commit, proposedBranch); err != nil {
		return fmt.Errorf("failed to push merged branch %q: %w (stderr: %s)", proposedBranch, err, strings.TrimSpace(stderr))
	}
	return nil
}

// overlayTree builds, in a throwaway index, the tree of base with p replaced by source's content at p (B27a).
func (g *EnvironmentOperations) overlayTree(ctx context.Context, base, source, p string) (string, error) {
	repoPath, err := g.requireClone()
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp("", "promoter-index-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temporary index: %w", err)
	}
	indexPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(indexPath) }()
	indexEnv := []string{"GIT_INDEX_FILE=" + indexPath}

	if _, _, err := runGit(ctx, g.gap, repoPath, nil, indexEnv, "read-tree", base); err != nil {
		return "", fmt.Errorf("read-tree %q: %w", base, err)
	}
	pathspec := ":(literal)" + p
	if _, _, err := runGit(ctx, g.gap, repoPath, nil, indexEnv, "rm", "-r", "-f", "--cached", "--ignore-unmatch", "--", pathspec); err != nil {
		return "", fmt.Errorf("rm --cached %q: %w", p, err)
	}
	lsOut, _, err := runGit(ctx, g.gap, repoPath, nil, nil, "ls-tree", source, "--", pathspec)
	if err != nil {
		return "", fmt.Errorf("ls-tree %q %q: %w", source, p, err)
	}
	if strings.TrimSpace(lsOut) != "" {
		if _, _, err := runGit(ctx, g.gap, repoPath, nil, indexEnv, "read-tree", "-i", "--prefix="+p+"/", source+":"+p); err != nil {
			return "", fmt.Errorf("read-tree --prefix=%q: %w", p+"/", err)
		}
	}
	out, _, err := runGit(ctx, g.gap, repoPath, nil, indexEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write-tree: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// GetRevListFirstParent returns up to maxCount first-parent commits starting at revision.
func (g *EnvironmentOperations) GetRevListFirstParent(ctx context.Context, revision string, maxCount int) ([]string, error) {
	stdout, _, err := g.run(ctx, "rev-list", "--first-parent", "--max-count="+strconv.Itoa(maxCount), revision)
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
	_, _, err := g.run(ctx, "merge-base", "--is-ancestor", ancestor, descendant)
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
	stdout, stderr, err := g.run(ctx, "log", "-1", "--format=%P", sha)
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
	_, _, err := g.run(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// ---------------------------------------------------------------------------------------------------------
// Notes

// parseNotesLogOutput parses `%H%x00%N` batch output into sha -> raw note text (B32).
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

// LoadHistoryNotes prefetches promotion-history notes of shas into the history-note cache (best effort).
func (g *EnvironmentOperations) LoadHistoryNotes(ctx context.Context, shas ...string) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	seen := map[string]struct{}{}
	var pending []string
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
		pending = append(pending, k)
	}
	if len(pending) == 0 {
		return nil
	}
	stdout, _, err := g.runWithInput(ctx, strings.Join(pending, "\n")+"\n",
		"log", "--no-walk=unsorted", "--stdin", "-z", "--no-notes", "--notes="+PromoterHistoryNotesRef, "--pretty=format:%H%x00%N")
	if err != nil {
		log.FromContext(ctx).V(4).Info("History note prefetch failed", "error", err.Error())
		return nil
	}
	parsed, err := parseNotesLogOutput(stdout)
	if err != nil {
		log.FromContext(ctx).V(4).Info("History note prefetch output could not be parsed", "error", err.Error())
		return nil
	}
	for sha, note := range parsed {
		g.historyNotes[strings.ToLower(sha)] = note
	}
	return nil
}

// FetchNotes brings both notes refs of the clone in line with the remote, fetching only refs that moved.
func (g *EnvironmentOperations) FetchNotes(ctx context.Context) error {
	if _, err := g.requireClone(); err != nil {
		return err
	}
	noteRefs := []string{HydratorNotesRef, PromoterHistoryNotesRef}
	remote := map[string]string{}
	var unknown []string
	for _, r := range noteRefs {
		if sha, ok := g.remoteRefs[r]; ok {
			remote[r] = sha
			delete(g.remoteRefs, r)
		} else {
			unknown = append(unknown, r)
		}
	}
	if len(unknown) > 0 {
		found, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, unknown)
		if err != nil {
			log.FromContext(ctx).V(4).Info("Notes ref probe failed; fetching notes unconditionally", "error", err.Error())
			for _, r := range noteRefs {
				if err := g.fetchNotesRef(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}
		for _, r := range unknown {
			remote[r] = found[r]
		}
	}

	for _, r := range noteRefs {
		local, localErr := g.localRef(ctx, r)
		remoteSha := remote[r]
		if remoteSha == "" {
			if localErr != nil || local != "" {
				if err := g.deleteLocalNotesRef(ctx, r); err != nil {
					return err
				}
			}
			continue
		}
		if localErr == nil && local == remoteSha {
			continue
		}
		if err := g.fetchNotesRef(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// fetchNotesRef force-fetches one notes ref (B35).
func (g *EnvironmentOperations) fetchNotesRef(ctx context.Context, ref string) error {
	start := time.Now()
	_, stderr, err := g.run(ctx, "fetch", "--no-tags", "origin", "+"+ref+":"+ref)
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
	_, stderr, err := g.run(ctx, "update-ref", "-d", ref)
	delete(g.localRefs, ref)
	if ref == PromoterHistoryNotesRef {
		g.historyNotes = map[string]string{}
	}
	if err != nil {
		return fmt.Errorf("failed to delete local notes ref %q: %w (stderr: %s)", ref, err, strings.TrimSpace(stderr))
	}
	return nil
}

// PromotionHistoryNotesMatchSnapshot reports whether the local promotion-history notes ref equals the remote
// tip recorded by SnapshotRemoteRefs.
func (g *EnvironmentOperations) PromotionHistoryNotesMatchSnapshot(ctx context.Context) (bool, error) {
	remoteSha, ok := g.remoteRefs[PromoterHistoryNotesRef]
	if !ok {
		return false, nil
	}
	local, err := g.localRef(ctx, PromoterHistoryNotesRef)
	if err != nil {
		return false, err
	}
	return local == remoteSha, nil
}

func isNoNoteError(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "no note found")
}

// GetHydratorNote returns the hydrator metadata note of sha, or nil when there is none or it is invalid.
func (g *EnvironmentOperations) GetHydratorNote(ctx context.Context, sha string) (*HydratorMetadata, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	stdout, stderr, err := g.run(ctx, "notes", "--ref="+HydratorNotesRef, "show", sha)
	if err != nil {
		if isNoNoteError(stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read git note for sha %q: %w", sha, err)
	}
	var note HydratorMetadata
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &note); err != nil {
		log.FromContext(ctx).V(4).Info("Ignoring invalid hydrator note", "sha", sha, "error", err.Error())
		return nil, nil
	}
	return &note, nil
}

// FindMatchingHydratorNote returns the hydrator note of startSha, or else the note of the nearest
// first-parent ancestor (within maxAncestors) whose DrySha equals expectedDrySha.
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
	stdout, stderr, err := g.run(ctx, "notes", "--ref="+HydratorNotesRef, "list")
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
	shas, err := g.GetRevListFirstParent(ctx, startSha, maxAncestors)
	if err != nil {
		return nil, err
	}
	for _, s := range shas {
		if s == startSha {
			continue
		}
		if _, ok := noted[strings.ToLower(s)]; !ok {
			continue
		}
		n, err := g.GetHydratorNote(ctx, s)
		if err != nil {
			return nil, err
		}
		if n != nil && n.DrySha == expectedDrySha {
			return n, nil
		}
	}
	return nil, nil
}

// GetHistoryNote returns the promotion-history note of sha, or nil when absent, blank or invalid.
func (g *EnvironmentOperations) GetHistoryNote(ctx context.Context, sha string) (map[string][]string, error) {
	if _, err := g.requireClone(); err != nil {
		return nil, err
	}
	text, ok := g.historyNotes[strings.ToLower(sha)]
	if !ok {
		stdout, stderr, err := g.run(ctx, "notes", "--ref="+PromoterHistoryNotesRef, "show", sha)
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
		log.FromContext(ctx).V(4).Info("Ignoring invalid history note", "sha", sha, "error", err.Error())
		return nil, nil
	}
	return payload, nil
}

func isRetryablePushError(stderr string) bool {
	for _, s := range []string{"non-fast-forward", "fetch first", "[rejected]", "cannot lock ref", "remote rejected"} {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
}

// SetHistoryNote writes (overwrites) the promotion-history note of sha and pushes the notes ref.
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
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err() //nolint:wrapcheck // context error returned as is
			case <-time.After(wait.Jitter(time.Duration(attempt)*historyNoteBaseWait, 1.0)):
			}
		}
		if err := g.fetchNotesRef(ctx, PromoterHistoryNotesRef); err != nil {
			return err
		}
		_, _, err := g.run(ctx, "notes", "--ref="+PromoterHistoryNotesRef, "add", "-f", "-m", string(data), sha)
		delete(g.localRefs, PromoterHistoryNotesRef)
		delete(g.historyNotes, strings.ToLower(sha))
		if err != nil {
			return fmt.Errorf("failed to add history note for sha %q: %w", sha, err)
		}

		start := time.Now()
		_, stderr, err := g.run(ctx, "push", "origin", PromoterHistoryNotesRef+":"+PromoterHistoryNotesRef)
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationPushNotes, metrics.GitOperationResultFromError(err), time.Since(start))
		if err == nil {
			delete(g.remoteRefs, PromoterHistoryNotesRef)
			return nil
		}
		if !isRetryablePushError(stderr) {
			return fmt.Errorf("failed to push history note for sha %q: %w", sha, err)
		}
		lastErr = err
		log.FromContext(ctx).V(4).Info("History note push rejected; retrying", "sha", sha, "attempt", attempt, "error", err.Error())
	}
	return fmt.Errorf("failed to push history note after %d attempts: %w", historyNoteAttempts, lastErr)
}

// ---------------------------------------------------------------------------------------------------------
// Trailers

// AddTrailerToCommitMessage appends "key: value" to commitMessage with `git interpret-trailers`.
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

// ParseTrailersFromMessage parses the trailers of commitMessage with `git interpret-trailers --only-trailers`.
func ParseTrailersFromMessage(ctx context.Context, commitMessage string) (map[string][]string, error) {
	cmd := exec.CommandContext(ctx, gitBin, "interpret-trailers", "--only-trailers")
	cmd.Stdin = strings.NewReader(commitMessage)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("failed to run git interpret-trailers: %w", err)
	}
	return parseTrailerLines(stdout.String()), nil
}

// promotionTrailers returns the history note of sha when it parses to a non-empty map, otherwise its
// commit-message trailers (B44).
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

func hasNonEmpty(m map[string][]string, key string) bool {
	return slices.ContainsFunc(m[key], func(v string) bool { return v != "" })
}

func firstValue(m map[string][]string, key string) string {
	if vs := m[key]; len(vs) > 0 {
		return vs[0]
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

// ---------------------------------------------------------------------------------------------------------
// Restore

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

// RestoreAlreadyReleasedError reports that the active tip already restores TargetSha and has been unblocked.
type RestoreAlreadyReleasedError struct {
	ActiveTip string
	TargetSha string
}

// Error implements error.
func (e *RestoreAlreadyReleasedError) Error() string {
	return fmt.Sprintf("active tip %q already restores %q and carries %s; it cannot be restored again until the active branch moves",
		e.ActiveTip, e.TargetSha, constants.TrailerRestoreUnblockedAt)
}

func (g *EnvironmentOperations) revParse(ctx context.Context, rev string) (string, error) {
	stdout, stderr, err := g.run(ctx, "rev-parse", "--verify", rev)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %q: %w (stderr: %s)", rev, err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout), nil
}

// RestoreActiveBranch moves the active branch to a new commit whose content is targetSha's (at activePath).
func (g *EnvironmentOperations) RestoreActiveBranch(ctx context.Context, activeBranch, activePath, targetSha string) (RestoreResult, error) {
	logger := log.FromContext(ctx)
	if _, err := g.requireClone(); err != nil {
		return RestoreResult{}, err
	}

	// 1. Snapshot (best effort).
	if err := g.SnapshotRemoteRefs(ctx, activeBranch); err != nil {
		logger.Info("Failed to snapshot remote refs before restore", "branch", activeBranch, "error", err.Error())
	}

	// 2. Active tip.
	activeTip, err := g.GetBranchSha(ctx, activeBranch, "")
	if err != nil {
		return RestoreResult{}, err
	}

	// 3. The target must be in the active branch's history.
	if _, stderr, err := g.run(ctx, "cat-file", "-e", targetSha+"^{commit}"); err != nil {
		return RestoreResult{}, fmt.Errorf("%q is not a commit in the history of active branch %q (commit %q is not in the history of active branch %q): %w (stderr: %s)",
			targetSha, activeBranch, targetSha, activeBranch, err, strings.TrimSpace(stderr))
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
		wantTree, err = g.overlayTree(ctx, TrackingRef(activeBranch), targetSha, activePath)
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
		already = firstValue(trailers, constants.TrailerRestoredFrom) == targetSha
		if !already {
			return RestoreResult{ActiveSha: activeTip, Unchanged: true}, nil
		}
	}

	// 7. Create the restore commit, or reuse the tip that already restores the target.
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
		restoreSha, err = g.createRestoreCommit(ctx, activeBranch, targetSha, activeTip, wantTree)
		if err != nil {
			return RestoreResult{}, err
		}
	}

	// 8. The version that was rolled back.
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

// createRestoreCommit creates the restore commit, writes its note and pushes it to the active branch.
func (g *EnvironmentOperations) createRestoreCommit(ctx context.Context, activeBranch, targetSha, activeTip, wantTree string) (string, error) {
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
	slices.Sort(keys)
	for _, k := range keys {
		for _, v := range trailers[k] {
			fmt.Fprintf(&msg, "%s: %s\n", k, v)
		}
	}
	fmt.Fprintf(&msg, "%s: %s\n", constants.TrailerRestoredFrom, targetSha)

	stdout, stderr, err := g.run(ctx, "commit-tree", wantTree, "-p", activeTip, "-m", msg.String())
	if err != nil {
		return "", fmt.Errorf("failed to create restore commit for %q: commit-tree: %w (stderr: %s)", activeBranch, err, strings.TrimSpace(stderr))
	}
	restoreSha := strings.TrimSpace(stdout)

	// The note is written before the branch is pushed (B48).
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

	if stderr, err := g.pushBranch(ctx, restoreSha, activeBranch, "--force-with-lease="+branchRef(activeBranch)+":"+activeTip); err != nil {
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
	return hasNonEmpty(trailers, constants.TrailerRestoredFrom), nil
}

// RestoreBlockState describes the restore (if any) that sha is.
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

// UnblockRestore records Promoter-restore-unblocked-at in the history note of a restore commit.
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

// ---------------------------------------------------------------------------------------------------------
// Reference sanitization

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

// SanitizeReferences clears invalid Sha / RepoURL fields of hydrator.metadata references in place and returns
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
