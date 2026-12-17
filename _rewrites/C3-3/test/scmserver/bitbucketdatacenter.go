package scmserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Bitbucket Data Center exception names.
const (
	bbdcNoSuchRepo        = "com.atlassian.bitbucket.repository.NoSuchRepositoryException"
	bbdcNoSuchPR          = "com.atlassian.bitbucket.pull.NoSuchPullRequestException"
	bbdcNoSuchCommit      = "com.atlassian.bitbucket.commit.NoSuchCommitException"
	bbdcNoSuchBranch      = "com.atlassian.bitbucket.repository.NoSuchBranchException"
	bbdcOutOfDate         = "com.atlassian.bitbucket.pull.PullRequestOutOfDateException"
	bbdcIllegalState      = "com.atlassian.bitbucket.pull.IllegalPullRequestStateException"
	bbdcVetoed            = "com.atlassian.bitbucket.pull.PullRequestMergeVetoedException"
	bbdcDuplicate         = "com.atlassian.bitbucket.pull.DuplicatePullRequestException"
	bbdcEmpty             = "com.atlassian.bitbucket.pull.EmptyPullRequestException"
	bbdcInvalidTarget     = "com.atlassian.bitbucket.pull.InvalidPullRequestTargetException"
	bbdcValidation        = "com.atlassian.bitbucket.validation.ArgumentValidationException"
	bbdcStrategyDisabled  = "com.atlassian.bitbucket.scm.MergeStrategyDisabledException"
	bbdcStrategyInvalid   = "com.atlassian.bitbucket.scm.InvalidMergeStrategyException"
	bbdcAutoMergeDisabled = "com.atlassian.bitbucket.pull.automerge.AutoMergeDisabledException"
)

var fullSHARe = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// registerBBDC registers the Bitbucket Data Center REST routes (B-BBDC).
func (s *Server) registerBBDC(mux *http.ServeMux) {
	p := BitbucketDataCenter
	for _, v := range []string{"1.0", "latest"} {
		repoBase := "/rest/api/" + v + "/projects/{project}/repos/{slug}"
		s.handle(mux, p, "GET "+repoBase, s.bbdcRepoHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
			writeJSON(w, http.StatusOK, bbdcRepoJSON(rp, requestBase(r)))
		}))
		s.handle(mux, p, "GET "+repoBase+"/pull-requests", s.bbdcRepoHandler(s.bbdcListPRs))
		s.handle(mux, p, "POST "+repoBase+"/pull-requests", s.bbdcRepoHandler(s.bbdcCreatePR))
		s.handle(mux, p, "GET "+repoBase+"/pull-requests/{id}", s.bbdcPRHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
			s.bbdcWritePR(w, r, http.StatusOK, pr)
		}))
		s.handle(mux, p, "PUT "+repoBase+"/pull-requests/{id}", s.bbdcPRHandler(s.bbdcUpdatePR))
		s.handle(mux, p, "POST "+repoBase+"/pull-requests/{id}/decline", s.bbdcPRHandler(s.bbdcDecline))
		s.handle(mux, p, "POST "+repoBase+"/pull-requests/{id}/reopen", s.bbdcPRHandler(s.bbdcReopen))
		s.handle(mux, p, "GET "+repoBase+"/pull-requests/{id}/merge", s.bbdcPRHandler(s.bbdcCanMerge))
		s.handle(mux, p, "POST "+repoBase+"/pull-requests/{id}/merge", s.bbdcPRHandler(s.bbdcMerge))
		s.handle(mux, p, "GET "+repoBase+"/pull-requests/{id}/activities", s.bbdcPRHandler(s.bbdcActivities))
		s.handle(mux, p, "POST "+repoBase+"/commits/{commit}/builds", s.bbdcRepoHandler(s.bbdcCreateBuild))
		s.handle(mux, p, "GET "+repoBase+"/commits/{commit}/builds", s.bbdcRepoHandler(s.bbdcListBuilds))
		s.handle(mux, p, "POST /rest/build-status/"+v+"/commits/{commit}", s.bbdcLegacyCreate)
		s.handle(mux, p, "GET /rest/build-status/"+v+"/commits/{commit}", s.bbdcLegacyList)
	}
}

