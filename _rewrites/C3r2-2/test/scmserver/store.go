package scmserver

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// errNotFound is wrapped by every "unknown entity" error of the store.
var errNotFound = errors.New("not found")

// resetStateLocked (re)initializes all in-memory state. Caller holds s.mu (or has exclusive access).
func (s *Server) resetStateLocked() {
	s.nextID = 1000
	s.repos = map[int64]*repo{}
	s.prs = map[int64]*pullRequest{}
	s.statuses = nil
	s.tokens = map[Provider]map[string]bool{}
	s.passwords = map[Provider]map[string]string{}
	s.githubApps = map[int64]*githubApp{}
	s.installTokens = map[string]*installationToken{}
	s.behavior = map[Provider]Behavior{}
	for _, p := range AllProviders {
		s.behavior[p] = DefaultBehavior(p)
	}
	s.rateWindows = map[Provider]map[string]*rateWindow{}
	s.faults = nil
	s.requests = nil
	s.webhooks = nil
	s.deliveries = nil
	s.azureNumbers = map[string]int{}
	s.azureLabelIDs = map[string]int64{}
	s.projectUUIDs = map[string]string{}
	s.mergeTasks = map[string]*mergeTask{}
}

// nextIDLocked allocates the next global ID. Caller holds s.mu.
func (s *Server) nextIDLocked() int64 {
	s.nextID++
	return s.nextID
}

// absPath returns an absolute, cleaned path.
func absPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", p, err)
	}
	return abs, nil
}

// repoByIDLocked returns the live repository with id. Caller holds s.mu.
func (s *Server) repoByIDLocked(id int64) (*repo, error) {
	r, ok := s.repos[id]
	if !ok || r.deleted {
		return nil, fmt.Errorf("repository %d: %w", id, errNotFound)
	}
	return r, nil
}

// repoByID returns the live repository with id.
func (s *Server) repoByID(id int64) (*repo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repoByIDLocked(id)
}

// findRepoLocked looks a repository up by provider, owner, project and name, case-insensitively. Caller holds s.mu.
func (s *Server) findRepoLocked(p Provider, owner, project, name string) *repo {
	for _, r := range s.sortedReposLocked() {
		if r.provider != p {
			continue
		}
		if strings.EqualFold(r.owner, owner) && strings.EqualFold(r.project, project) && strings.EqualFold(r.name, name) {
			return r
		}
	}
	return nil
}

