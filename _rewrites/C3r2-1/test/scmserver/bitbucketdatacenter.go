package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Bitbucket Data Center exception names.
const (
	bbdcExcNoSuchRepo     = "com.atlassian.bitbucket.repository.NoSuchRepositoryException"
	bbdcExcNoSuchPR       = "com.atlassian.bitbucket.pull.NoSuchPullRequestException"
	bbdcExcNoSuchBranch   = "com.atlassian.bitbucket.repository.NoSuchBranchException"
	bbdcExcInvalidTarget  = "com.atlassian.bitbucket.pull.InvalidPullRequestTargetException"
	bbdcExcDuplicate      = "com.atlassian.bitbucket.pull.DuplicatePullRequestException"
	bbdcExcEmpty          = "com.atlassian.bitbucket.pull.EmptyPullRequestException"
	bbdcExcOutOfDate      = "com.atlassian.bitbucket.pull.PullRequestOutOfDateException"
	bbdcExcIllegalState   = "com.atlassian.bitbucket.pull.IllegalPullRequestStateException"
	bbdcExcVetoed         = "com.atlassian.bitbucket.pull.PullRequestMergeVetoedException"
	bbdcExcValidation     = "com.atlassian.bitbucket.validation.ArgumentValidationException"
	bbdcVetoedMessage     = "Merging the pull request has been vetoed."
	bbdcArchivedMessage   = "The target repository is archived."
	bbdcRequiredBuildsMsg = "Not all required builds are successful yet"
)

// bbdcError is a Bitbucket Data Center error response decided while holding a lock and written afterwards.
type bbdcError struct {
	status    int
	msg       string
	exception string
	extra     map[string]any
}

func (e *bbdcError) Error() string { return e.msg }

func (c *reqCtx) bbdcFail(e *bbdcError) {
	writeBBDCError(c.w, e.status, e.msg, e.exception, e.extra)
}

// bbdcWriteErr writes err when it is a *bbdcError and reports whether it was one.
func (c *reqCtx) bbdcWriteErr(err error) bool {
	if e, ok := errors.AsType[*bbdcError](err); ok {
		c.bbdcFail(e)
		return true
	}
	return false
}

// bbdcRoutes registers the Bitbucket Data Center REST API (B-BBDC1).
func (s *Server) bbdcRoutes(rt *router) {
	for _, v := range []string{"1.0", "latest"} {
		base := "/rest/api/" + v + "/projects/{project}/repos/{slug}"
		rt.handle(http.MethodGet, base, s.bbdcGetRepo)
		rt.handle(http.MethodGet, base+"/pull-requests", s.bbdcListPRs)
		rt.handle(http.MethodPost, base+"/pull-requests", s.bbdcCreatePR)
		rt.handle(http.MethodGet, base+"/pull-requests/{id}", s.bbdcGetPR)
		rt.handle(http.MethodPut, base+"/pull-requests/{id}", s.bbdcUpdatePR)
		rt.handle(http.MethodPost, base+"/pull-requests/{id}/decline", s.bbdcDecline)
		rt.handle(http.MethodPost, base+"/pull-requests/{id}/reopen", s.bbdcReopen)
		rt.handle(http.MethodGet, base+"/pull-requests/{id}/merge", s.bbdcCanMerge)
		rt.handle(http.MethodPost, base+"/pull-requests/{id}/merge", s.bbdcMerge)
		rt.handle(http.MethodGet, base+"/pull-requests/{id}/activities", s.bbdcActivities)
		rt.handle(http.MethodPost, base+"/commits/{commit}/builds", s.bbdcPostBuild)
		rt.handle(http.MethodGet, base+"/commits/{commit}/builds", s.bbdcListBuilds)
		rt.handle(http.MethodPost, "/rest/build-status/"+v+"/commits/{commit}", s.bbdcPostLegacyBuild)
		rt.handle(http.MethodGet, "/rest/build-status/"+v+"/commits/{commit}", s.bbdcListLegacyBuilds)
	}
}

// ---- JSON ----

func bbdcMillis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func bbdcUserJSON(name string) map[string]any {
	return map[string]any{
		"name": name, "displayName": name, "slug": strings.ToLower(name), "emailAddress": name + "@example.com",
		"id": stableUserID("user:" + name), "type": "NORMAL", "active": true,
	}
}

func bbdcProjectJSON(r *repo) map[string]any {
	return map[string]any{"key": r.owner, "id": stableUserID("project:" + strings.ToUpper(r.owner)), "name": r.owner, "type": "NORMAL"}
}

