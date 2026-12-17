package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	bbdcExNoRepo         = "com.atlassian.bitbucket.repository.NoSuchRepositoryException"
	bbdcExNoPR           = "com.atlassian.bitbucket.pull.NoSuchPullRequestException"
	bbdcExNoBranch       = "com.atlassian.bitbucket.repository.NoSuchBranchException"
	bbdcExNoCommit       = "com.atlassian.bitbucket.commit.NoSuchCommitException"
	bbdcExOutOfDate      = "com.atlassian.bitbucket.pull.PullRequestOutOfDateException"
	bbdcExIllegalState   = "com.atlassian.bitbucket.pull.IllegalPullRequestStateException"
	bbdcExVetoed         = "com.atlassian.bitbucket.pull.PullRequestMergeVetoedException"
	bbdcExDuplicate      = "com.atlassian.bitbucket.pull.DuplicatePullRequestException"
	bbdcExEmpty          = "com.atlassian.bitbucket.pull.EmptyPullRequestException"
	bbdcExInvalidTarget  = "com.atlassian.bitbucket.pull.InvalidPullRequestTargetException"
	bbdcExValidation     = "com.atlassian.bitbucket.validation.ArgumentValidationException"
	bbdcExAutoMerge      = "com.atlassian.bitbucket.pull.automerge.AutoMergeDisabledException"
	bbdcExBadStrategy    = "com.atlassian.bitbucket.scm.merge.InvalidMergeStrategyException"
	bbdcExStrategyAccess = "com.atlassian.bitbucket.scm.merge.MergeStrategyNotEnabledException"
)

var (
	bbdcBuildStates       = []string{"SUCCESSFUL", "FAILED", "INPROGRESS", "CANCELLED", "UNKNOWN"}
	bbdcLegacyBuildStates = []string{"SUCCESSFUL", "FAILED", "INPROGRESS"}
	bbdcKnownStrategies   = []string{"ff", "ff-only", "no-ff", "rebase-no-ff", "rebase-ff-only", "squash", "squash-ff-only"}
	fullSHARe             = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
)

type bbdcHandler func(w http.ResponseWriter, r *http.Request, pr principal, rp *repo)

func (s *Server) registerBBDC(mux *http.ServeMux) {
	const repoBase = "/rest/api/{ver}/projects/{project}/repos/{slug}"
	mux.HandleFunc("GET "+repoBase, s.bbdcRepo(s.bbdcGetRepo))
	mux.HandleFunc("GET "+repoBase+"/pull-requests", s.bbdcRepo(s.bbdcListPRs))
	mux.HandleFunc("POST "+repoBase+"/pull-requests", s.bbdcRepo(s.bbdcCreatePR))
	mux.HandleFunc("GET "+repoBase+"/pull-requests/{id}", s.bbdcRepo(s.bbdcGetPR))
	mux.HandleFunc("PUT "+repoBase+"/pull-requests/{id}", s.bbdcRepo(s.bbdcUpdatePR))
	mux.HandleFunc("POST "+repoBase+"/pull-requests/{id}/decline", s.bbdcRepo(s.bbdcTransition("decline")))
	mux.HandleFunc("POST "+repoBase+"/pull-requests/{id}/reopen", s.bbdcRepo(s.bbdcTransition("reopen")))
	mux.HandleFunc("GET "+repoBase+"/pull-requests/{id}/merge", s.bbdcRepo(s.bbdcCanMerge))
	mux.HandleFunc("POST "+repoBase+"/pull-requests/{id}/merge", s.bbdcRepo(s.bbdcMerge))
	mux.HandleFunc("GET "+repoBase+"/pull-requests/{id}/activities", s.bbdcRepo(s.bbdcActivities))
	mux.HandleFunc("POST "+repoBase+"/commits/{commit}/builds", s.bbdcRepo(s.bbdcCreateBuild))
	mux.HandleFunc("GET "+repoBase+"/commits/{commit}/builds", s.bbdcRepo(s.bbdcGetBuilds))
	mux.HandleFunc("POST /rest/build-status/{ver}/commits/{commit}", s.rest(BitbucketDataCenter, s.bbdcLegacyCreate))
	mux.HandleFunc("GET /rest/build-status/{ver}/commits/{commit}", s.rest(BitbucketDataCenter, s.bbdcLegacyList))
}

