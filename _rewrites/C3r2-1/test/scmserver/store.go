package scmserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// zeroSHA is the all-zero object name used for created and deleted refs.
const zeroSHA = "0000000000000000000000000000000000000000"

// PR states.
const (
	stateOpen   = "open"
	stateClosed = "closed"
	stateMerged = "merged"
)

// errNotFound is wrapped by every store lookup failure.
var errNotFound = errors.New("not found")

// hiddenForever is the hiddenUntil of a PR hidden by the admin "hide" action.
var hiddenForever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// repo is a hosted repository. Fields other than gitMu are guarded by Server.mu.
type repo struct {
	gitMu sync.Mutex // serializes git read-modify-write operations on this repository

	id            int64
	provider      Provider
	owner         string
	project       string
	name          string
	defaultBranch string
	createdAt     time.Time
	uuid          string
	projectUUID   string
	dir           string // absolute path of the bare repository
	relPath       string // path relative to the data dir
	parent        *repo
	archived      bool
	deleted       bool
	labels        []*repoLabel
	protection    map[string][]string // target branch -> required contexts
	prs           []*pullRequest
	nextNumber    int
}

type repoLabel struct {
	id          int64
	name        string
	color       string
	description string
}

// fullName returns owner/name, or org/project/name for Azure DevOps.
func (r *repo) fullName() string {
	if r.provider == AzureDevOps {
		return r.owner + "/" + r.project + "/" + r.name
	}
	return r.owner + "/" + r.name
}

// root returns the root of r's fork network and r's depth.
func (r *repo) root() (*repo, int) {
	cur, depth := r, 0
	for cur.parent != nil {
		cur = cur.parent
		depth++
	}
	return cur, depth
}

// pullRequest is server state for a PR/MR. Guarded by Server.mu.
type pullRequest struct {
	id                    int64
	repo                  *repo
	number                int
	title                 string
	body                  string
	source                string
	target                string
	author                string
	state                 string
	headSHA               string
	baseSHA               string
	labels                []string
	version               int
	conflicts             bool
	mergeScheduled        bool
	mergeableAt           time.Time
	previewMergeSHA       string
	mergeCommitSHA        string
	squashCommitSHA       string
	squashed              bool
	iterations            []prIteration
	prStatuses            []*prStatus
	completion            *queuedCompletion
	completionFailure     string
	completionRequestedAt *time.Time
	asyncMerge            *mergeTask
	hiddenUntil           time.Time
	createdAt             time.Time
	updatedAt             time.Time
	closedAt              *time.Time
	mergedAt              *time.Time
	closeSourceBranch     bool
	deleted               bool
}

type prIteration struct {
	id      int
	head    string
	base    string
	reason  string
	created time.Time
}

type prStatus struct {
	id          int64
	context     string
	genre       string
	state       string
	description string
	targetURL   string
	iterationID int
	createdBy   string
	created     time.Time
	updated     time.Time
}

// queuedCompletion is an Azure DevOps completion waiting for the scheduler.
type queuedCompletion struct {
	due          time.Time
	author       string
	squash       bool
	message      string
	expectedHead string
	options      map[string]any
	deleteSource bool
}

// mergeTask is a Bitbucket Cloud asynchronous merge.
type mergeTask struct {
	id       string
	prID     int64
	due      time.Time
	author   string
	squash   bool
	message  string
	status   string // PENDING, SUCCESS, FAILED
	failure  string
	location string
}

func (pr *pullRequest) mergeabilityKnown(now time.Time) bool {
	return pr.mergeScheduled && !now.Before(pr.mergeableAt)
}

func (pr *pullRequest) hidden(now time.Time) bool {
	return now.Before(pr.hiddenUntil)
}

