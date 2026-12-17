package scmserver

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// repo is a hosted repository: a bare git repository on disk plus metadata.
type repo struct {
	createdAt     time.Time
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
	gitMu         sync.Mutex
	id            int64
	nextNumber    int
}

// fullName returns owner/name, or org/project/name for Azure DevOps.
func (r *repo) fullName() string {
	if r.provider == AzureDevOps {
		return r.owner + "/" + r.project + "/" + r.name
	}
	return r.owner + "/" + r.name
}

// repoLabel is a repository label (GitHub, GitLab, Gitea, Forgejo).
type repoLabel struct {
	createdAt   time.Time
	name        string
	color       string
	description string
	id          int64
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
	createdAt   time.Time
	updatedAt   time.Time
	context     string
	genre       string
	state       string
	description string
	targetURL   string
	author      string
	id          int
	iterationID int
}

// completion is a queued Azure DevOps completion.
type completion struct {
	due          time.Time
	options      obj
	author       string
	message      string
	expectedHead string
	squash       bool
}

// asyncMerge is a pending Bitbucket Cloud merge task.
type asyncMerge struct {
	due     time.Time
	taskID  string
	author  string
	message string
	squash  bool
}

// bbTask is the outcome of a Bitbucket Cloud merge task.
type bbTask struct {
	err   string
	prID  int64
	done  bool
	found bool
}

// pullRequest is the server state of a pull request / merge request.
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
	repo                  *repo
	state                 string
	title                 string
	body                  string
	source                string
	target                string
	author                string
	headSHA               string
	baseSHA               string
	previewMergeSHA       string
	mergeCommitSHA        string
	squashCommitSHA       string
	completionFailure     string
	labels                []string
	iterations            []iteration
	statuses              []*prStatus
	id                    int64
	number                int
	version               int
	conflicts             bool
	mergeScheduled        bool
	squashed              bool
	closeSourceBranch     bool
}

const (
	stateOpen   = "open"
	stateClosed = "closed"
	stateMerged = "merged"
)

// mergeabilityKnown reports whether mergeability has been computed at now.
func (pr *pullRequest) mergeabilityKnown(now time.Time) bool {
	return pr.mergeScheduled && !now.Before(pr.mergeableAt)
}

// hidden reports whether the PR is hidden from list endpoints at now.
func (pr *pullRequest) hidden(now time.Time) bool {
	return now.Before(pr.hiddenUntil)
}

// commitStatus is a commit status, build status or check run.
type commitStatus struct {
	createdAt   time.Time
	updatedAt   time.Time
	startedAt   *time.Time
	completedAt *time.Time
	output      any
	testResults any
	sha         string
	context     string
	genre       string
	state       string
	description string
	targetURL   string
	status      string
	conclusion  string
	externalID  string
	name        string
	ref         string
	parent      string
	buildNumber string
	author      string
	duration    int64
	id          int64
	repoID      int64
	checkRun    bool
	legacy      bool
}

// newID returns the next global ID. Callers hold s.mu.
func (s *Server) newID() int64 {
	s.nextID++
	return s.nextID
}

// repoByID returns a repository by ID.
func (s *Server) repoByID(id int64) *repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repos[id]
}

// findRepo looks up a repository of p by owner, project and name (case-insensitive). Callers hold s.mu.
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

// findRepo looks up a repository of p (case-insensitive).
func (s *Server) findRepo(p Provider, owner, project, name string) *repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findRepoLocked(p, owner, project, name)
}