func (s *Server) bbdcRepoHandler(h func(http.ResponseWriter, *http.Request, *principal, *repo)) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, pr *principal) {
		key, slug := r.PathValue("project"), r.PathValue("slug")
		rp := s.findRepo(BitbucketDataCenter, key, "", slug)
		if rp == nil {
			writeBBDCError(w, http.StatusNotFound, "Repository "+key+"/"+slug+" does not exist.", bbdcNoSuchRepo, nil)
			return
		}
		h(w, r, pr, rp)
	}
}

func (s *Server) bbdcPRHandler(h func(http.ResponseWriter, *http.Request, *principal, *pullRequest)) authedHandler {
	return s.bbdcRepoHandler(func(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
		id := r.PathValue("id")
		n, err := strconv.Atoi(id)
		var pr *pullRequest
		if err == nil {
			s.mu.Lock()
			pr = s.prByNumberLocked(rp, n)
			s.mu.Unlock()
		}
		if pr == nil {
			writeBBDCError(w, http.StatusNotFound, "Pull request "+id+" does not exist in "+rp.fullName()+".", bbdcNoSuchPR, nil)
			return
		}
		h(w, r, p, pr)
	})
}

// ---- JSON ----

// bbdcUser renders a Bitbucket Data Center user.
func bbdcUser(name string) obj {
	return obj{
		"name": name, "emailAddress": name + "@users.noreply.bitbucketdatacenter.test", "id": stableUserID("user:" + name),
		"displayName": name, "active": true, "slug": strings.ToLower(name), "type": "NORMAL",
	}
}

func bbdcProjectJSON(r *repo) obj {
	return obj{"key": r.owner, "id": stableUserID("project:" + strings.ToUpper(r.owner)), "name": r.owner, "type": "NORMAL"}
}

// bbdcRepoJSON renders a Bitbucket Data Center repository.
func bbdcRepoJSON(r *repo, base string) obj {
	return obj{
		"id":            r.id,
		"slug":          r.name,
		"name":          r.name,
		"scmId":         "git",
		"state":         "AVAILABLE",
		"statusMessage": "Available",
		"forkable":      true,
		"public":        false,
		"project":       bbdcProjectJSON(r),
		"links": obj{
			"clone": []obj{{"href": base + "/scm/" + r.owner + "/" + r.name + ".git", "name": "http"}},
			"self":  []obj{{"href": base + "/projects/" + r.owner + "/repos/" + r.name + "/browse"}},
		},
	}
}

func bbdcRef(r *repo, branch, sha, base string) obj {
	return obj{
		"id":           "refs/heads/" + branch,
		"displayId":    branch,
		"latestCommit": sha,
		"type":         "BRANCH",
		"repository":   bbdcRepoJSON(r, base),
	}
}

func bbdcState(pr *pullRequest) string {
	switch pr.state {
	case stateClosed:
		return "DECLINED"
	case stateMerged:
		return "MERGED"
	}
	return "OPEN"
}

// bbdcPullLocked renders a Bitbucket Data Center pull request (B-BBDC4). Callers hold s.mu.
func (s *Server) bbdcPullLocked(pr *pullRequest, base string) obj {
	r := pr.repo
	out := obj{
		"id":           pr.number,
		"version":      pr.version,
		"title":        pr.title,
		"state":        bbdcState(pr),
		"open":         pr.state == stateOpen,
		"closed":       pr.state != stateOpen,
		"locked":       false,
		"createdDate":  pr.createdAt.UnixMilli(),
		"updatedDate":  pr.updatedAt.UnixMilli(),
		"author":       obj{"user": bbdcUser(pr.author), "role": "AUTHOR", "approved": false, "status": "UNAPPROVED"},
		"reviewers":    []obj{},
		"participants": []obj{},
		"fromRef":      bbdcRef(r, pr.source, pr.headSHA, base),
		"toRef":        bbdcRef(r, pr.target, pr.baseSHA, base),
		"links": obj{"self": []obj{{
			"href": base + "/projects/" + r.owner + "/repos/" + r.name + "/pull-requests/" + strconv.Itoa(pr.number),
		}}},
	}
	if pr.body != "" {
		out["description"] = pr.body
	}
	if pr.closedAt != nil && pr.state != stateOpen {
		out["closedDate"] = pr.closedAt.UnixMilli()
	}
	props := obj{}
	if pr.state == stateOpen {
		outcome := "CLEAN"
		switch {
		case !pr.mergeabilityKnown(s.now()):
			outcome = "UNKNOWN"
		case pr.conflicts:
			outcome = "CONFLICTED"
		}
		props["mergeResult"] = obj{"outcome": outcome, "current": true}
	}
	if pr.state == stateMerged && !pr.squashed && pr.mergeCommitSHA != "" {
		props["mergeCommit"] = obj{"id": pr.mergeCommitSHA, "displayId": shortSHA(pr.mergeCommitSHA, 11)}
	}
	out["properties"] = props
	return out
}