// bbdcRepoJSON renders a repository (B-BBDC1).
func bbdcRepoJSON(base string, r *repo) map[string]any {
	browse := fmt.Sprintf("%s/projects/%s/repos/%s/browse", base, r.owner, r.name)
	return map[string]any{
		"id":            r.id,
		"slug":          r.name,
		"name":          r.name,
		"scmId":         "git",
		"state":         "AVAILABLE",
		"statusMessage": "Available",
		"forkable":      true,
		"public":        false,
		"archived":      r.archived,
		"project":       bbdcProjectJSON(r),
		"links": map[string]any{
			"clone": []any{map[string]any{"href": fmt.Sprintf("%s/scm/%s/%s.git", base, r.owner, r.name), "name": "http"}},
			"self":  []any{map[string]any{"href": browse}},
		},
	}
}

func bbdcState(state string) string {
	switch state {
	case stateMerged:
		return "MERGED"
	case stateClosed:
		return "DECLINED"
	default:
		return "OPEN"
	}
}

func bbdcRefJSON(base string, r *repo, branch, sha string) map[string]any {
	return map[string]any{
		"id":           "refs/heads/" + branch,
		"displayId":    branch,
		"latestCommit": sha,
		"type":         "BRANCH",
		"repository":   bbdcRepoJSON(base, r),
	}
}

func shortN(sha string, n int) string {
	if len(sha) > n {
		return sha[:n]
	}
	return sha
}

// bbdcPRJSONLocked renders a PR (B-BBDC4). Caller holds s.mu.
func (s *Server) bbdcPRJSONLocked(base string, pr *pullRequest) map[string]any {
	r := pr.repo
	out := map[string]any{
		"id":          pr.number,
		"version":     pr.version,
		"title":       pr.title,
		"state":       bbdcState(pr.state),
		"open":        pr.state == stateOpen,
		"closed":      pr.state != stateOpen,
		"locked":      false,
		"draft":       false,
		"createdDate": bbdcMillis(pr.createdAt),
		"updatedDate": bbdcMillis(pr.updatedAt),
		"fromRef":     bbdcRefJSON(base, r, pr.source, pr.headSHA),
		"toRef":       bbdcRefJSON(base, r, pr.target, pr.baseSHA),
		"author": map[string]any{
			"user": bbdcUserJSON(pr.author), "role": "AUTHOR", "approved": false, "status": "UNAPPROVED",
		},
		"reviewers":    []any{},
		"participants": []any{},
		"links": map[string]any{"self": []any{map[string]any{
			"href": fmt.Sprintf("%s/projects/%s/repos/%s/pull-requests/%d", base, r.owner, r.name, pr.number),
		}}},
	}
	if pr.body != "" {
		out["description"] = pr.body
	}
	if pr.closedAt != nil {
		out["closedDate"] = bbdcMillis(*pr.closedAt)
	}
	props := map[string]any{"resolvedTaskCount": 0, "openTaskCount": 0, "commentCount": 0}
	switch pr.state {
	case stateOpen:
		props["mergeResult"] = map[string]any{"outcome": bbdcOutcome(pr, s.now()), "current": true}
	case stateMerged:
		if !pr.squashed && pr.mergeCommitSHA != "" {
			props["mergeCommit"] = map[string]any{"id": pr.mergeCommitSHA, "displayId": shortN(pr.mergeCommitSHA, 11)}
		}
	}
	out["properties"] = props
	return out
}

func bbdcOutcome(pr *pullRequest, now time.Time) string {
	switch {
	case !pr.mergeabilityKnown(now):
		return "UNKNOWN"
	case pr.conflicts:
		return "CONFLICTED"
	default:
		return "CLEAN"
	}
}

// bbdcPage renders the paged envelope.
func bbdcPage(values []any, start, limit, total int) map[string]any {
	last := start+len(values) >= total
	out := map[string]any{
		"size": len(values), "limit": limit, "isLastPage": last, "start": start, "values": values,
	}
	if !last {
		out["nextPageStart"] = start + len(values)
	}
	return out
}

// bbdcPaging reads start and limit (default 25, max 1000).
func bbdcPaging(c *reqCtx) (start, limit int) {
	start, _ = strconv.Atoi(c.query("start"))
	if start < 0 {
		start = 0
	}
	limit, err := strconv.Atoi(c.query("limit"))
	if err != nil || limit <= 0 {
		limit = 25
	}
	if limit > 1000 {
		limit = 1000
	}
	return start, limit
}