// commitStatus is a commit status, build status or check run. Guarded by Server.mu.
type commitStatus struct {
	id          int64
	repo        *repo
	sha         string
	context     string
	state       string
	description string
	targetURL   string
	createdAt   time.Time
	updatedAt   time.Time
	creator     string

	// GitHub check runs.
	checkRun    bool
	status      string
	conclusion  string
	externalID  string
	output      map[string]any
	startedAt   *time.Time
	completedAt *time.Time

	// Azure DevOps.
	genre string

	// GitLab.
	ref string

	// Bitbucket Cloud / Data Center.
	name        string
	parent      string
	buildNumber string
	duration    int64
	testResults any
	legacy      bool
}

// newIDLocked returns the next global ID. Caller holds s.mu.
func (s *Server) newIDLocked() int64 {
	s.nextID++
	return s.nextID
}

func absPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", p, err)
	}
	return abs, nil
}

// ---- lookups (caller holds s.mu) ----

func (s *Server) repoByIDLocked(id int64) (*repo, error) {
	r, ok := s.repos[id]
	if !ok || r.deleted {
		return nil, fmt.Errorf("repository %d: %w", id, errNotFound)
	}
	return r, nil
}

// sortedReposLocked returns every repository ordered by ID.
func (s *Server) sortedReposLocked() []*repo {
	out := make([]*repo, 0, len(s.repos))
	for _, r := range s.repos {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// findRepoLocked finds a repository of p by owner, project and name (case-insensitive).
func (s *Server) findRepoLocked(p Provider, owner, project, name string) *repo {
	var found *repo
	for _, r := range s.repos {
		if r.provider != p || r.deleted {
			continue
		}
		if strings.EqualFold(r.owner, owner) && strings.EqualFold(r.name, name) &&
			(p != AzureDevOps || strings.EqualFold(r.project, project)) {
			if found == nil || r.id < found.id {
				found = r
			}
		}
	}
	return found
}

// findRepo is findRepoLocked taking the lock.
func (s *Server) findRepo(p Provider, owner, project, name string) *repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findRepoLocked(p, owner, project, name)
}

// findPRLocked returns the non-deleted PR with number n of r.
func (r *repo) findPR(n int) *pullRequest {
	for _, pr := range r.prs {
		if pr.number == n && !pr.deleted {
			return pr
		}
	}
	return nil
}

// livePRs returns r's non-deleted PRs, oldest first.
func (r *repo) livePRs() []*pullRequest {
	out := make([]*pullRequest, 0, len(r.prs))
	for _, pr := range r.prs {
		if !pr.deleted {
			out = append(out, pr)
		}
	}
	return out
}

// openPRFor returns the open PR for source -> target, if any.
func (r *repo) openPRFor(source, target string) *pullRequest {
	for _, pr := range r.prs {
		if !pr.deleted && pr.state == stateOpen && pr.source == source && pr.target == target {
			return pr
		}
	}
	return nil
}

// ---- repositories ----

var (
	segmentRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	bbdcKeyRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
)

func validateRepoRequest(req CreateRepoRequest) error {
	if !req.Provider.Valid() {
		return fmt.Errorf("unknown provider %q", req.Provider)
	}
	if req.Owner == "" || req.Name == "" {
		return errors.New("owner and name are required")
	}
	if req.Provider == AzureDevOps && req.Project == "" {
		return errors.New("project is required for Azure DevOps repositories")
	}
	if strings.Contains(req.Owner, "..") || strings.Contains(req.Project, "..") || strings.Contains(req.Name, "..") {
		return errors.New(`owner, project and name must not contain ".."`)
	}
	check := func(v string, allowSlash bool) error {
		segs := []string{v}
		if allowSlash {
			segs = strings.Split(v, "/")
		}
		for _, seg := range segs {
			if !segmentRe.MatchString(seg) {
				return fmt.Errorf("invalid name %q: use letters, digits, '.', '-' and '_'", v)
			}
		}
		return nil
	}
	if err := check(req.Owner, req.Provider == GitLab); err != nil {
		return err
	}
	if req.Provider == AzureDevOps {
		if err := check(req.Project, false); err != nil {
			return err
		}
	}
	if err := check(req.Name, false); err != nil {
		return err
	}
	if req.Provider == BitbucketDataCenter && !bbdcKeyRe.MatchString(req.Owner) {
		return fmt.Errorf("invalid Bitbucket Data Center project key %q: it must start with a letter and contain only letters, digits and '_'", req.Owner)
	}
	if req.ForkOf != 0 && req.Provider != GitHub {
		return errors.New("only GitHub repositories can be forked")
	}
	if req.ForkOf != 0 && req.Init {
		return errors.New("init cannot be combined with forkOf: a fork copies its parent's branches")
	}
	return nil
}

// badRequestError marks admin validation errors (400).
type badRequestError struct{ err error }

func (e badRequestError) Error() string { return e.err.Error() }
func (e badRequestError) Unwrap() error { return e.err }

func badRequest(err error) error { return badRequestError{err: err} }

// CreateRepo creates a bare repository (B10, B11).
func (s *Server) CreateRepo(ctx context.Context, req CreateRepoRequest) (RepoInfo, error) {
	if err := validateRepoRequest(req); err != nil {
		return RepoInfo{}, badRequest(err)
	}
	s.mu.Lock()
	var parent *repo
	if req.ForkOf != 0 {
		pr, ok := s.repos[req.ForkOf]
		if !ok || pr.deleted || pr.provider != GitHub {
			s.mu.Unlock()
			return RepoInfo{}, badRequest(fmt.Errorf("fork parent %d: %w", req.ForkOf, errNotFound))
		}
		parent = pr
	}
	if s.findRepoLocked(req.Provider, req.Owner, req.Project, req.Name) != nil {
		s.mu.Unlock()
		return RepoInfo{}, badRequest(fmt.Errorf("repository %s/%s already exists", req.Owner, req.Name))
	}
	r := &repo{
		id:            s.newIDLocked(),
		provider:      req.Provider,
		owner:         req.Owner,
		project:       req.Project,
		name:          req.Name,
		defaultBranch: req.DefaultBranch,
		createdAt:     s.now(),
		parent:        parent,
		protection:    map[string][]string{},
	}
	if r.defaultBranch == "" {
		r.defaultBranch = "main"
		if parent != nil {
			r.defaultBranch = parent.defaultBranch
		}
	}
	switch req.Provider {
	case AzureDevOps:
		r.uuid = uuid.NewString()
		key := strings.ToLower(req.Owner + "/" + req.Project)
		if s.projectUUIDs[key] == "" {
			s.projectUUIDs[key] = uuid.NewString()
		}
		r.projectUUID = s.projectUUIDs[key]
	case BitbucketCloud:
		r.uuid = "{" + uuid.NewString() + "}"
	default:
	}
	parts := []string{string(req.Provider), req.Owner}
	if req.Provider == AzureDevOps {
		parts = append(parts, req.Project)
	}
	parts = append(parts, req.Name+".git")
	r.relPath = filepath.ToSlash(filepath.Join(parts...))
	r.dir = filepath.Join(s.dataDir, filepath.FromSlash(r.relPath))
	var parentDir string
	if parent != nil {
		parentDir = parent.dir
	}
	s.repos[r.id] = r
	s.mu.Unlock()

	r.gitMu.Lock()
	err := s.initRepo(ctx, r, parentDir, req.Init)
	r.gitMu.Unlock()
	if err != nil {
		s.mu.Lock()
		delete(s.repos, r.id)
		s.mu.Unlock()
		_ = os.RemoveAll(r.dir)
		return RepoInfo{}, err
	}
	return s.repoInfo(ctx, r.id)
}

// initRepo creates the bare repository on disk. Caller holds r.gitMu.
func (s *Server) initRepo(ctx context.Context, r *repo, parentDir string, initCommit bool) error {
	if err := os.MkdirAll(filepath.Dir(r.dir), 0o755); err != nil {
		return fmt.Errorf("create repository directory: %w", err)
	}
	if _, err := s.git(ctx, "", nil, nil, "init", "--bare", "--quiet", "--initial-branch="+r.defaultBranch, r.dir); err != nil {
		return err
	}
	for _, kv := range [][2]string{
		{"http.receivepack", "true"},
		{"uploadpack.allowReachableSHA1InWant", "true"},
		{"uploadpack.allowFilter", "true"},
		{"receive.advertisePushOptions", "true"},
		{"gc.auto", "0"},
		{"receive.autogc", "false"},
		{"core.logAllRefUpdates", "false"},
	} {
		if _, err := s.git(ctx, r.dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	if _, err := s.git(ctx, r.dir, nil, nil, "symbolic-ref", "HEAD", "refs/heads/"+r.defaultBranch); err != nil {
		return err
	}
	if parentDir != "" {
		if _, err := s.git(ctx, r.dir, nil, nil, "fetch", "--quiet", "--no-tags", parentDir, "+refs/heads/*:refs/heads/*"); err != nil {
			return err
		}
	}
	if initCommit {
		sha, err := s.writeCommit(ctx, r.dir, "", false, map[string]string{"README.md": "# " + r.name + "\n"}, nil,
			"Initial commit", defaultAuthor(), defaultAuthor())
		if err != nil {
			return err
		}
		if err := s.updateRef(ctx, r.dir, "refs/heads/"+r.defaultBranch, sha, zeroSHA); err != nil {
			return err
		}
	}
	return nil
}

// repoInfo builds RepoInfo including branches.
func (s *Server) repoInfo(ctx context.Context, id int64) (RepoInfo, error) {
	s.mu.Lock()
	r, err := s.repoByIDLocked(id)
	if err != nil {
		s.mu.Unlock()
		return RepoInfo{}, err
	}
	info := s.repoInfoLocked(r)
	dir := r.dir
	s.mu.Unlock()
	branches, err := s.branches(ctx, dir)
	if err != nil {
		return RepoInfo{}, err
	}
	if len(branches) > 0 {
		info.Branches = branches
	}
	return info, nil
}

func (s *Server) cloneURL(r *repo) string {
	base := s.baseURL(r.provider)
	switch r.provider {
	case AzureDevOps:
		return base + "/" + r.owner + "/" + r.project + "/_git/" + r.name
	case BitbucketDataCenter:
		return base + "/scm/" + r.owner + "/" + r.name + ".git"
	default:
		return base + "/" + r.owner + "/" + r.name + ".git"
	}
}

func (s *Server) repoInfoLocked(r *repo) RepoInfo {
	info := RepoInfo{
		CreatedAt:     r.createdAt,
		Provider:      r.provider,
		Owner:         r.owner,
		Project:       r.project,
		Name:          r.name,
		FullName:      r.fullName(),
		DefaultBranch: r.defaultBranch,
		CloneURL:      s.cloneURL(r),
		UUID:          r.uuid,
		ProjectUUID:   r.projectUUID,
		ID:            r.id,
		Archived:      r.archived,
	}
	if r.parent != nil {
		info.ForkOf = r.parent.id
	}
	return info
}

// listRepos returns every repository ordered by ID (without branches).
func (s *Server) listRepos() []RepoInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []RepoInfo{}
	for _, r := range s.sortedReposLocked() {
		out = append(out, s.repoInfoLocked(r))
	}
	return out
}

// deleteRepo removes a repository, its PRs, statuses and directory, and re-parents its forks (B11a).
func (s *Server) deleteRepo(id int64) error {
	s.mu.Lock()
	r, err := s.repoByIDLocked(id)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	s.mu.Lock()
	r.deleted = true
	delete(s.repos, id)
	for _, other := range s.repos {
		if other.parent == r {
			other.parent = r.parent
		}
	}
	kept := s.statuses[:0]
	for _, st := range s.statuses {
		if st.repo != r {
			kept = append(kept, st)
		}
	}
	s.statuses = kept
	for _, pr := range r.prs {
		pr.deleted = true
	}
	for k, t := range s.mergeTasks {
		for _, pr := range r.prs {
			if t.prID == pr.id {
				delete(s.mergeTasks, k)
			}
		}
	}
	s.mu.Unlock()
	if err := os.RemoveAll(r.dir); err != nil {
		return fmt.Errorf("remove repository: %w", err)
	}
	return nil
}

// Reset deletes every repository, PR, status, credential, app, webhook, delivery, fault and request record and
// restores default behaviors.
func (s *Server) Reset() error {
	s.mu.Lock()
	repos := s.sortedReposLocked()
	s.mu.Unlock()
	var errs []error
	for _, r := range repos {
		if err := s.deleteRepo(r.id); err != nil && !errors.Is(err, errNotFound) {
			errs = append(errs, err)
		}
	}
	s.mu.Lock()
	s.repos = map[int64]*repo{}
	s.statuses = nil
	s.azureNumbers = map[string]int{}
	s.mergeTasks = map[string]*mergeTask{}
	s.mu.Unlock()
	s.clearAuth()
	s.clearWebhooks()
	s.ClearFaults()
	s.clearRequests()
	s.resetBehaviors()
	return errors.Join(errs...)
}

// ---- pull requests ----

// prInfoLocked converts a PR to PullRequestInfo. Caller holds s.mu.
func (s *Server) prInfoLocked(pr *pullRequest) PullRequestInfo {
	now := s.now()
	info := PullRequestInfo{
		CreatedAt:             pr.createdAt,
		UpdatedAt:             pr.updatedAt,
		ClosedAt:              copyTime(pr.closedAt),
		MergedAt:              copyTime(pr.mergedAt),
		CompletionRequestedAt: copyTime(pr.completionRequestedAt),
		Provider:              pr.repo.provider,
		Repo:                  pr.repo.fullName(),
		State:                 pr.state,
		Title:                 pr.title,
		Body:                  pr.body,
		Source:                pr.source,
		Target:                pr.target,
		Author:                pr.author,
		HeadSHA:               pr.headSHA,
		BaseSHA:               pr.baseSHA,
		MergeCommitSHA:        pr.mergeCommitSHA,
		SquashCommitSHA:       pr.squashCommitSHA,
		PreviewMergeSHA:       pr.previewMergeSHA,
		CompletionFailure:     pr.completionFailure,
		Labels:                append([]string{}, pr.labels...),
		Iterations:            len(pr.iterations),
		ID:                    pr.id,
		RepoID:                pr.repo.id,
		Number:                pr.number,
		Conflicts:             pr.conflicts,
		MergeabilityKnown:     pr.mergeabilityKnown(now),
		CompletionQueued:      pr.completion != nil,
		AsyncMergePending:     pr.asyncMerge != nil,
		HiddenFromLists:       pr.hidden(now),
		Squashed:              pr.squashed,
	}
	for _, st := range pr.prStatuses {
		info.Statuses = append(info.Statuses, PullRequestStatusInfo{
			Context: st.context, Genre: st.genre, State: st.state, IterationID: st.iterationID,
		})
	}
	return info
}

func copyTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// PullRequests returns the PRs of repoID (0 = all repositories), oldest first.
func (s *Server) PullRequests(repoID int64) []PullRequestInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []PullRequestInfo{}
	var prs []*pullRequest
	for _, r := range s.sortedReposLocked() {
		if repoID != 0 && r.id != repoID {
			continue
		}
		prs = append(prs, r.livePRs()...)
	}
	sort.SliceStable(prs, func(i, j int) bool {
		if !prs[i].createdAt.Equal(prs[j].createdAt) {
			return prs[i].createdAt.Before(prs[j].createdAt)
		}
		return prs[i].id < prs[j].id
	})
	for _, pr := range prs {
		out = append(out, s.prInfoLocked(pr))
	}
	return out
}

// CommitStatuses returns the statuses of repoID (0 = all) on sha ("" = all), oldest first.
func (s *Server) CommitStatuses(repoID int64, sha string) []CommitStatusInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []CommitStatusInfo{}
	for _, st := range s.statuses {
		if repoID != 0 && st.repo.id != repoID {
			continue
		}
		if sha != "" && !strings.EqualFold(st.sha, sha) {
			continue
		}
		out = append(out, CommitStatusInfo{
			CreatedAt:   st.createdAt,
			UpdatedAt:   st.updatedAt,
			Repo:        st.repo.fullName(),
			SHA:         st.sha,
			Context:     st.context,
			State:       st.state,
			Description: st.description,
			TargetURL:   st.targetURL,
			Status:      st.status,
			Conclusion:  st.conclusion,
			ID:          st.id,
			RepoID:      st.repo.id,
		})
	}
	return out
}