func (s *Server) bbdcWritePR(w http.ResponseWriter, r *http.Request, status int, pr *pullRequest) {
	s.mu.Lock()
	out := s.bbdcPullLocked(pr, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// bbdcPage renders a Bitbucket Data Center page envelope.
func bbdcPage[T any](r *http.Request, items []T, def, maxLimit int) (page []T, envelope obj) {
	q := r.URL.Query()
	start, _ := strconv.Atoi(q.Get("start"))
	start = max(start, 0)
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 {
		limit = def
	}
	limit = min(limit, maxLimit)
	end := min(start+limit, len(items))
	if start < len(items) {
		page = items[start:end]
	}
	last := end >= len(items)
	envelope = obj{"size": len(page), "limit": limit, "isLastPage": last, "start": start}
	if !last {
		envelope["nextPageStart"] = end
	}
	return page, envelope
}

// ---- pull requests ----

func shortBranch(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }

func (s *Server) bbdcListPRs(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	q := r.URL.Query()
	state := strings.ToUpper(q.Get("state"))
	if state == "" {
		state = "OPEN"
	}
	direction := strings.ToUpper(q.Get("direction"))
	if direction == "" {
		direction = "INCOMING"
	}
	at := shortBranch(q.Get("at"))
	oldest := strings.EqualFold(q.Get("order"), "OLDEST")
	base := requestBase(r)
	s.mu.Lock()
	list := s.listablePRsLocked(rp)
	if !oldest {
		list = reverse(list)
	}
	var matched []*pullRequest
	for _, pr := range list {
		if state != "ALL" && bbdcState(pr) != state {
			continue
		}
		if at != "" {
			if direction == "OUTGOING" && pr.source != at {
				continue
			}
			if direction == "INCOMING" && pr.target != at {
				continue
			}
		}
		matched = append(matched, pr)
	}
	page, env := bbdcPage(r, matched, 25, 1000)
	values := make([]obj, 0, len(page))
	for _, pr := range page {
		values = append(values, s.bbdcPullLocked(pr, base))
	}
	s.mu.Unlock()
	env["values"] = values
	writeJSON(w, http.StatusOK, env)
}

type bbdcRefBody struct {
	ID string `json:"id"`
}

func (s *Server) bbdcCreatePR(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body struct {
		Title       string       `json:"title"`
		Description string       `json:"description"`
		FromRef     *bbdcRefBody `json:"fromRef"`
		ToRef       *bbdcRefBody `json:"toRef"`
	}
	if !decodeProviderBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	if strings.TrimSpace(body.Title) == "" {
		writeBBDCError(w, http.StatusBadRequest, "A title is required when creating a pull request.", bbdcValidation, nil)
		return
	}
	var source, target string
	if body.FromRef != nil {
		source = shortBranch(body.FromRef.ID)
	}
	if body.ToRef != nil {
		target = shortBranch(body.ToRef.ID)
	}
	headSHA := s.branchSHA(rp.dir, source)
	if source == "" || headSHA == "" {
		writeBBDCError(w, http.StatusNotFound, "Repository ref 'refs/heads/"+source+"' does not exist in "+rp.fullName()+".", bbdcNoSuchBranch, nil)
		return
	}
	baseSHA := s.branchSHA(rp.dir, target)
	if target == "" || baseSHA == "" {
		writeBBDCError(w, http.StatusNotFound, "Repository ref 'refs/heads/"+target+"' does not exist in "+rp.fullName()+".", bbdcNoSuchBranch, nil)
		return
	}
	if source == target {
		writeBBDCError(w, http.StatusConflict, "You cannot create a pull request with the same source and target branch.", bbdcInvalidTarget, nil)
		return
	}
	s.mu.Lock()
	if existing := s.openPRForLocked(rp, source, target); existing != nil {
		ex := s.bbdcPullLocked(existing, requestBase(r))
		s.mu.Unlock()
		writeBBDCError(w, http.StatusConflict, "Only one pull request may be open for a given source and target branch",
			bbdcDuplicate, obj{"existingPullRequest": ex})
		return
	}
	s.mu.Unlock()
	if s.isAncestor(rp.dir, headSHA, baseSHA) {
		writeBBDCError(w, http.StatusConflict, "Pull request cannot be created because the source branch has no changes to merge into the target branch.", bbdcEmpty, nil)
		return
	}
	pr, err := s.createPR(rp, p.name, body.Title, body.Description, source, target, nil)
	if err != nil {
		var dup *duplicatePRError
		if errors.As(err, &dup) {
			s.mu.Lock()
			ex := s.bbdcPullLocked(dup.existing, requestBase(r))
			s.mu.Unlock()
			writeBBDCError(w, http.StatusConflict, "Only one pull request may be open for a given source and target branch",
				bbdcDuplicate, obj{"existingPullRequest": ex})
			return
		}
		writeBBDCError(w, http.StatusInternalServerError, err.Error(), "", nil)
		return
	}
	s.bbdcWritePR(w, r, http.StatusCreated, pr)
}

// bbdcVersion reads the expected version from a JSON "version" field or the ?version= query parameter.
func bbdcVersion(r *http.Request, raw map[string]json.RawMessage) (int, bool) {
	if v, ok := raw["version"]; ok {
		var n int
		if err := json.Unmarshal(v, &n); err == nil {
			return n, true
		}
		var str string
		if err := json.Unmarshal(v, &str); err == nil {
			if n, err := strconv.Atoi(str); err == nil {
				return n, true
			}
		}
	}
	if v := r.URL.Query().Get("version"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n, true
		}
	}
	return 0, false
}

// bbdcCheckVersion writes the out-of-date error and returns false when expected does not match. Callers hold s.mu.
func (s *Server) bbdcCheckVersionLocked(w http.ResponseWriter, r *http.Request, pr *pullRequest, expected int) bool {
	if expected == pr.version {
		return true
	}
	writeBBDCError(w, http.StatusConflict,
		"You are attempting to modify a pull request based on out-of-date information.", bbdcOutOfDate,
		obj{"currentVersion": pr.version, "expectedVersion": expected, "pullRequest": s.bbdcPullLocked(pr, requestBase(r))})
	return false
}

func (s *Server) bbdcReadRaw(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, []byte, bool) {
	data, err := readBody(r)
	if err != nil {
		writeBBDCError(w, http.StatusBadRequest, err.Error(), "", nil)
		return nil, nil, false
	}
	raw := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &raw); err != nil {
			writeBBDCError(w, http.StatusBadRequest, "Problems parsing JSON: "+err.Error(), "", nil)
			return nil, nil, false
		}
	}
	return raw, data, true
}