func bbdcSlice[T any](items []T, start, limit int) []T {
	if start >= len(items) {
		return nil
	}
	end := min(start+limit, len(items))
	return items[start:end]
}

// ---- lookups ----

func (s *Server) bbdcRepo(c *reqCtx) (*repo, bool) {
	r := s.findRepo(BitbucketDataCenter, c.param("project"), "", c.param("slug"))
	if r == nil {
		c.bbdcFail(&bbdcError{status: http.StatusNotFound, exception: bbdcExcNoSuchRepo,
			msg: fmt.Sprintf("Repository %s/%s does not exist.", c.param("project"), c.param("slug"))})
		return nil, false
	}
	return r, true
}

func (s *Server) bbdcPR(c *reqCtx, r *repo) (*pullRequest, bool) {
	n, err := strconv.Atoi(c.param("id"))
	if err == nil {
		s.mu.Lock()
		pr := r.findPR(n)
		s.mu.Unlock()
		if pr != nil {
			return pr, true
		}
	}
	c.bbdcFail(&bbdcError{status: http.StatusNotFound, exception: bbdcExcNoSuchPR,
		msg: fmt.Sprintf("Pull request %s does not exist in %s/%s.", c.param("id"), c.param("project"), c.param("slug"))})
	return nil, false
}

func (s *Server) bbdcWritePR(c *reqCtx, status int, pr *pullRequest) {
	s.mu.Lock()
	body := s.bbdcPRJSONLocked(c.base(), pr)
	s.mu.Unlock()
	c.json(status, body)
}

// bbdcBranch strips refs/heads/ from a ref id.
func bbdcBranch(id string) string { return strings.TrimPrefix(id, "refs/heads/") }

// bbdcInt converts a JSON or query value to an int.
func bbdcInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	case json.Number:
		n, err := strconv.Atoi(x.String())
		return n, err == nil
	}
	return 0, false
}

// bbdcBool reports whether v is true (bool or string).
func bbdcBool(v any) (value, set bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		if err != nil {
			return false, false
		}
		return b, true
	}
	return false, false
}

// outOfDateLocked returns the out-of-date error for a version mismatch, or nil. Caller holds s.mu.
func (s *Server) bbdcOutOfDateLocked(base string, pr *pullRequest, expected int) error {
	if expected == pr.version {
		return nil
	}
	return &bbdcError{
		status: http.StatusConflict, exception: bbdcExcOutOfDate,
		msg: "You are attempting to modify a pull request based on out-of-date information.",
		extra: map[string]any{
			"currentVersion": pr.version, "expectedVersion": expected, "pullRequest": s.bbdcPRJSONLocked(base, pr),
		},
	}
}

func bbdcStateWord(state string) string { return strings.ToLower(bbdcState(state)) }

// ---- repository ----

func (s *Server) bbdcGetRepo(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	s.mu.Lock()
	body := bbdcRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, body)
}

// ---- pull requests ----

func (s *Server) bbdcListPRs(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	state := strings.ToUpper(c.query("state"))
	if state == "" {
		state = "OPEN"
	}
	direction := strings.ToUpper(c.query("direction"))
	if direction == "" {
		direction = "INCOMING"
	}
	at := bbdcBranch(c.query("at"))
	oldest := strings.EqualFold(c.query("order"), "OLDEST")
	start, limit := bbdcPaging(c)

	s.mu.Lock()
	now := s.now()
	var matched []*pullRequest
	for _, pr := range r.livePRs() {
		if pr.hidden(now) {
			continue
		}
		if state != "ALL" && bbdcState(pr.state) != state {
			continue
		}
		if at != "" {
			if direction == "OUTGOING" && pr.source != at {
				continue
			}
			if direction != "OUTGOING" && pr.target != at {
				continue
			}
		}
		matched = append(matched, pr)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if oldest {
			return matched[i].number < matched[j].number
		}
		return matched[i].number > matched[j].number
	})
	values := []any{}
	for _, pr := range bbdcSlice(matched, start, limit) {
		values = append(values, s.bbdcPRJSONLocked(c.base(), pr))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, bbdcPage(values, start, limit, len(matched)))
}

type bbdcRefBody struct {
	ID string `json:"id"`
}

