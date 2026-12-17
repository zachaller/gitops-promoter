package scmserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// statusError is an error with an HTTP status for the admin API.
type statusError struct {
	msg    string
	status int
}

func (e *statusError) Error() string { return e.msg }

func errStatus(status int, format string, args ...any) error {
	return &statusError{status: status, msg: fmt.Sprintf(format, args...)}
}

// httpStatusOf returns the HTTP status of err (400 when it carries none).
func httpStatusOf(err error) int {
	if se, ok := errors.AsType[*statusError](err); ok {
		return se.status
	}
	return http.StatusBadRequest
}

var errRepoNotFound = &statusError{status: http.StatusNotFound, msg: "repository not found"}

// repo is one hosted repository.
type repo struct {
	createdAt     time.Time
	gitMu         *sync.Mutex
	protection    map[string][]string // target branch -> required contexts
	provider      Provider
	owner         string
	project       string
	name          string
	defaultBranch string
	uuid          string
	projectUUID   string
	dir           string // absolute path of the bare repository
	rel           string // path relative to DataDir
	labels        []*repoLabel
	id            int64
	nextNumber    int
}

// repoLabel is a repository (or project) label.
type repoLabel struct {
	name        string
	color       string
	description string
	id          int64
}

func (r *repo) fullName() string {
	if r.provider == AzureDevOps {
		return r.owner + "/" + r.project + "/" + r.name
	}
	return r.owner + "/" + r.name
}

// iteration is an Azure DevOps pull request iteration.
type iteration struct {
	created time.Time
	source  string
	target  string
	reason  string
	id      int
}

// prStatus is an Azure DevOps pull request status.
type prStatus struct {
	created     time.Time
	context     string
	genre       string
	state       string
	description string
	targetURL   string
	id          int64
	iterationID int
}

// completion is a queued Azure DevOps completion.
type completion struct {
	requested    time.Time
	due          time.Time
	author       string
	strategy     string
	message      string
	expectedHead string
	deleteSource bool
}

// asyncMerge is a pending Bitbucket Cloud merge task.
type asyncMerge struct {
	due     time.Time
	task    string
	author  string
	message string
	squash  bool
}

// pullRequest is the server state of one pull/merge request.
type pullRequest struct {
	createdAt             time.Time
	updatedAt             time.Time
	mergeableAt           time.Time
	hiddenUntil           time.Time
	closedAt              *time.Time
	mergedAt              *time.Time
	completionRequestedAt *time.Time
	completion            *completion
	asyncMerge            *asyncMerge
	title                 string
	body                  string
	source                string
	target                string
	author                string
	state                 string
	headSHA               string
	baseSHA               string
	previewMergeSHA       string
	mergeCommitSHA        string
	squashCommitSHA       string
	completionFailure     string
	labels                []string
	iterations            []iteration
	prStatuses            []prStatus
	id                    int64
	repoID                int64
	number                int
	version               int
	conflicts             bool
	mergeScheduled        bool
	squashed              bool
	closeSourceBranch     bool
}

func (pr *pullRequest) clone() *pullRequest {
	c := *pr
	c.labels = slices.Clone(pr.labels)
	if c.labels == nil {
		c.labels = []string{}
	}
	c.iterations = slices.Clone(pr.iterations)
	c.prStatuses = slices.Clone(pr.prStatuses)
	if pr.completion != nil {
		cc := *pr.completion
		c.completion = &cc
	}
	if pr.asyncMerge != nil {
		am := *pr.asyncMerge
		c.asyncMerge = &am
	}
	return &c
}

func (pr *pullRequest) isOpen() bool { return pr.state == stateOpen }

// mergeabilityKnown reports whether the mergeability of pr is known at now.
func (pr *pullRequest) mergeabilityKnown(now time.Time) bool {
	return pr.mergeScheduled && !now.Before(pr.mergeableAt)
}

func (pr *pullRequest) hidden(now time.Time) bool {
	return now.Before(pr.hiddenUntil)
}