func (s *Server) bbdcUpdatePR(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	raw, data, ok := s.bbdcReadRaw(w, r)
	if !ok {
		return
	}
	var body struct {
		Title       *string      `json:"title"`
		Description *string      `json:"description"`
		ToRef       *bbdcRefBody `json:"toRef"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(data, &body)
	}
	expected, hasVersion := bbdcVersion(r, raw)
	if !hasVersion {
		writeBBDCError(w, http.StatusBadRequest, "The pull request version is required.", bbdcValidation, nil)
		return
	}
	target := ""
	if body.ToRef != nil {
		target = shortBranch(body.ToRef.ID)
	}
	if target != "" && s.branchSHA(pr.repo.dir, target) == "" {
		writeBBDCError(w, http.StatusNotFound, "Repository ref 'refs/heads/"+target+"' does not exist.", bbdcNoSuchBranch, nil)
		return
	}
	s.mu.Lock()
	if !s.bbdcCheckVersionLocked(w, r, pr, expected) {
		s.mu.Unlock()
		return
	}
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
	}
	if body.Description != nil {
		pr.body = *body.Description
	}
	pr.version++
	pr.updatedAt = s.now()
	retarget := target != "" && target != pr.target && pr.state == stateOpen
	s.mu.Unlock()
	if retarget {
		s.retarget(pr, target)
	}
	s.bbdcWritePR(w, r, http.StatusOK, pr)
}

func (s *Server) bbdcDecline(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	s.bbdcTransition(w, r, p, pr, true)
}

func (s *Server) bbdcReopen(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	s.bbdcTransition(w, r, p, pr, false)
}

// bbdcTransition declines or reopens a PR: version first, then state (B-BBDC1).
func (s *Server) bbdcTransition(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest, decline bool) {
	raw, _, ok := s.bbdcReadRaw(w, r)
	if !ok {
		return
	}
	expected, hasVersion := bbdcVersion(r, raw)
	s.mu.Lock()
	if hasVersion && !s.bbdcCheckVersionLocked(w, r, pr, expected) {
		s.mu.Unlock()
		return
	}
	state := pr.state
	s.mu.Unlock()
	if decline {
		if state != stateOpen {
			writeBBDCError(w, http.StatusConflict, "Pull request "+strconv.Itoa(pr.number)+" cannot be declined because it is "+strings.ToLower(bbdcStateOf(state))+".", bbdcIllegalState, nil)
			return
		}
		_ = s.closePR(pr, p.name)
	} else {
		if state != stateClosed {
			writeBBDCError(w, http.StatusConflict, "Pull request "+strconv.Itoa(pr.number)+" cannot be reopened because it is "+strings.ToLower(bbdcStateOf(state))+".", bbdcIllegalState, nil)
			return
		}
		if err := s.reopenPR(pr, p.name); err != nil {
			writeBBDCError(w, http.StatusConflict, err.Error(), bbdcDuplicate, nil)
			return
		}
	}
	s.bbdcWritePR(w, r, http.StatusOK, pr)
}

func bbdcStateOf(state string) string {
	switch state {
	case stateClosed:
		return "DECLINED"
	case stateMerged:
		return "MERGED"
	}
	return "OPEN"
}

// bbdcVetoesLocked returns the merge vetoes of pr. Callers hold s.mu.
func (s *Server) bbdcVetoesLocked(pr *pullRequest) (vetoes []obj, conflicted bool) {
	if pr.conflicts {
		conflicted = true
		vetoes = append(vetoes, obj{
			"summaryMessage":  "Merge conflicts",
			"detailedMessage": "The pull request has conflicts that must be resolved before it can be merged.",
		})
	}
	if missing, _ := s.requiredReportLocked(pr); len(missing) > 0 {
		vetoes = append(vetoes, obj{
			"summaryMessage":  "Not all required builds are successful yet",
			"detailedMessage": "Required builds without a successful build on the latest commit: " + strings.Join(missing, ", "),
		})
	}
	return vetoes, conflicted
}

func (s *Server) bbdcCanMerge(w http.ResponseWriter, _ *http.Request, _ *principal, pr *pullRequest) {
	s.mu.Lock()
	if pr.state != stateOpen {
		state := pr.state
		s.mu.Unlock()
		writeBBDCError(w, http.StatusConflict, "Pull request "+strconv.Itoa(pr.number)+" is "+strings.ToLower(bbdcStateOf(state))+".", bbdcIllegalState, nil)
		return
	}
	vetoes, conflicted := s.bbdcVetoesLocked(pr)
	outcome := "CLEAN"
	switch {
	case !pr.mergeabilityKnown(s.now()):
		outcome = "UNKNOWN"
	case conflicted:
		outcome = "CONFLICTED"
	}
	s.mu.Unlock()
	if vetoes == nil {
		vetoes = []obj{}
	}
	writeJSON(w, http.StatusOK, obj{"canMerge": len(vetoes) == 0, "conflicted": conflicted, "outcome": outcome, "vetoes": vetoes})
}

// truthy reports whether a raw JSON value or query value is true (bool or string).
func truthy(raw json.RawMessage, query string) (value, present bool) {
	if len(raw) > 0 {
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			return b, true
		}
		var str string
		if err := json.Unmarshal(raw, &str); err == nil {
			return strings.EqualFold(str, "true"), true
		}
	}
	if query != "" {
		return strings.EqualFold(query, "true"), true
	}
	return false, false
}

func (s *Server) bbdcMerge(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	raw, _, ok := s.bbdcReadRaw(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if auto, _ := truthy(raw["autoMerge"], q.Get("autoMerge")); auto {
		writeBBDCError(w, http.StatusForbidden, "Auto-merge is not enabled for this repository.", bbdcAutoMergeDisabled, nil)
		return
	}
	strategy := q.Get("strategyId")
	if v, ok := raw["strategyId"]; ok {
		_ = json.Unmarshal(v, &strategy)
	}
	squash := false
	switch strategy {
	case "", "no-ff":
	case "squash":
		squash = true
	case "ff", "ff-only", "rebase-no-ff", "rebase-ff-only", "squash-ff-only":
		writeBBDCError(w, http.StatusBadRequest, "The merge strategy \""+strategy+"\" is not enabled.", bbdcStrategyDisabled, nil)
		return
	default:
		writeBBDCError(w, http.StatusBadRequest, "\""+strategy+"\" is not a valid merge strategy.", bbdcStrategyInvalid, nil)
		return
	}
	message := q.Get("message")
	if v, ok := raw["message"]; ok {
		_ = json.Unmarshal(v, &message)
	}
	autoSubject := true
	if v, present := truthy(raw["autoSubject"], q.Get("autoSubject")); present {
		autoSubject = v
	}
	expected, hasVersion := bbdcVersion(r, raw)
	s.mu.Lock()
	if hasVersion && !s.bbdcCheckVersionLocked(w, r, pr, expected) {
		s.mu.Unlock()
		return
	}
	state := pr.state
	s.mu.Unlock()
	if state != stateOpen {
		writeBBDCError(w, http.StatusConflict,
			"Pull request "+strconv.Itoa(pr.number)+" cannot be merged because it is "+strings.ToLower(bbdcStateOf(state))+".",
			bbdcIllegalState, nil)
		return
	}
	s.refresh(pr)
	s.mu.Lock()
	vetoes, conflicted := s.bbdcVetoesLocked(pr)
	mergeMsg, _ := defaultMergeMessages(pr, message)
	s.mu.Unlock()
	if len(vetoes) > 0 {
		writeBBDCError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcVetoed,
			obj{"conflicted": conflicted, "vetoes": vetoes})
		return
	}
	if !autoSubject && message != "" {
		mergeMsg = message
	}
	if err := s.landMerge(pr, mergeOptions{author: p.name, mergeMsg: mergeMsg, squashMsg: mergeMsg, squash: squash}); err != nil {
		switch {
		case errors.Is(err, errMergeConflict):
			writeBBDCError(w, http.StatusConflict, "Merging the pull request has been vetoed.", bbdcVetoed,
				obj{"conflicted": true, "vetoes": []obj{{"summaryMessage": "Merge conflicts", "detailedMessage": "The pull request has conflicts."}}})
		case errors.Is(err, errNotOpen):
			writeBBDCError(w, http.StatusConflict, "Pull request "+strconv.Itoa(pr.number)+" cannot be merged because it is not open.", bbdcIllegalState, nil)
		default:
			writeBBDCError(w, http.StatusConflict, err.Error(), "", nil)
		}
		return
	}
	s.bbdcWritePR(w, r, http.StatusOK, pr)
}

func (s *Server) bbdcActivities(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	s.mu.Lock()
	var list []obj
	switch pr.state {
	case stateMerged:
		act := obj{"id": pr.id*10 + 2, "action": "MERGED", "user": bbdcUser(pr.author),
			"commit": obj{"id": pr.mergeCommitSHA, "displayId": shortSHA(pr.mergeCommitSHA, 11)}}
		if pr.mergedAt != nil {
			act["createdDate"] = pr.mergedAt.UnixMilli()
		}
		list = append(list, act)
	case stateClosed:
		act := obj{"id": pr.id*10 + 1, "action": "DECLINED", "user": bbdcUser(pr.author)}
		if pr.closedAt != nil {
			act["createdDate"] = pr.closedAt.UnixMilli()
		}
		list = append(list, act)
	}
	list = append(list, obj{"id": pr.id * 10, "action": "OPENED", "user": bbdcUser(pr.author), "createdDate": pr.createdAt.UnixMilli()})
	s.mu.Unlock()
	page, env := bbdcPage(r, list, 25, 1000)
	if page == nil {
		page = []obj{}
	}
	env["values"] = page
	writeJSON(w, http.StatusOK, env)
}

// ---- builds (B-BBDC3) ----

func bbdcBuildJSON(cs *commitStatus) obj {
	out := obj{
		"key":         cs.context,
		"state":       cs.state,
		"url":         cs.targetURL,
		"name":        cs.name,
		"description": cs.description,
		"createdDate": cs.createdAt.UnixMilli(),
		"updatedDate": cs.updatedAt.UnixMilli(),
		"dateAdded":   cs.updatedAt.UnixMilli(),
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
	if cs.duration != 0 {
		out["duration"] = cs.duration
	}
	if cs.testResults != nil {
		out["testResults"] = cs.testResults
	}
	return out
}

func bbdcTooLong(w http.ResponseWriter, field string, limit int) {
	writeBBDCError(w, http.StatusBadRequest, field+" must be no more than "+strconv.Itoa(limit)+" characters.", bbdcValidation, nil)
}

func (s *Server) bbdcCreateBuild(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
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
	if !decodeProviderBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	switch {
	case body.Key == "":
		writeBBDCError(w, http.StatusBadRequest, "key is required.", bbdcValidation, nil)
		return
	case body.URL == "":
		writeBBDCError(w, http.StatusBadRequest, "url is required.", bbdcValidation, nil)
		return
	case len(body.Key) > 255:
		bbdcTooLong(w, "key", 255)
		return
	case len(body.Name) > 255:
		bbdcTooLong(w, "name", 255)
		return
	case len(body.Description) > 255:
		bbdcTooLong(w, "description", 255)
		return
	case len(body.BuildNumber) > 255:
		bbdcTooLong(w, "buildNumber", 255)
		return
	case len(body.Ref) > 255:
		bbdcTooLong(w, "ref", 255)
		return
	case len(body.URL) > 450:
		bbdcTooLong(w, "url", 450)
		return
	case len(body.Parent) > 1024:
		bbdcTooLong(w, "parent", 1024)
		return
	case body.Ref != "" && !strings.HasPrefix(body.Ref, "refs/"):
		writeBBDCError(w, http.StatusBadRequest, "ref must be a fully qualified ref starting with refs/.", bbdcValidation, nil)
		return
	}
	switch body.State {
	case "SUCCESSFUL", "FAILED", "INPROGRESS", "CANCELLED", "UNKNOWN":
	default:
		writeBBDCError(w, http.StatusBadRequest, "state must be one of SUCCESSFUL, FAILED, INPROGRESS, CANCELLED, UNKNOWN.", bbdcValidation, nil)
		return
	}
	commit := r.PathValue("commit")
	sha := s.resolveCommit(rp.dir, commit)
	if sha == "" {
		writeBBDCError(w, http.StatusNotFound, "Commit '"+commit+"' does not exist in repository '"+rp.name+"'.", bbdcNoSuchCommit, nil)
		return
	}
	var testResults any
	if len(body.TestResults) > 0 && string(body.TestResults) != "null" {
		_ = json.Unmarshal(body.TestResults, &testResults)
	}
	now := s.now()
	s.mu.Lock()
	cs := s.latestStatusLocked(rp.id, sha, body.Key, func(c *commitStatus) bool { return !c.legacy })
	if cs == nil {
		cs = &commitStatus{repoID: rp.id, sha: sha, context: body.Key, author: p.name}
		s.addStatusLocked(cs)
	}
	cs.state = body.State
	cs.targetURL = body.URL
	cs.name = body.Name
	cs.description = body.Description
	cs.parent = body.Parent
	cs.ref = body.Ref
	cs.buildNumber = body.BuildNumber
	cs.duration = body.Duration
	cs.testResults = testResults
	cs.updatedAt = now
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

func (s *Server) bbdcListBuilds(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	sha := s.resolveCommit(rp.dir, r.PathValue("commit"))
	s.mu.Lock()
	var list []*commitStatus
	if sha != "" {
		for _, cs := range reverse(s.statusesLocked(rp.id, sha)) {
			if !cs.legacy {
				list = append(list, cs)
			}
		}
	}
	page, env := bbdcPage(r, list, 25, 1000)
	values := make([]obj, 0, len(page))
	for _, cs := range page {
		values = append(values, bbdcBuildJSON(cs))
	}
	s.mu.Unlock()
	env["values"] = values
	writeJSON(w, http.StatusOK, env)
}

func (s *Server) bbdcLegacyCreate(w http.ResponseWriter, r *http.Request, p *principal) {
	var body struct {
		Key         string `json:"key"`
		State       string `json:"state"`
		URL         string `json:"url"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !decodeProviderBody(w, r, BitbucketDataCenter, &body) {
		return
	}
	switch body.State {
	case "SUCCESSFUL", "FAILED", "INPROGRESS":
	default:
		writeBBDCError(w, http.StatusBadRequest, "state must be one of SUCCESSFUL, FAILED, INPROGRESS.", bbdcValidation, nil)
		return
	}
	if body.Key == "" || body.URL == "" {
		writeBBDCError(w, http.StatusBadRequest, "key and url are required.", bbdcValidation, nil)
		return
	}
	commit := r.PathValue("commit")
	if !fullSHARe.MatchString(commit) {
		writeBBDCError(w, http.StatusBadRequest, "The commit ID must be a full 40-character SHA-1.", bbdcValidation, nil)
		return
	}
	sha := strings.ToLower(commit)
	s.mu.Lock()
	var repos []*repo
	for _, rp := range s.reposSortedLocked() {
		if rp.provider == BitbucketDataCenter {
			repos = append(repos, rp)
		}
	}
	s.mu.Unlock()
	var containing []*repo
	for _, rp := range repos {
		if s.resolveCommit(rp.dir, sha) == sha {
			containing = append(containing, rp)
		}
	}
	now := s.now()
	s.mu.Lock()
	for _, rp := range containing {
		cs := s.latestStatusLocked(rp.id, sha, body.Key, func(c *commitStatus) bool { return c.legacy })
		if cs == nil {
			cs = &commitStatus{repoID: rp.id, sha: sha, context: body.Key, author: p.name, legacy: true}
			s.addStatusLocked(cs)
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

func (s *Server) bbdcLegacyList(w http.ResponseWriter, r *http.Request, _ *principal) {
	sha := strings.ToLower(r.PathValue("commit"))
	s.mu.Lock()
	seen := map[string]bool{}
	var list []*commitStatus
	for _, cs := range reverse(s.statusesLocked(0, sha)) {
		rp := s.repos[cs.repoID]
		if rp == nil || rp.provider != BitbucketDataCenter || !cs.legacy || seen[cs.context] {
			continue
		}
		seen[cs.context] = true
		list = append(list, cs)
	}
	page, env := bbdcPage(r, list, 25, 1000)
	values := make([]obj, 0, len(page))
	for _, cs := range page {
		values = append(values, bbdcBuildJSON(cs))
	}
	s.mu.Unlock()
	env["values"] = values
	writeJSON(w, http.StatusOK, env)
}