// reposSorted returns every repository ordered by ID. Callers hold s.mu.
func (s *Server) reposSortedLocked() []*repo {
	out := make([]*repo, 0, len(s.repos))
	for _, r := range s.repos {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// repoPRsLocked returns the PRs of a repository ordered by creation (oldest first). Callers hold s.mu.
func (s *Server) repoPRsLocked(r *repo) []*pullRequest {
	var out []*pullRequest
	for _, pr := range s.prs {
		if pr.repo == r {
			out = append(out, pr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// prByNumberLocked returns the PR with the given number in a repository. Callers hold s.mu.
func (s *Server) prByNumberLocked(r *repo, number int) *pullRequest {
	for _, pr := range s.prs {
		if pr.repo == r && pr.number == number {
			return pr
		}
	}
	return nil
}

// openPRForLocked returns the open PR for source -> target in r. Callers hold s.mu.
func (s *Server) openPRForLocked(r *repo, source, target string) *pullRequest {
	for _, pr := range s.repoPRsLocked(r) {
		if pr.state == stateOpen && pr.source == source && pr.target == target {
			return pr
		}
	}
	return nil
}

// repoLabelByName returns the first repository label with name. Callers hold s.mu.
func (r *repo) labelByName(name string) *repoLabel {
	for _, l := range r.labels {
		if l.name == name {
			return l
		}
	}
	return nil
}

// labelByID returns the repository label with id. Callers hold s.mu.
func (r *repo) labelByID(id int64) *repoLabel {
	for _, l := range r.labels {
		if l.id == id {
			return l
		}
	}
	return nil
}

// statusesLocked returns the commit statuses of a repository at sha ("" = all), oldest first. Callers hold s.mu.
func (s *Server) statusesLocked(repoID int64, sha string) []*commitStatus {
	var out []*commitStatus
	for _, cs := range s.statuses {
		if repoID != 0 && cs.repoID != repoID {
			continue
		}
		if sha != "" && !strings.EqualFold(cs.sha, sha) {
			continue
		}
		out = append(out, cs)
	}
	return out
}

// latestStatusLocked returns the latest status with ctx at sha in repoID, considering only statuses accepted by keep.
func (s *Server) latestStatusLocked(repoID int64, sha, ctx string, keep func(*commitStatus) bool) *commitStatus {
	var latest *commitStatus
	for _, cs := range s.statusesLocked(repoID, sha) {
		if cs.context != ctx || (keep != nil && !keep(cs)) {
			continue
		}
		if latest == nil || !cs.updatedAt.Before(latest.updatedAt) {
			latest = cs
		}
	}
	return latest
}

// statusSucceeded reports whether a status counts as successful (B-SUCC).
func statusSucceeded(state, conclusion string) bool {
	switch strings.ToLower(state) {
	case "success", "successful", "succeeded":
		return true
	case "completed":
		return strings.EqualFold(conclusion, "success")
	}
	return false
}

// repoInfoLocked converts a repo to RepoInfo. Callers hold s.mu.
func (s *Server) repoInfo(r *repo, branches map[string]string) RepoInfo {
	return RepoInfo{
		CreatedAt:     r.createdAt,
		Branches:      branches,
		Provider:      r.provider,
		Owner:         r.owner,
		Project:       r.project,
		Name:          r.name,
		FullName:      r.fullName(),
		DefaultBranch: r.defaultBranch,
		CloneURL:      s.cloneURL(r, s.baseURL(r.provider)),
		UUID:          r.uuid,
		ProjectUUID:   r.projectUUID,
		ID:            r.id,
	}
}

// cloneURL returns the HTTPS clone URL of r under base.
func (s *Server) cloneURL(r *repo, base string) string {
	switch r.provider {
	case AzureDevOps:
		return base + "/" + r.owner + "/" + r.project + "/_git/" + r.name
	case BitbucketDataCenter:
		return base + "/scm/" + r.owner + "/" + r.name + ".git"
	default:
		return base + "/" + r.owner + "/" + r.name + ".git"
	}
}

// prInfoLocked converts a PR to PullRequestInfo. Callers hold s.mu.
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
	for _, st := range pr.statuses {
		info.Statuses = append(info.Statuses, PullRequestStatusInfo{
			Context: st.context, Genre: st.genre, State: st.state, IterationID: st.iterationID,
		})
	}
	return info
}

// statusInfoLocked converts a commit status to CommitStatusInfo. Callers hold s.mu.
func (s *Server) statusInfoLocked(cs *commitStatus) CommitStatusInfo {
	name := ""
	if r := s.repos[cs.repoID]; r != nil {
		name = r.fullName()
	}
	return CommitStatusInfo{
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
	}
}

func copyTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

func timePtr(t time.Time) *time.Time { return &t }

// duplicatePRError reports an open PR for the same source and target.
type duplicatePRError struct{ existing *pullRequest }

func (e *duplicatePRError) Error() string { return "a pull request already exists for these branches" }

// createPR stores a new open PR, refreshes it and emits the opened webhook (B-PR1). Callers must have checked that
// both branches exist.
func (s *Server) createPR(r *repo, author, title, body, source, target string, labels []string) (*pullRequest, error) {
	now := s.now()
	s.mu.Lock()
	if existing := s.openPRForLocked(r, source, target); existing != nil {
		s.mu.Unlock()
		return nil, &duplicatePRError{existing: existing}
	}
	var number int
	if r.provider == AzureDevOps {
		key := strings.ToLower(r.owner)
		s.azureNums[key]++
		number = s.azureNums[key]
	} else {
		r.nextNumber++
		number = r.nextNumber
	}
	pr := &pullRequest{
		createdAt:   now,
		updatedAt:   now,
		hiddenUntil: now.Add(s.behaviorLocked(r.provider).ListLag.Duration),
		repo:        r,
		state:       stateOpen,
		title:       title,
		body:        body,
		source:      source,
		target:      target,
		author:      author,
		labels:      append([]string{}, labels...),
		id:          s.newID(),
		number:      number,
	}
	s.prs[pr.id] = pr
	s.mu.Unlock()
	s.refresh(pr)
	s.emitPREvent(pr, "opened", author)
	return pr, nil
}

// listablePRsLocked returns the PRs of r visible to list endpoints, oldest first. Callers hold s.mu.
func (s *Server) listablePRsLocked(r *repo) []*pullRequest {
	now := s.now()
	var out []*pullRequest
	for _, pr := range s.repoPRsLocked(r) {
		if !pr.hidden(now) {
			out = append(out, pr)
		}
	}
	return out
}

// addStatusLocked stores a new commit status with the next global ID. Callers hold s.mu.
func (s *Server) addStatusLocked(cs *commitStatus) {
	now := s.now()
	cs.id = s.newID()
	if cs.createdAt.IsZero() {
		cs.createdAt = now
	}
	cs.updatedAt = now
	s.statuses = append(s.statuses, cs)
}

// statusByIDLocked returns a commit status of repoID by ID. Callers hold s.mu.
func (s *Server) statusByIDLocked(repoID, id int64) *commitStatus {
	for _, cs := range s.statuses {
		if cs.id == id && cs.repoID == repoID {
			return cs
		}
	}
	return nil
}

// retarget changes an open PR's target branch and refreshes it.
func (s *Server) retarget(pr *pullRequest, target string) {
	s.mu.Lock()
	changed := pr.target != target
	pr.target = target
	if changed {
		pr.updatedAt = s.now()
	}
	s.mu.Unlock()
	if changed {
		s.refresh(pr)
	}
}

// reverse returns a reversed copy of items.
func reverse[T any](items []T) []T {
	out := make([]T, len(items))
	for i, it := range items {
		out[len(items)-1-i] = it
	}
	return out
}
