package scmserver

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Bitbucket Data Center exception names.
const (
	bbdcExNoSuchRepo   = "com.atlassian.bitbucket.repository.NoSuchRepositoryException"
	bbdcExNoSuchPR     = "com.atlassian.bitbucket.pull.NoSuchPullRequestException"
	bbdcExNoSuchBranch = "com.atlassian.bitbucket.repository.NoSuchBranchException"
	bbdcExNoSuchCommit = "com.atlassian.bitbucket.commit.NoSuchCommitException"
	bbdcExInvalidTgt   = "com.atlassian.bitbucket.pull.InvalidPullRequestTargetException"
	bbdcExDuplicate    = "com.atlassian.bitbucket.pull.DuplicatePullRequestException"
	bbdcExEmpty        = "com.atlassian.bitbucket.pull.EmptyPullRequestException"
	bbdcExOutOfDate    = "com.atlassian.bitbucket.pull.PullRequestOutOfDateException"
	bbdcExIllegalState = "com.atlassian.bitbucket.pull.IllegalPullRequestStateException"
	bbdcExVetoed       = "com.atlassian.bitbucket.pull.PullRequestMergeVetoedException"
	bbdcExValidation   = "com.atlassian.bitbucket.validation.ArgumentValidationException"
	bbdcExStrategy     = "com.atlassian.bitbucket.scm.pull.MergeStrategyNotEnabledException"
	bbdcExAutoMerge    = "com.atlassian.bitbucket.AuthorisationException"
	bbdcArchivedMsg    = "The target repository is archived."
)

// bbdcRoutes registers the Bitbucket Data Center REST API (B-BBDC).
func (s *Server) bbdcRoutes(rt *router) {
	for _, ver := range []string{"1.0", "latest"} {
		p := "/rest/api/" + ver + "/projects/{project}/repos/{slug}"
		rt.handle(http.MethodGet, p, authToken, s.bbdcGetRepo)
		rt.handle(http.MethodGet, p+"/pull-requests", authToken, s.bbdcListPRs)
		rt.handle(http.MethodPost, p+"/pull-requests", authToken, s.bbdcCreatePR)
		rt.handle(http.MethodGet, p+"/pull-requests/{id}", authToken, s.bbdcGetPR)
		rt.handle(http.MethodPut, p+"/pull-requests/{id}", authToken, s.bbdcUpdatePR)
		rt.handle(http.MethodPost, p+"/pull-requests/{id}/decline", authToken, s.bbdcDeclinePR)
		rt.handle(http.MethodPost, p+"/pull-requests/{id}/reopen", authToken, s.bbdcReopenPR)
		rt.handle(http.MethodGet, p+"/pull-requests/{id}/merge", authToken, s.bbdcCanMerge)
		rt.handle(http.MethodPost, p+"/pull-requests/{id}/merge", authToken, s.bbdcMergePR)
		rt.handle(http.MethodGet, p+"/pull-requests/{id}/activities", authToken, s.bbdcActivities)
		rt.handle(http.MethodPost, p+"/commits/{commit}/builds", authToken, s.bbdcCreateBuild)
		rt.handle(http.MethodGet, p+"/commits/{commit}/builds", authToken, s.bbdcListBuilds)
		rt.handle(http.MethodPost, "/rest/build-status/"+ver+"/commits/{commit}", authToken, s.bbdcCreateLegacyBuild)
		rt.handle(http.MethodGet, "/rest/build-status/"+ver+"/commits/{commit}", authToken, s.bbdcListLegacyBuilds)
	}
}

func bbdcError(w http.ResponseWriter, status int, msg, exception string, extra map[string]any) {
	e := map[string]any{}
	if exception != "" {
		e["exceptionName"] = exception
	}
	for k, v := range extra {
		e[k] = v
	}
	writeProviderErrorExtra(w, BitbucketDataCenter, status, msg, e)
}