func (s *Server) bbdcCreatePR(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	var body struct {
		Title       string       `json:"title"`
		Description string       `json:"description"`
		FromRef     *bbdcRefBody `json:"fromRef"`
		ToRef       *bbdcRefBody `json:"toRef"`
	}
	if !c.decode(&body) {
		return
	}
	if strings.TrimSpace(body.Title) == "" {
		c.bbdcFail(&bbdcError{status: http.StatusBadRequest, exception: bbdcExcValidation,
			msg: "A title is required.", extra: map[string]any{"context": "title"}})
		return
	}
	if body.FromRef == nil || body.FromRef.ID == "" || body.ToRef == nil || body.ToRef.ID == "" {
		c.bbdcFail(&bbdcError{status: http.StatusBadRequest, exception: bbdcExcValidation,
			msg: "fromRef and toRef are required."})
		return
	}
	source, target := bbdcBranch(body.FromRef.ID), bbdcBranch(body.ToRef.ID)
	base := c.base()
	pr, err := s.createPR(c.r.Context(), r, prCreate{
		title: body.Title, body: body.Description, source: source, target: target, author: c.principal.name,
		check: func(chk prCheck) error {
			switch {
			case r.archived:
				return &bbdcError{status: http.StatusConflict, msg: bbdcArchivedMessage}
			case !chk.headOK || !chk.baseOK:
				missing := source
				if chk.headOK {
					missing = target
				}
				return &bbdcError{status: http.StatusNotFound, exception: bbdcExcNoSuchBranch,
					msg: fmt.Sprintf("Repository \"%s\" of project with key \"%s\" has no branch \"%s\"", r.name, r.owner, missing)}
			case source == target:
				return &bbdcError{status: http.StatusConflict, exception: bbdcExcInvalidTarget,
					msg: "You are attempting to create a pull request for the same branch."}
			case chk.existing != nil:
				return &bbdcError{status: http.StatusConflict, exception: bbdcExcDuplicate,
					msg:   fmt.Sprintf("Only one pull request may be open for a given source and target branch (pull request %d).", chk.existing.number),
					extra: map[string]any{"existingPullRequest": s.bbdcPRJSONLocked(base, chk.existing)}}
			case chk.ancestor:
				return &bbdcError{status: http.StatusConflict, exception: bbdcExcEmpty,
					msg: fmt.Sprintf("Pull request cannot be created because %s is up to date with %s.", source, target)}
			}
			return nil
		},
	})
	if err != nil {
		if c.bbdcWriteErr(err) {
			return
		}
		if errors.Is(err, errNotFound) {
			c.bbdcFail(&bbdcError{status: http.StatusNotFound, exception: bbdcExcNoSuchRepo,
				msg: fmt.Sprintf("Repository %s/%s does not exist.", c.param("project"), c.param("slug"))})
			return
		}
		c.bbdcFail(&bbdcError{status: http.StatusNotFound, exception: bbdcExcNoSuchBranch, msg: err.Error()})
		return
	}
	s.bbdcWritePR(c, http.StatusCreated, pr)
}

func (s *Server) bbdcGetPR(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbdcPR(c, r)
	if !ok {
		return
	}
	s.bbdcWritePR(c, http.StatusOK, pr)
}

func (s *Server) bbdcUpdatePR(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbdcPR(c, r)
	if !ok {
		return
	}
	var body struct {
		Version     any          `json:"version"`
		Title       *string      `json:"title"`
		Description *string      `json:"description"`
		ToRef       *bbdcRefBody `json:"toRef"`
	}
	if !c.decode(&body) {
		return
	}
	version, ok := bbdcInt(body.Version)
	if !ok {
		c.bbdcFail(&bbdcError{status: http.StatusBadRequest, exception: bbdcExcValidation,
			msg: "The pull request version is required.", extra: map[string]any{"context": "version"}})
		return
	}
	ctx := c.r.Context()
	newTarget := ""
	if body.ToRef != nil && body.ToRef.ID != "" {
		newTarget = bbdcBranch(body.ToRef.ID)
		if _, exists := s.branchSHA(ctx, r.dir, newTarget); !exists {
			c.bbdcFail(&bbdcError{status: http.StatusNotFound, exception: bbdcExcNoSuchBranch,
				msg: fmt.Sprintf("Repository \"%s\" of project with key \"%s\" has no branch \"%s\"", r.name, r.owner, newTarget)})
			return
		}
	}
	s.mu.Lock()
	if err := s.bbdcOutOfDateLocked(c.base(), pr, version); err != nil {
		s.mu.Unlock()
		c.bbdcWriteErr(err)
		return
	}
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
	}
	if body.Description != nil {
		pr.body = *body.Description
	}
	retarget := false
	if newTarget != "" && newTarget != pr.target && pr.state == stateOpen {
		pr.target = newTarget
		retarget = true
	}
	pr.version++
	pr.updatedAt = s.now()
	s.mu.Unlock()
	if retarget {
		s.refresh(ctx, pr)
	}
	s.bbdcWritePR(c, http.StatusOK, pr)
}