// commitStatus is one commit status, build status or check run.
type commitStatus struct {
	createdAt   time.Time
	updatedAt   time.Time
	startedAt   *time.Time
	completedAt *time.Time
	context     string
	genre       string
	name        string
	state       string
	description string
	targetURL   string
	status      string
	conclusion  string
	externalID  string
	outTitle    string
	outSummary  string
	outText     string
	ref         string
	parent      string
	buildNumber string
	testResults any
	duration    int64
	id          int64
	repoID      int64
	sha         string
	checkRun    bool
	legacy      bool
	hasOutput   bool
}

// principal is the authenticated caller of a provider request.
type principal struct {
	name           string
	key            string
	installationID int64
	appID          int64
}

// newIDLocked returns the next global ID. Callers hold s.mu.
func (s *Server) newIDLocked() int64 {
	s.nextID++
	return s.nextID
}

var (
	segmentRe  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	bbdcKeyRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
	reqRunesRe = regexp.MustCompile(`\.\.`)
)

func validateRepoRequest(req CreateRepoRequest) error {
	if req.Owner == "" || req.Name == "" {
		return errors.New("owner and name are required")
	}
	if req.Provider == AzureDevOps && req.Project == "" {
		return errors.New("project is required for Azure DevOps repositories")
	}
	for _, v := range []string{req.Owner, req.Project, req.Name} {
		if reqRunesRe.MatchString(v) {
			return errors.New(`owner, project and name must not contain ".."`)
		}
	}
	ownerSegments := []string{req.Owner}
	if req.Provider == GitLab {
		ownerSegments = strings.Split(req.Owner, "/")
	}
	values := append([]string{}, ownerSegments...)
	if req.Provider == AzureDevOps {
		values = append(values, req.Project)
	}
	values = append(values, req.Name)
	for _, v := range values {
		if !segmentRe.MatchString(v) {
			return fmt.Errorf("invalid name %q: use letters, digits, '.', '-' and '_'", v)
		}
	}
	if req.Provider == BitbucketDataCenter && !bbdcKeyRe.MatchString(req.Owner) {
		return fmt.Errorf("invalid Bitbucket Data Center project key %q: it must start with a letter and contain only letters, digits and '_'", req.Owner)
	}
	return nil
}

// CreateRepo creates a bare repository with the requested metadata.
func (s *Server) CreateRepo(ctx context.Context, req CreateRepoRequest) (RepoInfo, error) {
	if !req.Provider.Valid() {
		return RepoInfo{}, fmt.Errorf("unknown provider %q", req.Provider)
	}
	if err := validateRepoRequest(req); err != nil {
		return RepoInfo{}, err
	}
	if req.Provider != AzureDevOps {
		req.Project = ""
	}
	if req.DefaultBranch == "" {
		req.DefaultBranch = "main"
	}

	parts := []string{string(req.Provider)}
	parts = append(parts, strings.Split(req.Owner, "/")...)
	if req.Project != "" {
		parts = append(parts, req.Project)
	}
	parts = append(parts, req.Name+".git")
	rel := filepath.Join(parts...)

	s.mu.Lock()
	for _, r := range s.repos {
		if r.provider == req.Provider && strings.EqualFold(r.owner, req.Owner) &&
			strings.EqualFold(r.project, req.Project) && strings.EqualFold(r.name, req.Name) {
			s.mu.Unlock()
			return RepoInfo{}, fmt.Errorf("repository %s/%s already exists", req.Owner, req.Name)
		}
	}
	rp := &repo{
		id:            s.newIDLocked(),
		provider:      req.Provider,
		owner:         req.Owner,
		project:       req.Project,
		name:          req.Name,
		defaultBranch: req.DefaultBranch,
		createdAt:     s.now(),
		gitMu:         &sync.Mutex{},
		protection:    map[string][]string{},
		dir:           filepath.Join(s.dataDir, rel),
		rel:           rel,
	}
	switch req.Provider {
	case AzureDevOps:
		rp.uuid = uuid.NewString()
		key := strings.ToLower(req.Owner + "/" + req.Project)
		if id, ok := s.azureProjectIDs[key]; ok {
			rp.projectUUID = id
		} else {
			rp.projectUUID = uuid.NewString()
			s.azureProjectIDs[key] = rp.projectUUID
		}
	case BitbucketCloud:
		rp.uuid = "{" + uuid.NewString() + "}"
	default:
	}
	// Reserve the repository so concurrent creates of the same name fail, then initialize it on disk.
	s.repos[rp.id] = rp
	s.mu.Unlock()

	if err := s.initBareRepo(ctx, rp); err != nil {
		s.mu.Lock()
		delete(s.repos, rp.id)
		s.mu.Unlock()
		_ = os.RemoveAll(rp.dir)
		return RepoInfo{}, err
	}
	if req.Init {
		if _, err := s.Commit(ctx, rp.id, CommitRequest{
			Branch:  rp.defaultBranch,
			Files:   map[string]string{"README.md": "# " + rp.name + "\n"},
			Message: "Initial commit",
		}); err != nil {
			return RepoInfo{}, fmt.Errorf("initial commit: %w", err)
		}
	}
	return s.repoInfo(rp), nil
}