// sortedReposLocked returns live repositories ordered by ID. Caller holds s.mu.
func (s *Server) sortedReposLocked() []*repo {
	out := make([]*repo, 0, len(s.repos))
	for _, r := range s.repos {
		if !r.deleted {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b *repo) int { return compareInt64(a.id, b.id) })
	return out
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// prsOfRepoLocked returns the pull requests of a repository, oldest first. Caller holds s.mu.
func (s *Server) prsOfRepoLocked(repoID int64) []*pullRequest {
	var out []*pullRequest
	for _, pr := range s.prs {
		if pr.repoID == repoID {
			out = append(out, pr)
		}
	}
	slices.SortFunc(out, func(a, b *pullRequest) int { return compareInt64(a.id, b.id) })
	return out
}

// prByNumberLocked returns a repository's pull request by number. Caller holds s.mu.
func (s *Server) prByNumberLocked(repoID int64, number int) *pullRequest {
	for _, pr := range s.prs {
		if pr.repoID == repoID && pr.number == number {
			return pr
		}
	}
	return nil
}

// openPRForLocked returns the open pull request for (source, target) of a repository. Caller holds s.mu.
func (s *Server) openPRForLocked(repoID int64, source, target string) *pullRequest {
	for _, pr := range s.prsOfRepoLocked(repoID) {
		if pr.state == stateOpen && pr.source == source && pr.target == target {
			return pr
		}
	}
	return nil
}

// hiddenLocked reports whether pr is hidden from list endpoints. Caller holds s.mu.
func (s *Server) hiddenLocked(pr *pullRequest) bool {
	return !pr.hiddenUntil.IsZero() && s.now().Before(pr.hiddenUntil)
}

// mergeabilityKnownLocked reports whether pr's mergeability is known. Caller holds s.mu.
func (s *Server) mergeabilityKnownLocked(pr *pullRequest) bool {
	return pr.mergeScheduled && !s.now().Before(pr.mergeableAt)
}

// newPRLocked allocates a pull request of r. Caller holds s.mu.
func (s *Server) newPRLocked(r *repo, title, body, source, target, author string, labels []string) *pullRequest {
	now := s.now()
	var number int
	if r.provider == AzureDevOps {
		org := strings.ToLower(r.owner)
		s.azureNumbers[org]++
		number = s.azureNumbers[org]
	} else {
		r.nextPRNumber++
		number = r.nextPRNumber
	}
	if labels == nil {
		labels = []string{}
	}
	pr := &pullRequest{
		id:          s.nextIDLocked(),
		repoID:      r.id,
		number:      number,
		title:       title,
		body:        body,
		source:      source,
		target:      target,
		author:      author,
		state:       stateOpen,
		labels:      labels,
		createdAt:   now,
		updatedAt:   now,
		hiddenUntil: now.Add(s.behavior[r.provider].ListLag.Duration),
		version:     0,
	}
	s.prs[pr.id] = pr
	return pr
}

// latestStatusLocked returns the latest status with context on sha in a repository (of the given kinds; none =
// any). Caller holds s.mu.
func (s *Server) latestStatusLocked(repoID int64, sha, context string, kinds ...string) *commitStatus {
	var best *commitStatus
	for _, cs := range s.statuses {
		if cs.repoID != repoID || !strings.EqualFold(cs.sha, sha) || cs.context != context {
			continue
		}
		if len(kinds) > 0 && !slices.Contains(kinds, cs.kind) {
			continue
		}
		if best == nil || cs.updatedAt.After(best.updatedAt) || (cs.updatedAt.Equal(best.updatedAt) && cs.id > best.id) {
			best = cs
		}
	}
	return best
}

// statusSucceeded implements B-SUCC.
func statusSucceeded(cs *commitStatus) bool {
	if cs == nil {
		return false
	}
	switch strings.ToLower(cs.state) {
	case "success", "successful", "succeeded":
		return true
	case "completed":
		return strings.EqualFold(cs.conclusion, "success")
	default:
		return false
	}
}

// missingRequiredLocked returns the required contexts not satisfied for pr (B-REQ, B-AZ10, B-BBDC8). Caller holds
// s.mu.
func (s *Server) missingRequiredLocked(r *repo, pr *pullRequest) []string {
	required := r.protection[pr.target]
	var missing []string
	for _, ctx := range required {
		var ok bool
		switch r.provider {
		case AzureDevOps:
			ok = azurePolicySatisfied(pr, ctx)
		case BitbucketDataCenter:
			ok = s.bbdcRequiredBuildSatisfiedLocked(r, pr.headSHA, ctx)
		default:
			ok = statusSucceeded(s.latestStatusLocked(r.id, pr.headSHA, ctx))
		}
		if !ok {
			missing = append(missing, ctx)
		}
	}
	return missing
}

// azurePolicySatisfied implements B-AZ10.
func azurePolicySatisfied(pr *pullRequest, ctx string) bool {
	var latest *prStatus
	for i := range pr.prStatuses {
		st := &pr.prStatuses[i]
		if st.name == ctx || (st.genre != "" && st.genre+"/"+st.name == ctx) {
			if latest == nil || !st.created.Before(latest.created) {
				latest = st
			}
		}
	}
	if latest == nil || !strings.EqualFold(latest.state, "succeeded") {
		return false
	}
	return latest.iterationID == 0 || latest.iterationID == len(pr.iterations)
}

// bbdcRequiredBuildSatisfiedLocked implements B-BBDC8. Caller holds s.mu.
func (s *Server) bbdcRequiredBuildSatisfiedLocked(r *repo, sha, key string) bool {
	var latest *commitStatus
	for _, cs := range s.statuses {
		if cs.repoID != r.id || cs.kind != statusKindBuild || !strings.EqualFold(cs.sha, sha) || cs.parent != key {
			continue
		}
		if latest == nil || cs.updatedAt.After(latest.updatedAt) || (cs.updatedAt.Equal(latest.updatedAt) && cs.id > latest.id) {
			latest = cs
		}
	}
	return latest != nil && latest.state == "SUCCESSFUL"
}

// prInfoLocked converts pr to its admin representation. Caller holds s.mu.
func (s *Server) prInfoLocked(pr *pullRequest) PullRequestInfo {
	r := s.repos[pr.repoID]
	info := PullRequestInfo{
		CreatedAt:         pr.createdAt,
		UpdatedAt:         pr.updatedAt,
		ClosedAt:          copyTime(pr.closedAt),
		MergedAt:          copyTime(pr.mergedAt),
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
		Labels:            append([]string{}, pr.labels...),
		Iterations:        len(pr.iterations),
		ID:                pr.id,
		RepoID:            pr.repoID,
		Number:            pr.number,
		Conflicts:         pr.conflicts,
		MergeabilityKnown: s.mergeabilityKnownLocked(pr),
		CompletionQueued:  pr.completion != nil,
		AsyncMergePending: pr.asyncMerge != nil,
		HiddenFromLists:   s.hiddenLocked(pr),
		Squashed:          pr.squashed,
	}
	if pr.completionRequestedAt != nil {
		info.CompletionRequestedAt = copyTime(pr.completionRequestedAt)
	}
	if r != nil {
		info.Provider = r.provider
		info.Repo = r.fullName()
	}
	for _, st := range pr.prStatuses {
		info.Statuses = append(info.Statuses, PullRequestStatusInfo{
			Context:     st.name,
			Genre:       st.genre,
			State:       st.state,
			IterationID: st.iterationID,
		})
	}
	return info
}

func copyTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

// statusInfoLocked converts a commit status to its admin representation. Caller holds s.mu.
func (s *Server) statusInfoLocked(cs *commitStatus) CommitStatusInfo {
	info := CommitStatusInfo{
		CreatedAt:   cs.createdAt,
		UpdatedAt:   cs.updatedAt,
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
	if r := s.repos[cs.repoID]; r != nil {
		info.Repo = r.fullName()
	}
	return info
}

// PullRequests returns the pull requests of a repository (0 = all repositories), oldest first.
func (s *Server) PullRequests(repoID int64) []PullRequestInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	var prs []*pullRequest
	for _, pr := range s.prs {
		if repoID == 0 || pr.repoID == repoID {
			prs = append(prs, pr)
		}
	}
	slices.SortFunc(prs, func(a, b *pullRequest) int { return compareInt64(a.id, b.id) })
	out := make([]PullRequestInfo, 0, len(prs))
	for _, pr := range prs {
		out = append(out, s.prInfoLocked(pr))
	}
	return out
}

// CommitStatuses returns the commit statuses of a repository (0 = all) on sha ("" = all).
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
		out = append(out, s.statusInfoLocked(cs))
	}
	return out
}