// bbdcRequestedVersion reads the version from the JSON body or the version query parameter.
func (s *Server) bbdcRequestedVersion(c *reqCtx) (int, bool, bool) {
	var body map[string]any
	if !c.decode(&body) {
		return 0, false, false
	}
	if v, present := body["version"]; present && v != nil {
		n, ok := bbdcInt(v)
		return n, ok, true
	}
	if q := c.query("version"); q != "" {
		n, ok := bbdcInt(q)
		return n, ok, true
	}
	return 0, false, true
}

func (s *Server) bbdcDecline(c *reqCtx) {
	s.bbdcTransition(c, false)
}

func (s *Server) bbdcReopen(c *reqCtx) {
	s.bbdcTransition(c, true)
}

// bbdcTransition declines or reopens a PR.
func (s *Server) bbdcTransition(c *reqCtx, reopen bool) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbdcPR(c, r)
	if !ok {
		return
	}
	version, hasVersion, ok := s.bbdcRequestedVersion(c)
	if !ok {
		return
	}
	base := c.base()
	check := func() error {
		if reopen && r.archived {
			return &bbdcError{status: http.StatusConflict, msg: bbdcArchivedMessage}
		}
		if hasVersion {
			if err := s.bbdcOutOfDateLocked(base, pr, version); err != nil {
				return err
			}
		}
		want := stateOpen
		verb := "declined"
		if reopen {
			want, verb = stateClosed, "reopened"
		}
		if pr.deleted || pr.state != want {
			return &bbdcError{status: http.StatusConflict, exception: bbdcExcIllegalState,
				msg: fmt.Sprintf("Pull request %d cannot be %s because it is %s.", pr.number, verb, bbdcStateWord(pr.state))}
		}
		return nil
	}
	var err error
	if reopen {
		err = s.reopenPRChecked(c.r.Context(), pr, check)
	} else {
		err = s.closePRChecked(pr, check)
	}
	if err != nil {
		if !c.bbdcWriteErr(err) {
			c.bbdcFail(&bbdcError{status: http.StatusConflict, exception: bbdcExcIllegalState, msg: err.Error()})
		}
		return
	}
	s.bbdcWritePR(c, http.StatusOK, pr)
}

// ---- merging (B-BBDC2) ----

func bbdcMissingVeto(missing []string) map[string]any {
	return map[string]any{
		"summaryMessage":  bbdcRequiredBuildsMsg,
		"detailedMessage": "Required builds without a successful build on the latest commit: " + strings.Join(missing, ", "),
	}
}

func (s *Server) bbdcCanMerge(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbdcPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	if pr.state != stateOpen {
		e := &bbdcError{status: http.StatusConflict, exception: bbdcExcIllegalState,
			msg: fmt.Sprintf("Pull request %d cannot be merged because it is %s.", pr.number, bbdcStateWord(pr.state))}
		s.mu.Unlock()
		c.bbdcFail(e)
		return
	}
	outcome := bbdcOutcome(pr, s.now())
	vetoes := []any{}
	if missing := s.bbdcMissingLocked(pr); len(missing) > 0 {
		vetoes = append(vetoes, bbdcMissingVeto(missing))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{
		"canMerge":   outcome == "CLEAN" && len(vetoes) == 0,
		"conflicted": outcome == "CONFLICTED",
		"outcome":    outcome,
		"vetoes":     vetoes,
	})
}

var bbdcKnownStrategies = map[string]bool{
	"ff": true, "ff-only": true, "rebase-no-ff": true, "rebase-ff-only": true, "squash-ff-only": true,
}