// deleteRepo removes a repository, its pull requests, statuses and directory.
func (s *Server) deleteRepo(id int64) error {
	s.mu.Lock()
	rp, ok := s.repos[id]
	if !ok {
		s.mu.Unlock()
		return errRepoNotFound
	}
	delete(s.repos, id)
	for pid, pr := range s.prs {
		if pr.repoID == id {
			delete(s.prs, pid)
		}
	}
	s.statuses = slices.DeleteFunc(s.statuses, func(cs *commitStatus) bool { return cs.repoID == id })
	s.mu.Unlock()
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	if err := os.RemoveAll(rp.dir); err != nil {
		return fmt.Errorf("remove repository directory: %w", err)
	}
	return nil
}

// repoByID returns the repository with the given ID.
func (s *Server) repoByID(id int64) (*repo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rp, ok := s.repos[id]
	if !ok {
		return nil, errRepoNotFound
	}
	return rp, nil
}

// findRepo looks a repository up case-insensitively. project is only compared for Azure DevOps.
func (s *Server) findRepo(p Provider, owner, project, name string) *repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findRepoLocked(p, owner, project, name)
}

func (s *Server) findRepoLocked(p Provider, owner, project, name string) *repo {
	for _, r := range s.repos {
		if r.provider != p || !strings.EqualFold(r.owner, owner) || !strings.EqualFold(r.name, name) {
			continue
		}
		if p == AzureDevOps && !strings.EqualFold(r.project, project) {
			continue
		}
		return r
	}
	return nil
}

// sortedRepos returns every repository ordered by ID.
func (s *Server) sortedRepos() []*repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*repo, 0, len(s.repos))
	for _, r := range s.repos {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// cloneURL returns the clone URL of rp under base.
func cloneURL(base string, rp *repo) string {
	switch rp.provider {
	case AzureDevOps:
		return fmt.Sprintf("%s/%s/%s/_git/%s", base, rp.owner, rp.project, rp.name)
	case BitbucketDataCenter:
		return fmt.Sprintf("%s/scm/%s/%s.git", base, rp.owner, rp.name)
	default:
		return fmt.Sprintf("%s/%s/%s.git", base, rp.owner, rp.name)
	}
}

// repoInfo describes rp, including its branches.
func (s *Server) repoInfo(rp *repo) RepoInfo {
	info := RepoInfo{
		CreatedAt:     rp.createdAt,
		Provider:      rp.provider,
		Owner:         rp.owner,
		Project:       rp.project,
		Name:          rp.name,
		FullName:      rp.fullName(),
		DefaultBranch: rp.defaultBranch,
		CloneURL:      cloneURL(s.publicBaseURL(rp.provider), rp),
		UUID:          rp.uuid,
		ProjectUUID:   rp.projectUUID,
		ID:            rp.id,
	}
	if refs, err := s.listRefs(context.Background(), rp); err == nil {
		for ref, sha := range refs {
			if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				if info.Branches == nil {
					info.Branches = map[string]string{}
				}
				info.Branches[b] = sha
			}
		}
	}
	return info
}