// repoSnapshot is an immutable copy of a repository's metadata, safe to use without the store mutex.
type repoSnapshot struct {
	createdAt     time.Time
	provider      Provider
	owner         string
	project       string
	name          string
	fullName      string
	defaultBranch string
	uuid          string
	projectUUID   string
	dir           string
	id            int64
	parentID      int64
	archived      bool
}

// snapshotLocked copies r's metadata. Caller holds s.mu.
func snapshotLocked(r *repo) repoSnapshot {
	snap := repoSnapshot{
		createdAt:     r.createdAt,
		provider:      r.provider,
		owner:         r.owner,
		project:       r.project,
		name:          r.name,
		fullName:      r.fullName(),
		defaultBranch: r.defaultBranch,
		uuid:          r.uuid,
		projectUUID:   r.projectUUID,
		dir:           r.dir,
		id:            r.id,
		archived:      r.archived,
	}
	if r.parent != nil {
		snap.parentID = r.parent.id
	}
	return snap
}

// clonePR copies a pull request for use outside the store mutex.
func clonePR(pr *pullRequest) pullRequest {
	c := *pr
	c.labels = append([]string{}, pr.labels...)
	c.iterations = append([]iteration(nil), pr.iterations...)
	c.prStatuses = append([]prStatus(nil), pr.prStatuses...)
	c.closedAt = copyTime(pr.closedAt)
	c.mergedAt = copyTime(pr.mergedAt)
	c.completionRequestedAt = copyTime(pr.completionRequestedAt)
	return c
}