func bbdcVersionOK(r *http.Request) bool {
	v := r.PathValue("ver")
	return v == "1.0" || v == "latest"
}

func (s *Server) bbdcRepo(h bbdcHandler) http.HandlerFunc {
	return s.rest(BitbucketDataCenter, func(w http.ResponseWriter, r *http.Request, pr principal) {
		if !bbdcVersionOK(r) {
			writeBBDCError(w, http.StatusNotFound, "Not Found", "", nil)
			return
		}
		project, slug := r.PathValue("project"), r.PathValue("slug")
		rp := s.findRepo(BitbucketDataCenter, project, "", slug)
		if rp == nil {
			writeBBDCError(w, http.StatusNotFound,
				fmt.Sprintf("Repository %s/%s does not exist.", project, slug), bbdcExNoRepo, nil)
			return
		}
		h(w, r, pr, rp)
	})
}

func bbdcPRNotFound(w http.ResponseWriter, id string) {
	writeBBDCError(w, http.StatusNotFound, fmt.Sprintf("Pull request %s does not exist.", id), bbdcExNoPR, nil)
}

func (s *Server) bbdcPR(w http.ResponseWriter, r *http.Request, rp *repo) (int64, bool) {
	idParam := r.PathValue("id")
	n, err := strconv.Atoi(idParam)
	if err == nil {
		if id, ok := s.prIDByNumber(rp, n); ok {
			return id, true
		}
	}
	bbdcPRNotFound(w, idParam)
	return 0, false
}

func bbdcUserJSON(name string) map[string]any {
	return map[string]any{
		"name":         name,
		"displayName":  name,
		"slug":         strings.ToLower(name),
		"emailAddress": name + "@users.noreply.bitbucketdatacenter.test",
		"id":           stableUserID(name),
		"type":         "NORMAL",
		"active":       true,
	}
}

func bbdcRepoJSON(base string, rp *repo) map[string]any {
	return map[string]any{
		"id":            rp.id,
		"slug":          rp.name,
		"name":          rp.name,
		"scmId":         "git",
		"state":         "AVAILABLE",
		"public":        false,
		"defaultBranch": rp.defaultBranch,
		"project":       map[string]any{"key": rp.owner, "id": stableUserID("project:" + rp.owner), "name": rp.owner, "type": "NORMAL"},
		"links": map[string]any{
			"clone": []any{map[string]any{"href": cloneURL(base, rp), "name": "http"}},
			"self":  []any{map[string]any{"href": fmt.Sprintf("%s/projects/%s/repos/%s/browse", base, rp.owner, rp.name)}},
		},
	}
}

func bbdcRefJSON(base string, rp *repo, branch, sha string) map[string]any {
	return map[string]any{
		"id":           "refs/heads/" + branch,
		"displayId":    branch,
		"latestCommit": sha,
		"type":         "BRANCH",
		"repository":   bbdcRepoJSON(base, rp),
	}
}

func bbdcState(pr *pullRequest) string {
	switch pr.state {
	case stateClosed:
		return "DECLINED"
	case stateMerged:
		return "MERGED"
	default:
		return "OPEN"
	}
}