// pullRequestsOf returns the pull requests of a repository (0 = all), oldest first. Callers hold s.mu.
func (s *Server) pullRequestsOfLocked(repoID int64) []*pullRequest {
	var out []*pullRequest
	for _, pr := range s.prs {
		if repoID == 0 || pr.repoID == repoID {
			out = append(out, pr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// prByNumber returns the pull request of rp with the given number. Callers hold s.mu.
func (s *Server) prByNumberLocked(rp *repo, number int) *pullRequest {
	for _, pr := range s.prs {
		if pr.repoID == rp.id && pr.number == number {
			return pr
		}
	}
	return nil
}

// prSnapshot returns a copy of the pull request with the given ID.
func (s *Server) prSnapshot(id int64) *pullRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pr, ok := s.prs[id]; ok {
		return pr.clone()
	}
	return nil
}

// PullRequests returns the pull requests of a repository (0 = all repositories), oldest first.
func (s *Server) PullRequests(repoID int64) []PullRequestInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []PullRequestInfo{}
	for _, pr := range s.pullRequestsOfLocked(repoID) {
		if rp, ok := s.repos[pr.repoID]; ok {
			out = append(out, s.prInfoLocked(rp, pr))
		}
	}
	return out
}

// prInfoLocked converts a pull request to its admin representation. Callers hold s.mu.
func (s *Server) prInfoLocked(rp *repo, pr *pullRequest) PullRequestInfo {
	now := s.now()
	info := PullRequestInfo{
		CreatedAt:         pr.createdAt,
		UpdatedAt:         pr.updatedAt,
		ClosedAt:          pr.closedAt,
		MergedAt:          pr.mergedAt,
		Provider:          rp.provider,
		Repo:              rp.fullName(),
		State:             pr.state,
		Title:             pr.title,
		Body:              pr.body,
		Source:            pr.source,
		Target:            pr.target,
		Author:            pr.author,
		HeadSHA:           pr.headSHA,
		BaseSHA:           pr.baseSHA,
		MergeCommitSHA:    pr.mergeCommitSHA,
		SquashCommitSHA:   pr.squashCommitSHA,
		PreviewMergeSHA:   pr.previewMergeSHA,
		CompletionFailure: pr.completionFailure,
		Labels:            slices.Clone(pr.labels),
		Iterations:        len(pr.iterations),
		ID:                pr.id,
		RepoID:            pr.repoID,
		Number:            pr.number,
		Conflicts:         pr.conflicts,
		MergeabilityKnown: pr.mergeabilityKnown(now),
		CompletionQueued:  pr.completion != nil,
		AsyncMergePending: pr.asyncMerge != nil,
		HiddenFromLists:   pr.hidden(now),
		Squashed:          pr.squashed,
	}
	if info.Labels == nil {
		info.Labels = []string{}
	}
	if pr.completionRequestedAt != nil {
		t := *pr.completionRequestedAt
		info.CompletionRequestedAt = &t
	}
	for _, st := range pr.prStatuses {
		info.Statuses = append(info.Statuses, PullRequestStatusInfo{
			Context: st.context, Genre: st.genre, State: st.state, IterationID: st.iterationID,
		})
	}
	return info
}

// CommitStatuses returns the commit statuses of a repository (0 = all) for sha ("" = all), oldest first.
func (s *Server) CommitStatuses(repoID int64, sha string) []CommitStatusInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []CommitStatusInfo{}
	for _, cs := range s.statuses {
		if repoID != 0 && cs.repoID != repoID {
			continue
		}
		if sha != "" && !strings.EqualFold(cs.sha, sha) {
			continue
		}
		name := ""
		if rp, ok := s.repos[cs.repoID]; ok {
			name = rp.fullName()
		}
		out = append(out, CommitStatusInfo{
			CreatedAt:   cs.createdAt,
			UpdatedAt:   cs.updatedAt,
			Repo:        name,
			SHA:         cs.sha,
			Context:     cs.context,
			State:       cs.state,
			Description: cs.description,
			TargetURL:   cs.targetURL,
			Status:      cs.status,
			Conclusion:  cs.conclusion,
			ID:          cs.id,
			RepoID:      cs.repoID,
		})
	}
	return out
}

// statusesForLocked returns the statuses of rp on sha, oldest first. Callers hold s.mu.
func (s *Server) statusesForLocked(rp *repo, sha string) []*commitStatus {
	var out []*commitStatus
	for _, cs := range s.statuses {
		if cs.repoID == rp.id && strings.EqualFold(cs.sha, sha) {
			out = append(out, cs)
		}
	}
	return out
}

// latestStatusLocked returns the most recently updated status of rp on sha with the given context.
func (s *Server) latestStatusLocked(rp *repo, sha, context string) *commitStatus {
	var latest *commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		if cs.context != context || cs.legacy {
			continue
		}
		if latest == nil || !cs.updatedAt.Before(latest.updatedAt) {
			latest = cs
		}
	}
	return latest
}