func (s *Server) bbdcMerge(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbdcPR(c, r)
	if !ok {
		return
	}
	var body map[string]any
	if !c.decode(&body) {
		return
	}
	if body == nil {
		body = map[string]any{}
	}
	q := c.r.URL.Query()
	for _, k := range []string{"version", "message", "strategyId", "autoSubject", "autoMerge"} {
		if v, present := body[k]; (!present || v == nil) && q.Has(k) {
			body[k] = q.Get(k)
		}
	}
	if auto, _ := bbdcBool(body["autoMerge"]); auto {
		c.bbdcFail(&bbdcError{status: http.StatusForbidden, msg: "Auto-merge is not enabled for this repository."})
		return
	}
	strategy, _ := body["strategyId"].(string)
	squash := false
	switch strategy {
	case "", "no-ff":
	case "squash":
		squash = true
	default:
		if bbdcKnownStrategies[strategy] {
			c.bbdcFail(&bbdcError{status: http.StatusBadRequest,
				msg: fmt.Sprintf("The merge strategy %q is not enabled.", strategy)})
		} else {
			c.bbdcFail(&bbdcError{status: http.StatusBadRequest,
				msg: fmt.Sprintf("%q is not a valid merge strategy.", strategy)})
		}
		return
	}
	version, hasVersion := bbdcInt(body["version"])
	message, _ := body["message"].(string)
	autoSubject := true
	if v, set := bbdcBool(body["autoSubject"]); set {
		autoSubject = v
	}

	ctx := c.r.Context()
	base := c.base()
	r.gitMu.Lock()
	s.refreshLocked(ctx, pr)
	s.mu.Lock()
	var failure *bbdcError
	switch {
	case hasVersion && s.bbdcOutOfDateLocked(base, pr, version) != nil:
		failure, _ = s.bbdcOutOfDateLocked(base, pr, version).(*bbdcError)
	case pr.deleted || pr.state != stateOpen:
		failure = &bbdcError{status: http.StatusConflict, exception: bbdcExcIllegalState,
			msg: fmt.Sprintf("Pull request %d cannot be merged because it is %s.", pr.number, bbdcStateWord(pr.state))}
	case pr.conflicts:
		failure = &bbdcError{status: http.StatusConflict, exception: bbdcExcVetoed, msg: bbdcVetoedMessage,
			extra: map[string]any{"conflicted": true, "vetoes": []any{}}}
	default:
		if missing := s.bbdcMissingLocked(pr); len(missing) > 0 {
			failure = &bbdcError{status: http.StatusConflict, exception: bbdcExcVetoed, msg: bbdcVetoedMessage,
				extra: map[string]any{"conflicted": false, "vetoes": []any{bbdcMissingVeto(missing)}}}
		}
	}
	sn := snapshotLocked(pr)
	s.mu.Unlock()
	if failure != nil {
		r.gitMu.Unlock()
		c.bbdcFail(failure)
		return
	}
	subject, _ := defaultMessages(sn, "")
	msg := subject
	switch {
	case !autoSubject && message != "":
		msg = message
	case message != "":
		msg = subject + "\n\n" + message
	}
	_, err := s.landMergeLocked(ctx, pr, landOpts{
		author: c.principal.name, squash: squash, mergeMessage: msg, squashMessage: msg,
	})
	r.gitMu.Unlock()
	if err != nil {
		switch {
		case errors.Is(err, errMergeConflict):
			c.bbdcFail(&bbdcError{status: http.StatusConflict, exception: bbdcExcVetoed, msg: bbdcVetoedMessage,
				extra: map[string]any{"conflicted": true, "vetoes": []any{}}})
		case errors.Is(err, errPRNotOpen):
			s.mu.Lock()
			e := &bbdcError{status: http.StatusConflict, exception: bbdcExcIllegalState,
				msg: fmt.Sprintf("Pull request %d cannot be merged because it is %s.", pr.number, bbdcStateWord(pr.state))}
			s.mu.Unlock()
			c.bbdcFail(e)
		default:
			c.bbdcFail(&bbdcError{status: http.StatusConflict, exception: bbdcExcIllegalState, msg: err.Error()})
		}
		return
	}
	s.bbdcWritePR(c, http.StatusOK, pr)
}

// ---- activities ----