// statusesForLocked returns r's statuses on sha, oldest first.
func (s *Server) statusesForLocked(r *repo, sha string) []*commitStatus {
	var out []*commitStatus
	for _, st := range s.statuses {
		if st.repo == r && strings.EqualFold(st.sha, sha) {
			out = append(out, st)
		}
	}
	return out
}

// addStatusLocked stores a new status.
func (s *Server) addStatusLocked(st *commitStatus) {
	st.id = s.newIDLocked()
	s.statuses = append(s.statuses, st)
}

// succeeded reports whether a status state counts as success (B-SUCC).
func succeeded(state, conclusion string) bool {
	switch strings.ToLower(state) {
	case "success", "successful", "succeeded":
		return true
	case "completed":
		return strings.EqualFold(conclusion, "success")
	}
	return false
}

// missingRequiredLocked returns the required contexts of pr's target that have no successful latest status on
// the head (B-REQ), for github, gitlab, bitbucket, gitea and forgejo.
func (s *Server) missingRequiredLocked(pr *pullRequest) []string {
	required := pr.repo.protection[pr.target]
	if len(required) == 0 {
		return nil
	}
	statuses := s.statusesForLocked(pr.repo, pr.headSHA)
	var missing []string
	for _, ctx := range required {
		var latest *commitStatus
		for _, st := range statuses {
			if st.context != ctx {
				continue
			}
			if latest == nil || !st.updatedAt.Before(latest.updatedAt) {
				latest = st
			}
		}
		if latest == nil || !succeeded(latest.state, latest.conclusion) {
			missing = append(missing, ctx)
		}
	}
	return missing
}