// statusSucceeded implements B-SUCC.
func statusSucceeded(state, conclusion string) bool {
	switch strings.ToLower(state) {
	case "success", "successful", "succeeded":
		return true
	case "completed":
		return strings.EqualFold(conclusion, "success")
	default:
		return false
	}
}

// requiredContextsLocked returns the required contexts of pr's target branch.
func (s *Server) requiredContextsLocked(rp *repo, pr *pullRequest) []string {
	return rp.protection[pr.target]
}

// missingRequiredLocked returns the required contexts that have not succeeded on pr's head (B-REQ, B-AZ10,
// B-BBDC8). Callers hold s.mu.
func (s *Server) missingRequiredLocked(rp *repo, pr *pullRequest) []string {
	var missing []string
	for _, ctx := range s.requiredContextsLocked(rp, pr) {
		if !s.requiredSatisfiedLocked(rp, pr, ctx) {
			missing = append(missing, ctx)
		}
	}
	return missing
}

func (s *Server) requiredSatisfiedLocked(rp *repo, pr *pullRequest, ctx string) bool {
	switch rp.provider {
	case AzureDevOps:
		var latest *prStatus
		for i := range pr.prStatuses {
			st := &pr.prStatuses[i]
			if st.context == ctx || st.genre+"/"+st.context == ctx {
				if latest == nil || !st.created.Before(latest.created) {
					latest = st
				}
			}
		}
		if latest == nil || !strings.EqualFold(latest.state, "succeeded") {
			return false
		}
		return latest.iterationID == 0 || latest.iterationID == len(pr.iterations)
	case BitbucketDataCenter:
		var latest *commitStatus
		for _, cs := range s.statusesForLocked(rp, pr.headSHA) {
			if cs.legacy || cs.parent != ctx {
				continue
			}
			if latest == nil || !cs.updatedAt.Before(latest.updatedAt) {
				latest = cs
			}
		}
		return latest != nil && latest.state == "SUCCESSFUL"
	default:
		cs := s.latestStatusLocked(rp, pr.headSHA, ctx)
		return cs != nil && statusSucceeded(cs.state, cs.conclusion)
	}
}

// setProtection stores the required contexts of a branch; an empty list removes the protection.
func (s *Server) setProtection(repoID int64, branch string, contexts []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rp, ok := s.repos[repoID]
	if !ok {
		return errRepoNotFound
	}
	if len(contexts) == 0 {
		delete(rp.protection, branch)
		return nil
	}
	rp.protection[branch] = slices.Clone(contexts)
	return nil
}

// Reset deletes every repository, pull request, status, credential, app, webhook, fault and request record, and
// restores default behavior.
func (s *Server) Reset() error {
	s.mu.Lock()
	repos := make([]*repo, 0, len(s.repos))
	for _, r := range s.repos {
		repos = append(repos, r)
	}
	s.repos = map[int64]*repo{}
	s.prs = map[int64]*pullRequest{}
	s.statuses = nil
	s.tokens = map[Provider]map[string]bool{}
	s.users = map[Provider]map[string]string{}
	s.apps = map[int64]*githubApp{}
	s.instTokens = map[string]*installationToken{}
	s.azureProjectIDs = map[string]string{}
	s.azureNumbers = map[string]int{}
	s.bbTasks = map[string]*bbTask{}
	s.resetBehaviorLocked()
	s.mu.Unlock()

	s.ClearFaults()
	s.clearRequests()
	s.hookMu.Lock()
	s.webhooks = nil
	s.deliveries = nil
	s.hookMu.Unlock()

	var errs []error
	for _, r := range repos {
		r.gitMu.Lock()
		if err := os.RemoveAll(r.dir); err != nil {
			errs = append(errs, err)
		}
		r.gitMu.Unlock()
	}
	return errors.Join(errs...)
}