func (s *Server) bbdcActivities(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbdcPR(c, r)
	if !ok {
		return
	}
	start, limit := bbdcPaging(c)
	s.mu.Lock()
	var acts []any
	switch pr.state {
	case stateMerged:
		sha := pr.mergeCommitSHA
		var when time.Time
		if pr.mergedAt != nil {
			when = *pr.mergedAt
		}
		acts = append(acts, map[string]any{
			"id": pr.id*10 + 2, "action": "MERGED", "createdDate": bbdcMillis(when), "user": bbdcUserJSON(pr.author),
			"commit": map[string]any{"id": sha, "displayId": shortN(sha, 11)},
		})
	case stateClosed:
		var when time.Time
		if pr.closedAt != nil {
			when = *pr.closedAt
		}
		acts = append(acts, map[string]any{
			"id": pr.id*10 + 1, "action": "DECLINED", "createdDate": bbdcMillis(when), "user": bbdcUserJSON(pr.author),
		})
	}
	acts = append(acts, map[string]any{
		"id": pr.id * 10, "action": "OPENED", "createdDate": bbdcMillis(pr.createdAt), "user": bbdcUserJSON(pr.author),
	})
	s.mu.Unlock()
	values := bbdcSlice(acts, start, limit)
	if values == nil {
		values = []any{}
	}
	c.json(http.StatusOK, bbdcPage(values, start, limit, len(acts)))
}

// ---- builds (B-BBDC3) ----

var bbdcFullSHARe = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func bbdcValidation(field, msg string) *bbdcError {
	return &bbdcError{status: http.StatusBadRequest, exception: bbdcExcValidation, msg: msg,
		extra: map[string]any{"context": field}}
}

func bbdcBuildJSON(st *commitStatus) map[string]any {
	out := map[string]any{
		"key":         st.context,
		"state":       st.state,
		"url":         st.targetURL,
		"name":        st.name,
		"description": st.description,
		"dateAdded":   bbdcMillis(st.createdAt),
		"updatedDate": bbdcMillis(st.updatedAt),
	}
	if !st.legacy {
		out["parent"] = st.parent
		out["ref"] = st.ref
		out["buildNumber"] = st.buildNumber
		if st.duration != 0 {
			out["duration"] = st.duration
		}
		if st.testResults != nil {
			out["testResults"] = st.testResults
		}
	}
	return out
}

// bbdcCommit resolves the commit path parameter to a full SHA in r, or returns it lower-cased.
func (s *Server) bbdcCommit(c *reqCtx, r *repo) string {
	commit := c.param("commit")
	if sha, ok := s.resolveCommit(c.r.Context(), r.dir, commit); ok {
		return sha
	}
	return strings.ToLower(commit)
}