// setProtection stores the required contexts of branch (B-REQ).
func (s *Server) setProtection(id int64, branch string, contexts []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.repoByIDLocked(id)
	if err != nil {
		return err
	}
	if len(contexts) == 0 {
		delete(r.protection, branch)
		return nil
	}
	r.protection[branch] = append([]string(nil), contexts...)
	return nil
}

// conflictError marks admin errors answered with 409.
type conflictError struct{ msg string }

func (e conflictError) Error() string { return e.msg }

// setArchived sets or clears the archived flag (B-ARCH1).
func (s *Server) setArchived(id int64, archived bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.repoByIDLocked(id)
	if err != nil {
		return err
	}
	switch r.provider {
	case GitHub, GitLab, Gitea, Forgejo, BitbucketDataCenter:
	default:
		return badRequest(fmt.Errorf("archiving is not modelled for %s", r.provider))
	}
	if archived && r.provider == BitbucketDataCenter {
		for _, pr := range r.prs {
			if !pr.deleted && pr.state == stateOpen {
				return conflictError{msg: "cannot archive repository because it has open pull requests"}
			}
		}
	}
	r.archived = archived
	return nil
}

// labelNumberLocked returns a stable number for an Azure label name.
func (s *Server) labelNumberLocked(name string) int64 {
	key := strings.ToLower(name)
	if n, ok := s.labelNums[key]; ok {
		return n
	}
	n := s.newIDLocked()
	s.labelNums[key] = n
	return n
}