func bbdcRepoJSON(r *repo, base string) map[string]any {
	return map[string]any{
		"id":       r.id,
		"slug":     r.name,
		"name":     r.name,
		"scmId":    "git",
		"state":    "AVAILABLE",
		"public":   false,
		"forkable": true,
		"archived": r.archived,
		"project":  map[string]any{"key": r.owner, "id": stableUserID("project:" + r.owner), "name": r.owner, "type": "NORMAL"},
		"links": map[string]any{
			"clone": []any{map[string]any{"href": cloneURL(r, base), "name": "http"}},
			"self":  []any{map[string]any{"href": base + "/projects/" + r.owner + "/repos/" + r.name + "/browse"}},
		},
	}
}

func bbdcUserJSON(name string) map[string]any {
	return map[string]any{
		"name":         name,
		"slug":         name,
		"displayName":  name,
		"emailAddress": name + "@users.noreply." + string(BitbucketDataCenter) + ".test",
		"id":           stableUserID("user:" + name),
		"type":         "NORMAL",
		"active":       true,
	}
}

func bbdcStateName(pr *pullRequest) string {
	switch pr.state {
	case stateClosed:
		return "DECLINED"
	case stateMerged:
		return "MERGED"
	default:
		return "OPEN"
	}
}

// bbdcPRJSONLocked renders a Bitbucket Data Center pull request (B-BBDC4). Caller holds s.mu.
func (s *Server) bbdcPRJSONLocked(r *repo, pr *pullRequest, base string) map[string]any {
	repoJSON := bbdcRepoJSON(r, base)
	ref := func(branch, sha string) map[string]any {
		return map[string]any{
			"id":           "refs/heads/" + branch,
			"displayId":    branch,
			"latestCommit": sha,
			"type":         "BRANCH",
			"repository":   repoJSON,
		}
	}
	props := map[string]any{}
	if pr.state == stateOpen {
		outcome := "CLEAN"
		switch {
		case !s.mergeabilityKnownLocked(pr):
			outcome = "UNKNOWN"
		case pr.conflicts:
			outcome = "CONFLICTED"
		default:
		}
		props["mergeResult"] = map[string]any{"outcome": outcome, "current": true}
	}
	if pr.state == stateMerged && !pr.squashed && pr.mergeCommitSHA != "" {
		props["mergeCommit"] = map[string]any{"id": pr.mergeCommitSHA, "displayId": shortSHA(pr.mergeCommitSHA, 11)}
	}
	out := map[string]any{
		"id":           pr.number,
		"version":      pr.version,
		"title":        pr.title,
		"state":        bbdcStateName(pr),
		"open":         pr.state == stateOpen,
		"closed":       pr.state != stateOpen,
		"createdDate":  ts(BitbucketDataCenter, pr.createdAt),
		"updatedDate":  ts(BitbucketDataCenter, pr.updatedAt),
		"author":       map[string]any{"user": bbdcUserJSON(pr.author), "role": "AUTHOR", "approved": false, "status": "UNAPPROVED"},
		"fromRef":      ref(pr.source, pr.headSHA),
		"toRef":        ref(pr.target, pr.baseSHA),
		"locked":       false,
		"reviewers":    []any{},
		"participants": []any{},
		"properties":   props,
		"links": map[string]any{
			"self": []any{map[string]any{"href": base + "/projects/" + r.owner + "/repos/" + r.name + "/pull-requests/" + strconv.Itoa(pr.number)}},
		},
	}
	if pr.body != "" {
		out["description"] = pr.body
	}
	if pr.closedAt != nil {
		out["closedDate"] = ts(BitbucketDataCenter, *pr.closedAt)
	}
	return out
}

func (s *Server) bbdcRepo(w http.ResponseWriter, rc *routeCtx) (*repo, bool) {
	s.mu.Lock()
	rp := s.findRepoLocked(BitbucketDataCenter, rc.param("project"), "", rc.param("slug"))
	s.mu.Unlock()
	if rp == nil {
		bbdcError(w, http.StatusNotFound, fmt.Sprintf("Repository %s/%s does not exist.", rc.param("project"), rc.param("slug")), bbdcExNoSuchRepo, nil)
		return nil, false
	}
	return rp, true
}