func (s *Server) bbdcPostBuild(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	var body struct {
		Key         string `json:"key"`
		State       string `json:"state"`
		URL         string `json:"url"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Parent      string `json:"parent"`
		Ref         string `json:"ref"`
		BuildNumber string `json:"buildNumber"`
		Duration    int64  `json:"duration"`
		TestResults any    `json:"testResults"`
	}
	if !c.decode(&body) {
		return
	}
	if e := bbdcValidateBuild(body.Key, body.State, body.URL, body.Name, body.Description, body.Parent, body.Ref, body.BuildNumber); e != nil {
		c.bbdcFail(e)
		return
	}
	sha := s.bbdcCommit(c, r)
	s.mu.Lock()
	now := s.now()
	var st *commitStatus
	for _, existing := range s.statusesForLocked(r, sha) {
		if !existing.legacy && existing.context == body.Key {
			st = existing
		}
	}
	if st == nil {
		st = &commitStatus{repo: r, sha: sha, context: body.Key, createdAt: now, creator: c.principal.name}
		s.addStatusLocked(st)
	}
	st.state, st.targetURL, st.name, st.description = body.State, body.URL, body.Name, body.Description
	st.parent, st.ref, st.buildNumber, st.duration, st.testResults = body.Parent, body.Ref, body.BuildNumber, body.Duration, body.TestResults
	st.updatedAt = now
	s.mu.Unlock()
	c.empty(http.StatusNoContent)
}

func bbdcValidateBuild(key, state, url, name, description, parent, ref, buildNumber string) *bbdcError {
	if strings.TrimSpace(key) == "" {
		return bbdcValidation("key", "key must not be blank")
	}
	if strings.TrimSpace(url) == "" {
		return bbdcValidation("url", "url must not be blank")
	}
	switch state {
	case "SUCCESSFUL", "FAILED", "INPROGRESS", "CANCELLED", "UNKNOWN":
	default:
		return bbdcValidation("state", "state must be one of SUCCESSFUL, FAILED, INPROGRESS, CANCELLED, UNKNOWN")
	}
	limits := []struct {
		field string
		value string
		max   int
	}{
		{"key", key, 255}, {"name", name, 255}, {"description", description, 255}, {"ref", ref, 255},
		{"buildNumber", buildNumber, 255}, {"url", url, 450}, {"parent", parent, 1024},
	}
	for _, l := range limits {
		if len(l.value) > l.max {
			return bbdcValidation(l.field, fmt.Sprintf("%s must be at most %d characters", l.field, l.max))
		}
	}
	if ref != "" && !strings.HasPrefix(ref, "refs/") {
		return bbdcValidation("ref", "ref must start with refs/")
	}
	return nil
}

func (s *Server) bbdcListBuilds(c *reqCtx) {
	r, ok := s.bbdcRepo(c)
	if !ok {
		return
	}
	sha := s.bbdcCommit(c, r)
	start, limit := bbdcPaging(c)
	s.mu.Lock()
	list := s.statusesForLocked(r, sha)
	sort.SliceStable(list, func(i, j int) bool { return list[i].updatedAt.After(list[j].updatedAt) })
	values := []any{}
	for _, st := range bbdcSlice(list, start, limit) {
		values = append(values, bbdcBuildJSON(st))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, bbdcPage(values, start, limit, len(list)))
}

func (s *Server) bbdcPostLegacyBuild(c *reqCtx) {
	var body struct {
		State       string `json:"state"`
		Key         string `json:"key"`
		Name        string `json:"name"`
		URL         string `json:"url"`
		Description string `json:"description"`
	}
	if !c.decode(&body) {
		return
	}
	commit := c.param("commit")
	if !bbdcFullSHARe.MatchString(commit) {
		c.bbdcFail(bbdcValidation("commit", "The commit ID must be a full 40-character SHA-1."))
		return
	}
	switch body.State {
	case "SUCCESSFUL", "FAILED", "INPROGRESS":
	default:
		c.bbdcFail(bbdcValidation("state", "state must be one of SUCCESSFUL, FAILED, INPROGRESS"))
		return
	}
	if strings.TrimSpace(body.Key) == "" {
		c.bbdcFail(bbdcValidation("key", "key must not be blank"))
		return
	}
	if strings.TrimSpace(body.URL) == "" {
		c.bbdcFail(bbdcValidation("url", "url must not be blank"))
		return
	}
	sha := strings.ToLower(commit)

	s.mu.Lock()
	var candidates []*repo
	for _, r := range s.sortedReposLocked() {
		if r.provider == BitbucketDataCenter && !r.deleted {
			candidates = append(candidates, r)
		}
	}
	s.mu.Unlock()
	var containing []*repo
	for _, r := range candidates {
		if _, ok := s.resolveCommit(c.r.Context(), r.dir, sha); ok {
			containing = append(containing, r)
		}
	}

	s.mu.Lock()
	now := s.now()
	for _, r := range containing {
		if r.deleted {
			continue
		}
		var st *commitStatus
		for _, existing := range s.statusesForLocked(r, sha) {
			if existing.legacy && existing.context == body.Key {
				st = existing
			}
		}
		if st == nil {
			st = &commitStatus{repo: r, sha: sha, context: body.Key, createdAt: now, creator: c.principal.name, legacy: true}
			s.addStatusLocked(st)
		}
		st.state, st.name, st.targetURL, st.description = body.State, body.Name, body.URL, body.Description
		st.updatedAt = now
	}
	s.mu.Unlock()
	c.empty(http.StatusNoContent)
}

func (s *Server) bbdcListLegacyBuilds(c *reqCtx) {
	sha := strings.ToLower(c.param("commit"))
	start, limit := bbdcPaging(c)
	s.mu.Lock()
	latest := map[string]*commitStatus{}
	for _, st := range s.statuses {
		if st.repo.provider != BitbucketDataCenter || st.repo.deleted || !strings.EqualFold(st.sha, sha) {
			continue
		}
		if cur := latest[st.context]; cur == nil || !st.updatedAt.Before(cur.updatedAt) {
			latest[st.context] = st
		}
	}
	list := make([]*commitStatus, 0, len(latest))
	for _, st := range latest {
		list = append(list, st)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if !list[i].updatedAt.Equal(list[j].updatedAt) {
			return list[i].updatedAt.After(list[j].updatedAt)
		}
		return list[i].context < list[j].context
	})
	values := []any{}
	for _, st := range bbdcSlice(list, start, limit) {
		values = append(values, map[string]any{
			"state": st.state, "key": st.context, "name": st.name, "url": st.targetURL,
			"description": st.description, "dateAdded": bbdcMillis(st.updatedAt),
		})
	}
	s.mu.Unlock()
	c.json(http.StatusOK, bbdcPage(values, start, limit, len(list)))
}