// prView is a consistent snapshot of a pull request used to render provider JSON.
type prView struct {
	now             time.Time
	rp              *repo
	pr              *pullRequest
	labels          []repoLabel
	missing         []string
	pendingRequired bool
	known           bool
}

// viewLocked snapshots pr for rendering. Callers hold s.mu.
func (s *Server) viewLocked(rp *repo, pr *pullRequest) prView {
	v := prView{now: s.now(), rp: rp, pr: pr.clone()}
	v.known = pr.mergeabilityKnown(v.now)
	if pr.isOpen() {
		v.missing = s.missingRequiredLocked(rp, pr)
		for _, ctx := range v.missing {
			if cs := s.latestStatusLocked(rp, pr.headSHA, ctx); cs != nil {
				switch strings.ToLower(cs.state) {
				case "pending", "running", "created", "in_progress", "queued", "inprogress":
					v.pendingRequired = true
				}
			}
		}
	}
	for _, name := range pr.labels {
		if l := findLabelLocked(rp, name); l != nil {
			v.labels = append(v.labels, *l)
		} else {
			v.labels = append(v.labels, repoLabel{name: name, color: "ededed"})
		}
	}
	return v
}

// view snapshots pr for rendering.
func (s *Server) view(rp *repo, prID int64) (prView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok := s.prs[prID]
	if !ok {
		return prView{}, false
	}
	return s.viewLocked(rp, pr), true
}

// findLabelLocked returns the repository label with the given name (case-insensitive). Callers hold s.mu.
func findLabelLocked(rp *repo, name string) *repoLabel {
	for _, l := range rp.labels {
		if l.name == name {
			return l
		}
	}
	for _, l := range rp.labels {
		if strings.EqualFold(l.name, name) {
			return l
		}
	}
	return nil
}

// ensureLabelLocked returns the label with the given name, creating it with color when missing. Callers hold s.mu.
func (s *Server) ensureLabelLocked(rp *repo, name, color string) *repoLabel {
	if l := findLabelLocked(rp, name); l != nil {
		return l
	}
	l := &repoLabel{id: s.newIDLocked(), name: name, color: color}
	rp.labels = append(rp.labels, l)
	return l
}

// listVisibleLocked returns the PRs of rp visible to list endpoints, oldest first. Callers hold s.mu.
func (s *Server) listVisibleLocked(rp *repo) []*pullRequest {
	now := s.now()
	var out []*pullRequest
	for _, pr := range s.pullRequestsOfLocked(rp.id) {
		if !pr.hidden(now) {
			out = append(out, pr)
		}
	}
	return out
}

// addStatusLocked appends a commit status. Callers hold s.mu.
func (s *Server) addStatusLocked(cs *commitStatus) *commitStatus {
	now := s.now()
	cs.id = s.newIDLocked()
	cs.createdAt = now
	cs.updatedAt = now
	s.statuses = append(s.statuses, cs)
	return cs
}

// statusByIDLocked returns the status with the given ID in rp. Callers hold s.mu.
func (s *Server) statusByIDLocked(rp *repo, id int64) *commitStatus {
	for _, cs := range s.statuses {
		if cs.repoID == rp.id && cs.id == id {
			return cs
		}
	}
	return nil
}

// prByIDOrNumber finds the PR of rp with the given number and returns its ID.
func (s *Server) prIDByNumber(rp *repo, number int) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pr := s.prByNumberLocked(rp, number); pr != nil {
		return pr.id, true
	}
	return 0, false
}