func (s *Server) bbdcPR(w http.ResponseWriter, rp *repo, rc *routeCtx) (int64, bool) {
	n, err := strconv.Atoi(rc.param("id"))
	if err == nil {
		s.mu.Lock()
		pr := s.prByNumberLocked(rp.id, n)
		s.mu.Unlock()
		if pr != nil {
			return pr.id, true
		}
	}
	bbdcError(w, http.StatusNotFound, fmt.Sprintf("Pull request %s does not exist in %s.", rc.param("id"), rp.fullName()), bbdcExNoSuchPR, nil)
	return 0, false
}

func (s *Server) bbdcWritePR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		bbdcError(w, http.StatusNotFound, "Pull request does not exist.", bbdcExNoSuchPR, nil)
		return
	}
	out := s.bbdcPRJSONLocked(rp, pr, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// bbdcPage writes a Bitbucket Data Center page envelope.
func bbdcPage(w http.ResponseWriter, r *http.Request, items []any, defaultLimit, maxLimit int) {
	q := r.URL.Query()
	start, _ := strconv.Atoi(q.Get("start"))
	if start < 0 {
		start = 0
	}
	limit := defaultLimit
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if start > len(items) {
		start = len(items)
	}
	end := start + limit
	if end > len(items) {
		end = len(items)
	}
	values := append([]any{}, items[start:end]...)
	out := map[string]any{
		"size":       len(values),
		"limit":      limit,
		"start":      start,
		"isLastPage": end >= len(items),
		"values":     values,
	}
	if end < len(items) {
		out["nextPageStart"] = end
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) bbdcGetRepo(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	out := bbdcRepoJSON(rp, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) bbdcListPRs(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	q := r.URL.Query()
	state := strings.ToUpper(q.Get("state"))
	if state == "" {
		state = "OPEN"
	}
	direction := strings.ToUpper(q.Get("direction"))
	if direction == "" {
		direction = "INCOMING"
	}
	at := q.Get("at")
	if at != "" && !strings.HasPrefix(at, "refs/") {
		at = "refs/heads/" + at
	}
	s.mu.Lock()
	var list []*pullRequest
	for _, pr := range s.prsOfRepoLocked(rp.id) {
		if s.hiddenLocked(pr) {
			continue
		}
		if state != "ALL" && bbdcStateName(pr) != state {
			continue
		}
		if at != "" {
			branch := pr.target
			if direction == "OUTGOING" {
				branch = pr.source
			}
			if "refs/heads/"+branch != at {
				continue
			}
		}
		list = append(list, pr)
	}
	if !strings.EqualFold(q.Get("order"), "OLDEST") {
		slices.Reverse(list)
	}
	base := baseURLFromRequest(r)
	items := make([]any, 0, len(list))
	for _, pr := range list {
		items = append(items, s.bbdcPRJSONLocked(rp, pr, base))
	}
	s.mu.Unlock()
	bbdcPage(w, r, items, 25, 1000)
}

type bbdcRefBody struct {
	ID string `json:"id"`
}

func branchFromRefID(id string) string { return strings.TrimPrefix(id, "refs/heads/") }

func (s *Server) bbdcCreatePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	var body struct {
		Title       string      `json:"title"`
		Description string      `json:"description"`
		FromRef     bbdcRefBody `json:"fromRef"`
		ToRef       bbdcRefBody `json:"toRef"`
	}
	if !decodeJSONBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	if strings.TrimSpace(body.Title) == "" {
		bbdcError(w, http.StatusBadRequest, "A title is required when creating a pull request.", bbdcExValidation, nil)
		return
	}
	source, target := branchFromRefID(body.FromRef.ID), branchFromRefID(body.ToRef.ID)
	headSHA, okSrc := s.branchSHA(rp.dir, source)
	if source == "" || !okSrc {
		bbdcError(w, http.StatusNotFound, fmt.Sprintf("Repository %s does not contain a branch named %q.", rp.fullName(), body.FromRef.ID), bbdcExNoSuchBranch, nil)
		return
	}
	baseSHA, okTgt := s.branchSHA(rp.dir, target)
	if target == "" || !okTgt {
		bbdcError(w, http.StatusNotFound, fmt.Sprintf("Repository %s does not contain a branch named %q.", rp.fullName(), body.ToRef.ID), bbdcExNoSuchBranch, nil)
		return
	}
	if source == target {
		bbdcError(w, http.StatusConflict, "You cannot create a pull request where the source and target branch are the same.", bbdcExInvalidTgt, nil)
		return
	}
	s.mu.Lock()
	dup := s.openPRForLocked(rp.id, source, target)
	var dupJSON map[string]any
	if dup != nil && !rp.archived {
		dupJSON = s.bbdcPRJSONLocked(rp, dup, baseURLFromRequest(r))
	}
	s.mu.Unlock()
	if dupJSON != nil {
		bbdcError(w, http.StatusConflict, "Only one pull request may be open for a given source and target branch",
			bbdcExDuplicate, map[string]any{"existingPullRequest": dupJSON})
		return
	}
	if dup == nil && s.isAncestor(rp.dir, headSHA, baseSHA) {
		bbdcError(w, http.StatusConflict, fmt.Sprintf("Pull request cannot be created because the source branch %s has no changes that are not already on the target branch %s.", source, target), bbdcExEmpty, nil)
		return
	}
	errArchived := errors.New(bbdcArchivedMsg)
	created, existing, err := s.createPR(rp, body.Title, body.Description, source, target, rc.pr.name, nil, func() error {
		if rp.archived {
			return errArchived
		}
		return nil
	})
	if errors.Is(err, errArchived) {
		bbdcError(w, http.StatusConflict, bbdcArchivedMsg, "", nil)
		return
	}
	if err != nil {
		bbdcError(w, http.StatusInternalServerError, err.Error(), "", nil)
		return
	}
	if existing != nil {
		s.mu.Lock()
		ex := s.bbdcPRJSONLocked(rp, existing, baseURLFromRequest(r))
		s.mu.Unlock()
		bbdcError(w, http.StatusConflict, "Only one pull request may be open for a given source and target branch",
			bbdcExDuplicate, map[string]any{"existingPullRequest": ex})
		return
	}
	s.bbdcWritePR(w, r, rp, created.id, http.StatusCreated)
}

func (s *Server) bbdcGetPR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbdcPR(w, rp, rc)
	if !ok {
		return
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

// bbdcVersion reads the expected version from a decoded body field or the ?version= query.
func bbdcVersion(r *http.Request, body *int) (int, bool) {
	if body != nil {
		return *body, true
	}
	if v := r.URL.Query().Get("version"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n, true
		}
	}
	return 0, false
}

// bbdcOutOfDateBody builds the out-of-date error fields. Caller holds s.mu.
func (s *Server) bbdcOutOfDateBody(rp *repo, pr *pullRequest, expected int, base string) map[string]any {
	return map[string]any{
		"currentVersion":  pr.version,
		"expectedVersion": expected,
		"pullRequest":     s.bbdcPRJSONLocked(rp, pr, base),
	}
}

func (s *Server) bbdcUpdatePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbdcPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Version     *int         `json:"version"`
		Title       *string      `json:"title"`
		Description *string      `json:"description"`
		ToRef       *bbdcRefBody `json:"toRef"`
	}
	if !decodeJSONBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	version, hasVersion := bbdcVersion(r, body.Version)
	if !hasVersion {
		bbdcError(w, http.StatusBadRequest, "The pull request version is required.", bbdcExValidation, nil)
		return
	}
	var newTarget string
	if body.ToRef != nil && body.ToRef.ID != "" {
		newTarget = branchFromRefID(body.ToRef.ID)
		if _, ok := s.branchSHA(rp.dir, newTarget); !ok {
			bbdcError(w, http.StatusNotFound, fmt.Sprintf("Repository %s does not contain a branch named %q.", rp.fullName(), body.ToRef.ID), bbdcExNoSuchBranch, nil)
			return
		}
	}
	base := baseURLFromRequest(r)
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		bbdcError(w, http.StatusNotFound, "Pull request does not exist.", bbdcExNoSuchPR, nil)
		return
	}
	if pr.version != version {
		extra := s.bbdcOutOfDateBody(rp, pr, version, base)
		cur := pr.version
		s.mu.Unlock()
		bbdcError(w, http.StatusConflict, fmt.Sprintf("You are attempting to modify a pull request based on out-of-date information. The current version is %d, but you supplied %d.", cur, version), bbdcExOutOfDate, extra)
		return
	}
	if pr.state != stateOpen {
		s.mu.Unlock()
		bbdcError(w, http.StatusConflict, fmt.Sprintf("Pull request %d cannot be updated because it is %s.", pr.number, strings.ToLower(bbdcStateName(pr))), bbdcExIllegalState, nil)
		return
	}
	now := s.now()
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
	}
	if body.Description != nil {
		pr.body = *body.Description
	}
	retarget := false
	if newTarget != "" && newTarget != pr.target {
		pr.target = newTarget
		retarget = true
	}
	pr.version++
	pr.updatedAt = now
	s.mu.Unlock()
	if retarget {
		s.refreshPR(rp, id)
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

// bbdcVersionBody decodes an optional {"version": n} body.
func bbdcVersionBody(w http.ResponseWriter, r *http.Request) (*int, bool) {
	var body struct {
		Version *int `json:"version"`
	}
	if !decodeJSONBody(w, r, BitbucketDataCenter, &body) {
		return nil, false
	}
	return body.Version, true
}

// bbdcCheckVersion writes the out-of-date error when the supplied version is stale.
func (s *Server) bbdcCheckVersion(w http.ResponseWriter, r *http.Request, rp *repo, id int64, bodyVersion *int) bool {
	version, has := bbdcVersion(r, bodyVersion)
	if !has {
		return true
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil || pr.version == version {
		s.mu.Unlock()
		return true
	}
	extra := s.bbdcOutOfDateBody(rp, pr, version, baseURLFromRequest(r))
	cur := pr.version
	s.mu.Unlock()
	bbdcError(w, http.StatusConflict, fmt.Sprintf("You are attempting to modify a pull request based on out-of-date information. The current version is %d, but you supplied %d.", cur, version), bbdcExOutOfDate, extra)
	return false
}

func (s *Server) bbdcDeclinePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbdcPR(w, rp, rc)
	if !ok {
		return
	}
	v, ok := bbdcVersionBody(w, r)
	if !ok || !s.bbdcCheckVersion(w, r, rp, id, v) {
		return
	}
	if err := s.closePR(rp, id, rc.pr.name); err != nil {
		s.bbdcIllegalState(w, id, "declined")
		return
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbdcIllegalState(w http.ResponseWriter, id int64, verb string) {
	s.mu.Lock()
	msg := "Pull request cannot be " + verb + "."
	if pr := s.prs[id]; pr != nil {
		msg = fmt.Sprintf("Pull request %d cannot be %s because it is %s.", pr.number, verb, strings.ToLower(bbdcStateName(pr)))
	}
	s.mu.Unlock()
	bbdcError(w, http.StatusConflict, msg, bbdcExIllegalState, nil)
}

func (s *Server) bbdcReopenPR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbdcPR(w, rp, rc)
	if !ok {
		return
	}
	v, ok := bbdcVersionBody(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	archived := rp.archived
	s.mu.Unlock()
	if archived {
		bbdcError(w, http.StatusConflict, bbdcArchivedMsg, "", nil)
		return
	}
	if !s.bbdcCheckVersion(w, r, rp, id, v) {
		return
	}
	if err := s.reopenPR(rp, id, rc.pr.name); err != nil {
		s.bbdcIllegalState(w, id, "reopened")
		return
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

// bbdcVetoesLocked returns the merge vetoes of an open PR. Caller holds s.mu.
func (s *Server) bbdcVetoesLocked(rp *repo, pr *pullRequest) []any {
	missing := s.missingRequiredLocked(rp, pr)
	if len(missing) == 0 {
		return []any{}
	}
	return []any{map[string]any{
		"summaryMessage":  "Not all required builds are successful yet",
		"detailedMessage": "Required builds without a successful build on the latest commit: " + strings.Join(missing, ", "),
	}}
}

func (s *Server) bbdcCanMerge(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbdcPR(w, rp, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil || pr.state != stateOpen {
		s.mu.Unlock()
		s.bbdcIllegalState(w, id, "merged")
		return
	}
	known := s.mergeabilityKnownLocked(pr)
	vetoes := s.bbdcVetoesLocked(rp, pr)
	outcome := "CLEAN"
	switch {
	case !known:
		outcome = "UNKNOWN"
	case pr.conflicts:
		outcome = "CONFLICTED"
	default:
	}
	conflicted := pr.conflicts
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"canMerge":   known && !conflicted && len(vetoes) == 0,
		"conflicted": conflicted,
		"outcome":    outcome,
		"vetoes":     vetoes,
	})
}

var bbdcKnownStrategies = []string{"ff", "ff-only", "rebase-no-ff", "rebase-ff-only", "squash-ff-only"}

func (s *Server) bbdcMergePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbdcPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Version     *int   `json:"version"`
		Message     string `json:"message"`
		StrategyID  string `json:"strategyId"`
		AutoSubject any    `json:"autoSubject"`
		AutoMerge   any    `json:"autoMerge"`
	}
	if !decodeJSONBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	q := r.URL.Query()
	if body.StrategyID == "" {
		body.StrategyID = q.Get("strategyId")
	}
	if body.Message == "" {
		body.Message = q.Get("message")
	}
	if body.AutoSubject == nil && q.Get("autoSubject") != "" {
		body.AutoSubject = q.Get("autoSubject")
	}
	if body.AutoMerge == nil && q.Get("autoMerge") != "" {
		body.AutoMerge = q.Get("autoMerge")
	}
	if isTrue(body.AutoMerge) {
		bbdcError(w, http.StatusForbidden, "Auto-merge is not enabled for this repository.", bbdcExAutoMerge, nil)
		return
	}
	strategy := body.StrategyID
	switch {
	case strategy == "" || strategy == "no-ff":
		strategy = "no-ff"
	case strategy == "squash":
	case slices.Contains(bbdcKnownStrategies, strategy):
		bbdcError(w, http.StatusBadRequest, "The merge strategy "+strategy+" is not enabled.", bbdcExStrategy, nil)
		return
	default:
		bbdcError(w, http.StatusBadRequest, strategy+" is not a valid merge strategy", bbdcExValidation, nil)
		return
	}
	if !s.bbdcCheckVersion(w, r, rp, id, body.Version) {
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil || pr.state != stateOpen {
		s.mu.Unlock()
		s.bbdcIllegalState(w, id, "merged")
		return
	}
	if pr.conflicts {
		s.mu.Unlock()
		bbdcError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcExVetoed,
			map[string]any{"conflicted": true, "vetoes": []any{}})
		return
	}
	if vetoes := s.bbdcVetoesLocked(rp, pr); len(vetoes) > 0 {
		s.mu.Unlock()
		bbdcError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcExVetoed,
			map[string]any{"conflicted": false, "vetoes": vetoes})
		return
	}
	s.mu.Unlock()

	o := mergeOpts{author: rc.pr.name, squash: strategy == "squash", req: body.Message}
	if isFalse(body.AutoSubject) {
		o.override = body.Message
		o.req = ""
	}
	if _, err := s.landMerge(rp, id, o); err != nil {
		switch {
		case errors.Is(err, errMergeConflict):
			bbdcError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcExVetoed,
				map[string]any{"conflicted": true, "vetoes": []any{}})
		case errors.Is(err, errPRNotOpen):
			s.bbdcIllegalState(w, id, "merged")
		default:
			bbdcError(w, http.StatusConflict, err.Error(), bbdcExIllegalState, nil)
		}
		return
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

// isTrue reports whether a JSON bool or string value is true.
func isTrue(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return strings.EqualFold(b, "true")
	default:
		return false
	}
}

// isFalse reports whether a JSON bool or string value is explicitly false.
func isFalse(v any) bool {
	switch b := v.(type) {
	case bool:
		return !b
	case string:
		return strings.EqualFold(b, "false")
	default:
		return false
	}
}

func (s *Server) bbdcActivities(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbdcPR(w, rp, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	var items []any
	if pr != nil {
		switch {
		case pr.state == stateMerged:
			when := pr.updatedAt
			if pr.mergedAt != nil {
				when = *pr.mergedAt
			}
			items = append(items, map[string]any{
				"id":          pr.id*10 + 2,
				"createdDate": ts(BitbucketDataCenter, when),
				"user":        bbdcUserJSON(pr.author),
				"action":      "MERGED",
				"commit":      map[string]any{"id": pr.mergeCommitSHA, "displayId": shortSHA(pr.mergeCommitSHA, 11)},
			})
		case pr.state == stateClosed && pr.closedAt != nil:
			items = append(items, map[string]any{
				"id":          pr.id*10 + 1,
				"createdDate": ts(BitbucketDataCenter, *pr.closedAt),
				"user":        bbdcUserJSON(pr.author),
				"action":      "DECLINED",
			})
		default:
		}
		items = append(items, map[string]any{
			"id":          pr.id * 10,
			"createdDate": ts(BitbucketDataCenter, pr.createdAt),
			"user":        bbdcUserJSON(pr.author),
			"action":      "OPENED",
		})
	}
	s.mu.Unlock()
	if items == nil {
		items = []any{}
	}
	bbdcPage(w, r, items, 25, 1000)
}

// ---- builds (B-BBDC3) ----

var (
	bbdcBuildStates  = []string{"SUCCESSFUL", "FAILED", "INPROGRESS", "CANCELLED", "UNKNOWN"}
	bbdcLegacyStates = []string{"SUCCESSFUL", "FAILED", "INPROGRESS"}
	fullSHARe        = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
)

type bbdcBuildBody struct {
	TestResults any    `json:"testResults"`
	Duration    *int64 `json:"duration"`
	Key         string `json:"key"`
	State       string `json:"state"`
	URL         string `json:"url"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Parent      string `json:"parent"`
	Ref         string `json:"ref"`
	BuildNumber string `json:"buildNumber"`
}

func bbdcBuildJSON(cs *commitStatus) map[string]any {
	out := map[string]any{
		"key":         cs.context,
		"state":       cs.state,
		"url":         cs.targetURL,
		"name":        cs.name,
		"description": cs.description,
		"dateAdded":   ts(BitbucketDataCenter, cs.createdAt),
		"createdDate": ts(BitbucketDataCenter, cs.createdAt),
		"updatedDate": ts(BitbucketDataCenter, cs.updatedAt),
	}
	if cs.parent != "" {
		out["parent"] = cs.parent
	}
	if cs.ref != "" {
		out["ref"] = cs.ref
	}
	if cs.buildNumber != "" {
		out["buildNumber"] = cs.buildNumber
	}
	if cs.duration != nil {
		out["duration"] = *cs.duration
	}
	if cs.testResults != nil {
		out["testResults"] = cs.testResults
	}
	return out
}

func (s *Server) bbdcCreateBuild(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	var body bbdcBuildBody
	if !decodeJSONBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	fieldErr := func(field, msg string) {
		bbdcError(w, http.StatusBadRequest, msg, bbdcExValidation, map[string]any{"context": field})
	}
	switch {
	case body.Key == "":
		fieldErr("key", "A key is required.")
		return
	case body.URL == "":
		fieldErr("url", "A URL is required.")
		return
	case !slices.Contains(bbdcBuildStates, body.State):
		fieldErr("state", "The state must be one of "+strings.Join(bbdcBuildStates, ", ")+".")
		return
	case len(body.Key) > 255 || len(body.Name) > 255 || len(body.Description) > 255 || len(body.BuildNumber) > 255 || len(body.Ref) > 255:
		fieldErr("key", "A field exceeds the maximum length of 255 characters.")
		return
	case len(body.URL) > 450:
		fieldErr("url", "The URL exceeds the maximum length of 450 characters.")
		return
	case len(body.Parent) > 1024:
		fieldErr("parent", "The parent exceeds the maximum length of 1024 characters.")
		return
	case body.Ref != "" && !strings.HasPrefix(body.Ref, "refs/"):
		fieldErr("ref", "The ref must be a fully qualified ref starting with refs/.")
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("commit"))
	if !ok {
		bbdcError(w, http.StatusNotFound, "Commit "+rc.param("commit")+" does not exist in this repository.", bbdcExNoSuchCommit, nil)
		return
	}
	s.mu.Lock()
	now := s.now()
	var cs *commitStatus
	for _, existing := range s.statuses {
		if existing.repoID == rp.id && existing.kind == statusKindBuild && existing.sha == sha && existing.context == body.Key {
			cs = existing
		}
	}
	if cs == nil {
		cs = &commitStatus{id: s.nextIDLocked(), repoID: rp.id, kind: statusKindBuild, sha: sha, context: body.Key, createdAt: now}
		s.statuses = append(s.statuses, cs)
	}
	cs.state = body.State
	cs.targetURL = body.URL
	cs.name = body.Name
	cs.description = body.Description
	cs.parent = body.Parent
	cs.ref = body.Ref
	cs.buildNumber = body.BuildNumber
	cs.duration = body.Duration
	cs.testResults = body.TestResults
	cs.updatedAt = now
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

func (s *Server) bbdcListBuilds(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbdcRepo(w, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("commit"))
	if !ok {
		bbdcError(w, http.StatusNotFound, "Commit "+rc.param("commit")+" does not exist in this repository.", bbdcExNoSuchCommit, nil)
		return
	}
	s.mu.Lock()
	items := []any{}
	for i := len(s.statuses) - 1; i >= 0; i-- {
		cs := s.statuses[i]
		if cs.repoID == rp.id && cs.kind == statusKindBuild && cs.sha == sha {
			items = append(items, bbdcBuildJSON(cs))
		}
	}
	s.mu.Unlock()
	bbdcPage(w, r, items, 25, 1000)
}

func (s *Server) bbdcCreateLegacyBuild(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	var body bbdcBuildBody
	if !decodeJSONBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	commit := rc.param("commit")
	if !fullSHARe.MatchString(commit) {
		bbdcError(w, http.StatusBadRequest, "The commit ID must be a full 40-character SHA.", bbdcExValidation, map[string]any{"context": "commit"})
		return
	}
	if body.Key == "" || !slices.Contains(bbdcLegacyStates, body.State) {
		bbdcError(w, http.StatusBadRequest, "A key and a state of "+strings.Join(bbdcLegacyStates, ", ")+" are required.", bbdcExValidation, nil)
		return
	}
	commit = strings.ToLower(commit)
	s.mu.Lock()
	var repos []*repo
	for _, rp := range s.sortedReposLocked() {
		if rp.provider == BitbucketDataCenter {
			repos = append(repos, rp)
		}
	}
	s.mu.Unlock()
	var holders []*repo
	for _, rp := range repos {
		if s.containsCommit(rp.dir, commit) {
			holders = append(holders, rp)
		}
	}
	s.mu.Lock()
	now := s.now()
	for _, rp := range holders {
		var cs *commitStatus
		for _, existing := range s.statuses {
			if existing.repoID == rp.id && existing.kind == statusKindLegacy && existing.sha == commit && existing.context == body.Key {
				cs = existing
			}
		}
		if cs == nil {
			cs = &commitStatus{id: s.nextIDLocked(), repoID: rp.id, kind: statusKindLegacy, sha: commit, context: body.Key, createdAt: now}
			s.statuses = append(s.statuses, cs)
		}
		cs.state = body.State
		cs.targetURL = body.URL
		cs.name = body.Name
		cs.description = body.Description
		cs.updatedAt = now
	}
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

func (s *Server) bbdcListLegacyBuilds(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	commit := strings.ToLower(rc.param("commit"))
	s.mu.Lock()
	items := []any{}
	seen := map[string]bool{}
	for i := len(s.statuses) - 1; i >= 0; i-- {
		cs := s.statuses[i]
		if cs.kind == statusKindLegacy && cs.sha == commit && !seen[cs.context] {
			seen[cs.context] = true
			items = append(items, bbdcBuildJSON(cs))
		}
	}
	s.mu.Unlock()
	bbdcPage(w, r, items, 25, 1000)
}