// bbdcPRJSON renders a pull request (B-BBDC4).
func bbdcPRJSON(base string, v prView) map[string]any {
	pr, rp := v.pr, v.rp
	m := map[string]any{
		"id":           pr.number,
		"version":      pr.version,
		"title":        pr.title,
		"state":        bbdcState(pr),
		"open":         pr.isOpen(),
		"closed":       !pr.isOpen(),
		"locked":       false,
		"createdDate":  epochMillis(pr.createdAt),
		"updatedDate":  epochMillis(pr.updatedAt),
		"author":       map[string]any{"user": bbdcUserJSON(pr.author), "role": "AUTHOR", "approved": false, "status": "UNAPPROVED"},
		"reviewers":    []any{},
		"participants": []any{},
		"fromRef":      bbdcRefJSON(base, rp, pr.source, pr.headSHA),
		"toRef":        bbdcRefJSON(base, rp, pr.target, pr.baseSHA),
		"links": map[string]any{
			"self": []any{map[string]any{"href": fmt.Sprintf("%s/projects/%s/repos/%s/pull-requests/%d", base, rp.owner, rp.name, pr.number)}},
		},
	}
	if pr.body != "" {
		m["description"] = pr.body
	}
	if !pr.isOpen() {
		m["closedDate"] = epochMillisPtr(pr.closedAt)
	}
	props := map[string]any{}
	if pr.isOpen() {
		outcome := "CLEAN"
		switch {
		case !v.known:
			outcome = "UNKNOWN"
		case pr.conflicts:
			outcome = "CONFLICTED"
		}
		props["mergeResult"] = map[string]any{"outcome": outcome, "current": v.known}
	}
	if pr.state == stateMerged && !pr.squashed && pr.mergeCommitSHA != "" {
		props["mergeCommit"] = map[string]any{"id": pr.mergeCommitSHA, "displayId": abbrev(pr.mergeCommitSHA, 11)}
	}
	m["properties"] = props
	return m
}

func (s *Server) bbdcWritePR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	v, ok := s.view(rp, id)
	if !ok {
		bbdcPRNotFound(w, r.PathValue("id"))
		return
	}
	writeJSON(w, status, bbdcPRJSON(baseURL(r), v))
}

// bbdcPage renders a Bitbucket DC page.
func bbdcPage(r *http.Request, defLimit, maxLimit int, values []any) map[string]any {
	start := queryInt(r, "start", 0)
	if start < 0 {
		start = 0
	}
	limit := queryInt(r, "limit", defLimit)
	if limit <= 0 {
		limit = defLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if start > len(values) {
		start = len(values)
	}
	end := start + limit
	if end > len(values) {
		end = len(values)
	}
	page := values[start:end]
	if page == nil {
		page = []any{}
	}
	m := map[string]any{
		"size":       len(page),
		"limit":      limit,
		"start":      start,
		"isLastPage": end >= len(values),
		"values":     page,
	}
	if end < len(values) {
		m["nextPageStart"] = end
	}
	return m
}

func (s *Server) bbdcGetRepo(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	writeJSON(w, http.StatusOK, bbdcRepoJSON(baseURL(r), rp))
}

func (s *Server) bbdcListPRs(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	q := r.URL.Query()
	state := strings.ToUpper(q.Get("state"))
	if state == "" {
		state = "OPEN"
	}
	direction := strings.ToUpper(q.Get("direction"))
	if direction == "" {
		direction = "INCOMING"
	}
	at := strings.TrimPrefix(q.Get("at"), "refs/heads/")
	oldest := strings.EqualFold(q.Get("order"), "OLDEST")
	base := baseURL(r)
	s.mu.Lock()
	var views []prView
	for _, pr := range s.listVisibleLocked(rp) {
		if state != "ALL" && bbdcState(pr) != state {
			continue
		}
		if at != "" {
			if direction == "OUTGOING" && pr.source != at || direction != "OUTGOING" && pr.target != at {
				continue
			}
		}
		views = append(views, s.viewLocked(rp, pr))
	}
	s.mu.Unlock()
	if !oldest {
		slices.Reverse(views)
	}
	values := make([]any, 0, len(views))
	for _, v := range views {
		values = append(values, bbdcPRJSON(base, v))
	}
	writeJSON(w, http.StatusOK, bbdcPage(r, 25, 1000, values))
}

type bbdcRef struct {
	ID        string `json:"id"`
	DisplayID string `json:"displayId"`
}

func (ref *bbdcRef) branch() string {
	if ref == nil {
		return ""
	}
	if ref.ID != "" {
		return strings.TrimPrefix(ref.ID, "refs/heads/")
	}
	return ref.DisplayID
}

func (s *Server) bbdcCreatePR(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body struct {
		Title       string   `json:"title"`
		Description string   `json:"description"`
		FromRef     *bbdcRef `json:"fromRef"`
		ToRef       *bbdcRef `json:"toRef"`
	}
	if !decodeBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	if strings.TrimSpace(body.Title) == "" {
		writeBBDCError(w, http.StatusBadRequest, "Please enter a non-empty value", bbdcExValidation,
			map[string]any{"context": "title"})
		return
	}
	ctx := r.Context()
	src, dst := body.FromRef.branch(), body.ToRef.branch()
	headSHA, ok := branchSHA(ctx, rp.dir, src)
	if src == "" || !ok {
		writeBBDCError(w, http.StatusNotFound, fmt.Sprintf("Repository %s/%s does not contain a branch %q.", rp.owner, rp.name, src), bbdcExNoBranch, nil)
		return
	}
	baseSHA, ok := branchSHA(ctx, rp.dir, dst)
	if dst == "" || !ok {
		writeBBDCError(w, http.StatusNotFound, fmt.Sprintf("Repository %s/%s does not contain a branch %q.", rp.owner, rp.name, dst), bbdcExNoBranch, nil)
		return
	}
	if src == dst {
		writeBBDCError(w, http.StatusConflict, "You cannot create a pull request with the same source and target branch.", bbdcExInvalidTarget, nil)
		return
	}
	s.mu.Lock()
	if existing := s.openPRForLocked(rp, src, dst); existing != nil {
		v := s.viewLocked(rp, existing)
		s.mu.Unlock()
		writeBBDCError(w, http.StatusConflict, fmt.Sprintf("Only one pull request may be open for a given source and target branch"),
			bbdcExDuplicate, map[string]any{"existingPullRequest": bbdcPRJSON(baseURL(r), v)})
		return
	}
	s.mu.Unlock()
	if isAncestor(ctx, rp.dir, headSHA, baseSHA) {
		writeBBDCError(w, http.StatusConflict, fmt.Sprintf("Pull request cannot be created because the source branch %s is already up-to-date with the target branch %s.", src, dst),
			bbdcExEmpty, nil)
		return
	}
	id := s.createPR(ctx, rp, createPROptions{title: body.Title, body: body.Description, source: src, target: dst, author: pr.name})
	s.bbdcWritePR(w, r, rp, id, http.StatusCreated)
}

func (s *Server) bbdcGetPR(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbdcPR(w, r, rp)
	if !ok {
		return
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

// bbdcRequestedVersion returns the version from the body field or the query (-1 when absent).
func bbdcRequestedVersion(r *http.Request, fields map[string]json.RawMessage) int {
	if raw, ok := fields["version"]; ok {
		var n int
		if json.Unmarshal(raw, &n) == nil {
			return n
		}
		var str string
		if json.Unmarshal(raw, &str) == nil {
			if n, err := strconv.Atoi(str); err == nil {
				return n
			}
		}
	}
	if v := r.URL.Query().Get("version"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return -1
}

// bbdcCheckVersion writes the out-of-date 409 when want does not match the PR version.
func (s *Server) bbdcCheckVersion(w http.ResponseWriter, r *http.Request, rp *repo, id int64, want int) bool {
	v, ok := s.view(rp, id)
	if !ok {
		bbdcPRNotFound(w, r.PathValue("id"))
		return false
	}
	if want < 0 || want == v.pr.version {
		return true
	}
	writeBBDCError(w, http.StatusConflict,
		fmt.Sprintf("You are attempting to modify a pull request based on out-of-date information. The current version is %d, but you are on version %d.", v.pr.version, want),
		bbdcExOutOfDate, map[string]any{
			"currentVersion":  v.pr.version,
			"expectedVersion": want,
			"pullRequest":     bbdcPRJSON(baseURL(r), v),
		})
	return false
}

func (s *Server) bbdcUpdatePR(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbdcPR(w, r, rp)
	if !ok {
		return
	}
	fields, ok := rawFields(w, r, BitbucketDataCenter)
	if !ok {
		return
	}
	want := bbdcRequestedVersion(r, fields)
	if want < 0 {
		writeBBDCError(w, http.StatusBadRequest, "You must specify the version of the pull request to update.", bbdcExValidation,
			map[string]any{"context": "version"})
		return
	}
	if !s.bbdcCheckVersion(w, r, rp, id, want) {
		return
	}
	var body struct {
		Title       *string  `json:"title"`
		Description *string  `json:"description"`
		ToRef       *bbdcRef `json:"toRef"`
	}
	raw, _ := json.Marshal(fields)
	_ = json.Unmarshal(raw, &body)
	snap := s.prSnapshot(id)
	if snap == nil {
		bbdcPRNotFound(w, r.PathValue("id"))
		return
	}
	if !snap.isOpen() {
		writeBBDCError(w, http.StatusConflict, fmt.Sprintf("Pull request %d cannot be updated because it is %s.", snap.number, bbdcState(snap)),
			bbdcExIllegalState, nil)
		return
	}
	ctx := r.Context()
	newTarget := body.ToRef.branch()
	if newTarget != "" && newTarget != snap.target {
		if _, ok := branchSHA(ctx, rp.dir, newTarget); !ok {
			writeBBDCError(w, http.StatusNotFound, fmt.Sprintf("Repository %s/%s does not contain a branch %q.", rp.owner, rp.name, newTarget), bbdcExNoBranch, nil)
			return
		}
	} else {
		newTarget = ""
	}
	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		if body.Title != nil && *body.Title != "" {
			p.title = *body.Title
		}
		if body.Description != nil {
			p.body = *body.Description
		}
		p.version++
		p.updatedAt = s.now()
	}
	s.mu.Unlock()
	if newTarget != "" {
		s.retargetPR(ctx, rp, id, newTarget)
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbdcTransition(action string) bbdcHandler {
	return func(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
		id, ok := s.bbdcPR(w, r, rp)
		if !ok {
			return
		}
		fields, ok := rawFields(w, r, BitbucketDataCenter)
		if !ok {
			return
		}
		if !s.bbdcCheckVersion(w, r, rp, id, bbdcRequestedVersion(r, fields)) {
			return
		}
		ctx := r.Context()
		snap := s.prSnapshot(id)
		var err error
		if action == "decline" {
			err = s.closePR(ctx, rp, id)
		} else {
			err = s.reopenPR(ctx, rp, id)
		}
		if err != nil && snap != nil {
			writeBBDCError(w, http.StatusConflict,
				fmt.Sprintf("Pull request %d cannot be %s because it is %s.", snap.number, map[string]string{"decline": "declined", "reopen": "reopened"}[action], bbdcState(snap)),
				bbdcExIllegalState, nil)
			return
		}
		s.bbdcWritePR(w, r, rp, id, http.StatusOK)
	}
}

func bbdcBuildVeto(missing []string) map[string]any {
	return map[string]any{
		"summaryMessage":  "Not all required builds are successful yet",
		"detailedMessage": "Required builds without a successful build on the latest commit: " + strings.Join(missing, ", "),
	}
}

func (s *Server) bbdcCanMerge(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbdcPR(w, r, rp)
	if !ok {
		return
	}
	s.mu.Lock()
	p := s.prs[id]
	if p == nil || !p.isOpen() {
		var number int
		state := "MERGED"
		if p != nil {
			number, state = p.number, bbdcState(p)
		}
		s.mu.Unlock()
		writeBBDCError(w, http.StatusConflict, fmt.Sprintf("Pull request %d cannot be merged because it is %s.", number, state), bbdcExIllegalState, nil)
		return
	}
	known := p.mergeabilityKnown(s.now())
	conflicted := p.conflicts
	missing := s.missingRequiredLocked(rp, p)
	s.mu.Unlock()
	vetoes := []any{}
	if len(missing) > 0 {
		vetoes = append(vetoes, bbdcBuildVeto(missing))
	}
	outcome := "CLEAN"
	switch {
	case !known:
		outcome = "UNKNOWN"
	case conflicted:
		outcome = "CONFLICTED"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"canMerge":   !conflicted && len(missing) == 0,
		"conflicted": conflicted,
		"outcome":    outcome,
		"vetoes":     vetoes,
	})
}

// bbdcMerge implements B-BBDC2.
func (s *Server) bbdcMerge(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	id, ok := s.bbdcPR(w, r, rp)
	if !ok {
		return
	}
	fields, ok := rawFields(w, r, BitbucketDataCenter)
	if !ok {
		return
	}
	q := r.URL.Query()
	param := func(name string) (string, bool) {
		if raw, ok := fields[name]; ok && string(raw) != "null" {
			var str string
			if json.Unmarshal(raw, &str) == nil {
				return str, true
			}
			return string(raw), true
		}
		if q.Has(name) {
			return q.Get(name), true
		}
		return "", false
	}
	if v, ok := param("autoMerge"); ok && strings.EqualFold(v, "true") {
		writeBBDCError(w, http.StatusForbidden, "Auto-merge is not enabled for this repository.", bbdcExAutoMerge, nil)
		return
	}
	strategy, _ := param("strategyId")
	if strategy == "" {
		strategy = "no-ff"
	}
	switch {
	case strategy == "no-ff" || strategy == "squash":
	case slices.Contains(bbdcKnownStrategies, strategy):
		writeBBDCError(w, http.StatusBadRequest, fmt.Sprintf("The merge strategy %q is not enabled.", strategy), bbdcExStrategyAccess, nil)
		return
	default:
		writeBBDCError(w, http.StatusBadRequest, fmt.Sprintf("%q is not a valid merge strategy.", strategy), bbdcExBadStrategy, nil)
		return
	}
	if !s.bbdcCheckVersion(w, r, rp, id, bbdcRequestedVersion(r, fields)) {
		return
	}
	s.mu.Lock()
	p := s.prs[id]
	if p == nil || !p.isOpen() {
		number, state := 0, "MERGED"
		if p != nil {
			number, state = p.number, bbdcState(p)
		}
		s.mu.Unlock()
		writeBBDCError(w, http.StatusConflict, fmt.Sprintf("Pull request %d cannot be merged because it is %s.", number, state), bbdcExIllegalState, nil)
		return
	}
	conflicted := p.conflicts
	missing := s.missingRequiredLocked(rp, p)
	s.mu.Unlock()
	if conflicted {
		writeBBDCError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcExVetoed, map[string]any{
			"conflicted": true,
			"vetoes":     []any{},
		})
		return
	}
	if len(missing) > 0 {
		writeBBDCError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcExVetoed, map[string]any{
			"conflicted": false,
			"vetoes":     []any{bbdcBuildVeto(missing)},
		})
		return
	}
	message, _ := param("message")
	opts := mergeOptions{author: pr.name, message: message, squash: strategy == "squash"}
	if v, ok := param("autoSubject"); ok && strings.EqualFold(v, "false") {
		opts.messageFinal = true
	}
	_, err := s.landMerge(r.Context(), rp, id, opts)
	switch {
	case errors.Is(err, errMergeConflict):
		writeBBDCError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcExVetoed, map[string]any{
			"conflicted": true,
			"vetoes":     []any{},
		})
		return
	case errors.Is(err, errNotOpen):
		writeBBDCError(w, http.StatusConflict, "The pull request is not open.", bbdcExIllegalState, nil)
		return
	case err != nil:
		writeBBDCError(w, http.StatusConflict, err.Error(), bbdcExIllegalState, nil)
		return
	}
	s.bbdcWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbdcActivities(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbdcPR(w, r, rp)
	if !ok {
		return
	}
	snap := s.prSnapshot(id)
	if snap == nil {
		bbdcPRNotFound(w, r.PathValue("id"))
		return
	}
	var values []any
	switch snap.state {
	case stateMerged:
		values = append(values, map[string]any{
			"id":          snap.id*10 + 2,
			"action":      "MERGED",
			"createdDate": epochMillisPtr(snap.mergedAt),
			"user":        bbdcUserJSON(snap.author),
			"commit":      map[string]any{"id": snap.mergeCommitSHA, "displayId": abbrev(snap.mergeCommitSHA, 11)},
		})
	case stateClosed:
		values = append(values, map[string]any{
			"id":          snap.id*10 + 1,
			"action":      "DECLINED",
			"createdDate": epochMillisPtr(snap.closedAt),
			"user":        bbdcUserJSON(snap.author),
		})
	}
	values = append(values, map[string]any{
		"id":          snap.id * 10,
		"action":      "OPENED",
		"createdDate": epochMillis(snap.createdAt),
		"user":        bbdcUserJSON(snap.author),
	})
	writeJSON(w, http.StatusOK, bbdcPage(r, 25, 1000, values))
}

// ---- builds (B-BBDC3) ----

func bbdcBuildJSON(cs commitStatus) map[string]any {
	m := map[string]any{
		"key":         cs.context,
		"state":       cs.state,
		"url":         cs.targetURL,
		"name":        cs.name,
		"description": cs.description,
		"dateAdded":   epochMillis(cs.createdAt),
		"updatedDate": epochMillis(cs.updatedAt),
	}
	if cs.parent != "" {
		m["parent"] = cs.parent
	}
	if cs.ref != "" {
		m["ref"] = cs.ref
	}
	if cs.buildNumber != "" {
		m["buildNumber"] = cs.buildNumber
	}
	if cs.duration != 0 {
		m["duration"] = cs.duration
	}
	if cs.testResults != nil {
		m["testResults"] = cs.testResults
	}
	return m
}

func (s *Server) bbdcCreateBuild(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	var body struct {
		Key         string          `json:"key"`
		State       string          `json:"state"`
		URL         string          `json:"url"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parent      string          `json:"parent"`
		Ref         string          `json:"ref"`
		BuildNumber string          `json:"buildNumber"`
		Duration    int64           `json:"duration"`
		TestResults json.RawMessage `json:"testResults"`
	}
	if !decodeBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	invalid := func(field, msg string) {
		writeBBDCError(w, http.StatusBadRequest, msg, bbdcExValidation, map[string]any{"context": field})
	}
	switch {
	case body.Key == "":
		invalid("key", "The key is required.")
		return
	case body.URL == "":
		invalid("url", "The URL is required.")
		return
	case !slices.Contains(bbdcBuildStates, body.State):
		invalid("state", fmt.Sprintf("The state %q is not valid.", body.State))
		return
	case len(body.Key) > 255:
		invalid("key", "The key must be 255 characters or fewer.")
		return
	case len(body.Name) > 255:
		invalid("name", "The name must be 255 characters or fewer.")
		return
	case len(body.Description) > 255:
		invalid("description", "The description must be 255 characters or fewer.")
		return
	case len(body.BuildNumber) > 255:
		invalid("buildNumber", "The build number must be 255 characters or fewer.")
		return
	case len(body.URL) > 450:
		invalid("url", "The URL must be 450 characters or fewer.")
		return
	case len(body.Parent) > 1024:
		invalid("parent", "The parent must be 1024 characters or fewer.")
		return
	case len(body.Ref) > 255:
		invalid("ref", "The ref must be 255 characters or fewer.")
		return
	case body.Ref != "" && !strings.HasPrefix(body.Ref, "refs/"):
		invalid("ref", "The ref must be a fully qualified ref starting with refs/.")
		return
	}
	commit := r.PathValue("commit")
	sha, ok := resolveCommit(r.Context(), rp.dir, commit)
	if !ok {
		writeBBDCError(w, http.StatusNotFound, fmt.Sprintf("Commit '%s' does not exist in repository '%s'.", commit, rp.name), bbdcExNoCommit, nil)
		return
	}
	var tr any
	if len(body.TestResults) > 0 && string(body.TestResults) != "null" {
		_ = json.Unmarshal(body.TestResults, &tr)
	}
	s.mu.Lock()
	var cs *commitStatus
	for _, existing := range s.statusesForLocked(rp, sha) {
		if !existing.legacy && existing.context == body.Key {
			cs = existing
		}
	}
	if cs == nil {
		cs = s.addStatusLocked(&commitStatus{repoID: rp.id, sha: sha, context: body.Key})
	} else {
		cs.updatedAt = s.now()
	}
	cs.state = body.State
	cs.targetURL = body.URL
	cs.name = body.Name
	cs.description = body.Description
	cs.parent = body.Parent
	cs.ref = body.Ref
	cs.buildNumber = body.BuildNumber
	cs.duration = body.Duration
	cs.testResults = tr
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

func (s *Server) bbdcGetBuilds(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	commit := r.PathValue("commit")
	sha, ok := resolveCommit(r.Context(), rp.dir, commit)
	if !ok {
		writeBBDCError(w, http.StatusNotFound, fmt.Sprintf("Commit '%s' does not exist in repository '%s'.", commit, rp.name), bbdcExNoCommit, nil)
		return
	}
	key := r.URL.Query().Get("key")
	s.mu.Lock()
	var list []commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		if !cs.legacy && (key == "" || cs.context == key) {
			list = append(list, *cs)
		}
	}
	s.mu.Unlock()
	if key != "" {
		if len(list) == 0 {
			writeBBDCError(w, http.StatusNotFound, fmt.Sprintf("No build status with key %q exists for commit %s.", key, sha), "com.atlassian.bitbucket.build.NoSuchBuildStatusException", nil)
			return
		}
		writeJSON(w, http.StatusOK, bbdcBuildJSON(list[len(list)-1]))
		return
	}
	values := make([]any, 0, len(list))
	for _, cs := range list {
		values = append(values, bbdcBuildJSON(cs))
	}
	writeJSON(w, http.StatusOK, bbdcPage(r, 25, 1000, values))
}

func (s *Server) bbdcLegacyCreate(w http.ResponseWriter, r *http.Request, _ principal) {
	if !bbdcVersionOK(r) {
		writeBBDCError(w, http.StatusNotFound, "Not Found", "", nil)
		return
	}
	var body struct {
		Key         string `json:"key"`
		State       string `json:"state"`
		URL         string `json:"url"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !decodeBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	commit := r.PathValue("commit")
	switch {
	case !fullSHARe.MatchString(commit):
		writeBBDCError(w, http.StatusBadRequest, "The commit ID must be a full 40-character SHA-1.", bbdcExValidation, map[string]any{"context": "commit"})
		return
	case body.Key == "":
		writeBBDCError(w, http.StatusBadRequest, "The key is required.", bbdcExValidation, map[string]any{"context": "key"})
		return
	case !slices.Contains(bbdcLegacyBuildStates, body.State):
		writeBBDCError(w, http.StatusBadRequest, fmt.Sprintf("The state %q is not valid.", body.State), bbdcExValidation, map[string]any{"context": "state"})
		return
	}
	sha := strings.ToLower(commit)
	var targets []*repo
	for _, rp := range s.sortedRepos() {
		if rp.provider != BitbucketDataCenter {
			continue
		}
		if resolved, ok := resolveCommit(r.Context(), rp.dir, sha); ok && resolved == sha {
			targets = append(targets, rp)
		}
	}
	s.mu.Lock()
	for _, rp := range targets {
		var cs *commitStatus
		for _, existing := range s.statusesForLocked(rp, sha) {
			if existing.legacy && existing.context == body.Key {
				cs = existing
			}
		}
		if cs == nil {
			cs = s.addStatusLocked(&commitStatus{repoID: rp.id, sha: sha, context: body.Key, legacy: true})
		} else {
			cs.updatedAt = s.now()
		}
		cs.state = body.State
		cs.targetURL = body.URL
		cs.name = body.Name
		cs.description = body.Description
	}
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

func (s *Server) bbdcLegacyList(w http.ResponseWriter, r *http.Request, _ principal) {
	if !bbdcVersionOK(r) {
		writeBBDCError(w, http.StatusNotFound, "Not Found", "", nil)
		return
	}
	sha := strings.ToLower(r.PathValue("commit"))
	s.mu.Lock()
	latest := map[string]commitStatus{}
	for _, cs := range s.statuses {
		if !cs.legacy || !strings.EqualFold(cs.sha, sha) {
			continue
		}
		if cur, ok := latest[cs.context]; !ok || !cs.updatedAt.Before(cur.updatedAt) {
			latest[cs.context] = *cs
		}
	}
	s.mu.Unlock()
	list := make([]commitStatus, 0, len(latest))
	for _, cs := range latest {
		list = append(list, cs)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
	values := make([]any, 0, len(list))
	for _, cs := range list {
		values = append(values, bbdcBuildJSON(cs))
	}
	writeJSON(w, http.StatusOK, bbdcPage(r, 25, 1000, values))
}
