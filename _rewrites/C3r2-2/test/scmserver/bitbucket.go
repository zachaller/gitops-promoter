package scmserver

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// bitbucketRoutes registers the Bitbucket Cloud REST API (B-BB).
func (s *Server) bitbucketRoutes(rt *router) {
	const repoP = "/2.0/repositories/{workspace}/{slug}"
	rt.handle(http.MethodGet, "/2.0/user", authToken, s.bbGetUser)
	rt.handle(http.MethodGet, repoP, authToken, s.bbGetRepo)
	rt.handle(http.MethodGet, repoP+"/pullrequests", authToken, s.bbListPRs)
	rt.handle(http.MethodPost, repoP+"/pullrequests", authToken, s.bbCreatePR)
	rt.handle(http.MethodGet, repoP+"/pullrequests/{id}", authToken, s.bbGetPR)
	rt.handle(http.MethodPut, repoP+"/pullrequests/{id}", authToken, s.bbUpdatePR)
	rt.handle(http.MethodPost, repoP+"/pullrequests/{id}/decline", authToken, s.bbDeclinePR)
	rt.handle(http.MethodPost, repoP+"/pullrequests/{id}/merge", authToken, s.bbMergePR)
	rt.handle(http.MethodGet, repoP+"/pullrequests/{id}/merge/task-status/{task}", authToken, s.bbTaskStatus)
	rt.handle(http.MethodGet, repoP+"/commit/{rev}", authToken, s.bbGetCommit)
	rt.handle(http.MethodPost, repoP+"/commit/{rev}/statuses/build", authToken, s.bbCreateBuild)
	rt.handle(http.MethodGet, repoP+"/commit/{rev}/statuses/build/{key}", authToken, s.bbGetBuild)
	rt.handle(http.MethodGet, repoP+"/commit/{rev}/statuses", authToken, s.bbListBuilds)
}

func bbError(w http.ResponseWriter, status int, msg string) {
	writeProviderError(w, BitbucketCloud, status, msg)
}

func bbUserJSON(name string) map[string]any {
	return map[string]any{
		"type":         "user",
		"uuid":         "{" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("bitbucket-user:"+name)).String() + "}",
		"username":     name,
		"nickname":     name,
		"display_name": name,
		"account_id":   strconv.FormatInt(stableUserID("user:"+name), 10),
	}
}

func bbRepoJSON(r *repo, base string) map[string]any {
	return map[string]any{
		"type":       "repository",
		"full_name":  r.fullName(),
		"name":       r.name,
		"slug":       r.name,
		"uuid":       r.uuid,
		"is_private": true,
		"scm":        "git",
		"mainbranch": map[string]any{"name": r.defaultBranch, "type": "branch"},
		"workspace":  map[string]any{"slug": r.owner, "type": "workspace"},
		"links": map[string]any{
			"html":  map[string]any{"href": base + "/" + r.fullName()},
			"self":  map[string]any{"href": base + "/2.0/repositories/" + r.fullName()},
			"clone": []any{map[string]any{"name": "https", "href": cloneURL(r, base)}},
		},
	}
}

// bbPRJSONLocked renders a Bitbucket Cloud pull request (B-BB5). Caller holds s.mu.
func (s *Server) bbPRJSONLocked(r *repo, pr *pullRequest, base string) map[string]any {
	state := "OPEN"
	switch pr.state {
	case stateClosed:
		state = "DECLINED"
	case stateMerged:
		state = "MERGED"
	default:
	}
	repoJSON := bbRepoJSON(r, base)
	side := func(branch, sha string) map[string]any {
		return map[string]any{
			"branch":     map[string]any{"name": branch},
			"commit":     map[string]any{"hash": shortSHA(sha, 12), "type": "commit"},
			"repository": repoJSON,
		}
	}
	var mergeCommit any
	if pr.state == stateMerged && pr.mergeCommitSHA != "" {
		mergeCommit = map[string]any{"hash": shortSHA(pr.mergeCommitSHA, 12), "type": "commit"}
	}
	n := strconv.Itoa(pr.number)
	return map[string]any{
		"type":                "pullrequest",
		"id":                  pr.number,
		"title":               pr.title,
		"description":         pr.body,
		"state":               state,
		"author":              bbUserJSON(pr.author),
		"source":              side(pr.source, pr.headSHA),
		"destination":         side(pr.target, pr.baseSHA),
		"merge_commit":        mergeCommit,
		"created_on":          ts(BitbucketCloud, pr.createdAt),
		"updated_on":          ts(BitbucketCloud, pr.updatedAt),
		"close_source_branch": pr.closeSourceBranch,
		"comment_count":       0,
		"task_count":          0,
		"reason":              "",
		"links": map[string]any{
			"self": map[string]any{"href": base + "/2.0/repositories/" + r.fullName() + "/pullrequests/" + n},
			"html": map[string]any{"href": base + "/" + r.fullName() + "/pull-requests/" + n},
		},
	}
}

func (s *Server) bbGetUser(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	writeJSON(w, http.StatusOK, bbUserJSON(rc.pr.name))
}

func (s *Server) bbRepo(w http.ResponseWriter, rc *routeCtx) (*repo, bool) {
	s.mu.Lock()
	rp := s.findRepoLocked(BitbucketCloud, rc.param("workspace"), "", rc.param("slug"))
	s.mu.Unlock()
	if rp == nil {
		bbError(w, http.StatusNotFound, "Repository "+rc.param("workspace")+"/"+rc.param("slug")+" not found")
		return nil, false
	}
	return rp, true
}

func (s *Server) bbPR(w http.ResponseWriter, rp *repo, rc *routeCtx) (int64, bool) {
	n, err := strconv.Atoi(rc.param("id"))
	if err == nil {
		s.mu.Lock()
		pr := s.prByNumberLocked(rp.id, n)
		s.mu.Unlock()
		if pr != nil {
			return pr.id, true
		}
	}
	bbError(w, http.StatusNotFound, "Pull request not found")
	return 0, false
}

func (s *Server) bbWritePR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		bbError(w, http.StatusNotFound, "Pull request not found")
		return
	}
	out := s.bbPRJSONLocked(rp, pr, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

func (s *Server) bbGetRepo(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	out := bbRepoJSON(rp, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// bbPage writes a Bitbucket Cloud page envelope.
func bbPage(w http.ResponseWriter, r *http.Request, items []any, defaultLen, maxLen int) {
	q := r.URL.Query()
	pagelen := defaultLen
	if v, err := strconv.Atoi(q.Get("pagelen")); err == nil && v > 0 {
		pagelen = v
	}
	if pagelen > maxLen {
		pagelen = maxLen
	}
	page := 1
	if v, err := strconv.Atoi(q.Get("page")); err == nil && v > 0 {
		page = v
	}
	lo := (page - 1) * pagelen
	if lo > len(items) {
		lo = len(items)
	}
	hi := lo + pagelen
	if hi > len(items) {
		hi = len(items)
	}
	out := map[string]any{
		"pagelen": pagelen,
		"size":    len(items),
		"page":    page,
		"values":  append([]any{}, items[lo:hi]...),
	}
	link := func(p int) string {
		qq := r.URL.Query()
		qq.Set("page", strconv.Itoa(p))
		qq.Set("pagelen", strconv.Itoa(pagelen))
		return baseURLFromRequest(r) + r.URL.EscapedPath() + "?" + qq.Encode()
	}
	if hi < len(items) {
		out["next"] = link(page + 1)
	}
	if page > 1 {
		out["previous"] = link(page - 1)
	}
	writeJSON(w, http.StatusOK, out)
}

// bbqlTerm is one BBQL comparison.
type bbqlTerm struct {
	field string
	op    string
	value string
}

var bbqlTermRe = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_.]*)\s*(!=|!~|=|~)\s*("(?:[^"\\]|\\.)*"|[^\s"]+)`)

// parseBBQL parses a BBQL filter of AND-joined terms (B-BB2).
func parseBBQL(q string) []bbqlTerm {
	var terms []bbqlTerm
	for _, m := range bbqlTermRe.FindAllStringSubmatch(q, -1) {
		v := m[3]
		if strings.HasPrefix(v, `"`) {
			if u, err := strconv.Unquote(v); err == nil {
				v = u
			} else {
				v = strings.Trim(v, `"`)
			}
		}
		terms = append(terms, bbqlTerm{field: strings.ToLower(m[1]), op: m[2], value: v})
	}
	return terms
}

// bbStateName returns a PR's Bitbucket state.
func bbStateName(pr *pullRequest) string {
	switch pr.state {
	case stateClosed:
		return "DECLINED"
	case stateMerged:
		return "MERGED"
	default:
		return "OPEN"
	}
}

func (t bbqlTerm) matches(pr *pullRequest) bool {
	var actual string
	switch t.field {
	case "source.branch.name":
		actual = pr.source
	case "destination.branch.name":
		actual = pr.target
	case "state":
		actual = bbStateName(pr)
	case "id":
		actual = strconv.Itoa(pr.number)
	case "title":
		actual = pr.title
	case "author.nickname", "author.display_name", "author.username":
		actual = pr.author
	default:
		return true
	}
	switch t.op {
	case "=":
		if t.field == "state" {
			return strings.EqualFold(actual, t.value)
		}
		return actual == t.value
	case "!=":
		if t.field == "state" {
			return !strings.EqualFold(actual, t.value)
		}
		return actual != t.value
	case "~":
		return strings.Contains(strings.ToLower(actual), strings.ToLower(t.value))
	case "!~":
		return !strings.Contains(strings.ToLower(actual), strings.ToLower(t.value))
	default:
		return false
	}
}

func (s *Server) bbListPRs(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	q := r.URL.Query()
	terms := parseBBQL(q.Get("q"))
	states := q["state"]
	hasStateTerm := slices.ContainsFunc(terms, func(t bbqlTerm) bool { return t.field == "state" })
	if len(states) == 0 && !hasStateTerm {
		states = []string{"OPEN"}
	}
	s.mu.Lock()
	var list []*pullRequest
	for _, pr := range s.prsOfRepoLocked(rp.id) {
		if s.hiddenLocked(pr) {
			continue
		}
		if len(states) > 0 && !slices.ContainsFunc(states, func(st string) bool { return strings.EqualFold(st, bbStateName(pr)) }) {
			continue
		}
		matched := true
		for _, t := range terms {
			if !t.matches(pr) {
				matched = false
				break
			}
		}
		if matched {
			list = append(list, pr)
		}
	}
	slices.Reverse(list)
	base := baseURLFromRequest(r)
	items := make([]any, 0, len(list))
	for _, pr := range list {
		items = append(items, s.bbPRJSONLocked(rp, pr, base))
	}
	s.mu.Unlock()
	bbPage(w, r, items, 10, 50)
}

type bbPRBody struct {
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Source      struct {
		Branch struct {
			Name string `json:"name"`
		} `json:"branch"`
	} `json:"source"`
	Destination struct {
		Branch struct {
			Name string `json:"name"`
		} `json:"branch"`
	} `json:"destination"`
	CloseSourceBranch bool `json:"close_source_branch"`
}

func (s *Server) bbCreatePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	var body bbPRBody
	if !decodeJSONBody(w, r, BitbucketCloud, &body) {
		return
	}
	if body.Title == nil || *body.Title == "" {
		writeProviderErrorExtra(w, BitbucketCloud, http.StatusBadRequest, "title: This field is required.",
			map[string]any{"fields": map[string]any{"title": []string{"This field is required."}}})
		return
	}
	source := body.Source.Branch.Name
	target := body.Destination.Branch.Name
	if target == "" {
		s.mu.Lock()
		target = rp.defaultBranch
		s.mu.Unlock()
	}
	headSHA, okSrc := s.branchSHA(rp.dir, source)
	if !okSrc {
		writeProviderErrorExtra(w, BitbucketCloud, http.StatusBadRequest, "source: Branch not found",
			map[string]any{"fields": map[string]any{"source": []string{"Branch not found"}}})
		return
	}
	baseSHA, okTgt := s.branchSHA(rp.dir, target)
	if !okTgt {
		writeProviderErrorExtra(w, BitbucketCloud, http.StatusBadRequest, "destination: Branch not found",
			map[string]any{"fields": map[string]any{"destination": []string{"Branch not found"}}})
		return
	}
	if source == target || s.isAncestor(rp.dir, headSHA, baseSHA) {
		bbError(w, http.StatusBadRequest, "There are no changes to be pulled")
		return
	}
	description := ""
	if body.Description != nil {
		description = *body.Description
	}
	created, existing, _ := s.createPR(rp, *body.Title, description, source, target, rc.pr.name, nil, nil)
	if existing != nil {
		s.mu.Lock()
		existing.title = *body.Title
		existing.body = description
		existing.updatedAt = s.now()
		id := existing.id
		s.mu.Unlock()
		s.bbWritePR(w, r, rp, id, http.StatusOK)
		return
	}
	s.mu.Lock()
	created.closeSourceBranch = body.CloseSourceBranch
	n := created.number
	s.mu.Unlock()
	w.Header().Set("Location", baseURLFromRequest(r)+"/2.0/repositories/"+rp.fullName()+"/pullrequests/"+strconv.Itoa(n))
	s.bbWritePR(w, r, rp, created.id, http.StatusCreated)
}

func (s *Server) bbGetPR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbPR(w, rp, rc)
	if !ok {
		return
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbUpdatePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbPR(w, rp, rc)
	if !ok {
		return
	}
	var body bbPRBody
	if !decodeJSONBody(w, r, BitbucketCloud, &body) {
		return
	}
	dest := body.Destination.Branch.Name
	if dest != "" {
		if _, ok := s.branchSHA(rp.dir, dest); !ok {
			writeProviderErrorExtra(w, BitbucketCloud, http.StatusBadRequest, "destination: Branch not found",
				map[string]any{"fields": map[string]any{"destination": []string{"Branch not found"}}})
			return
		}
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil || pr.state != stateOpen {
		s.mu.Unlock()
		bbError(w, http.StatusBadRequest, "Only open pull requests can be updated.")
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
	if dest != "" && dest != pr.target {
		pr.target = dest
		retarget = true
	}
	pr.updatedAt = now
	s.mu.Unlock()
	if retarget {
		s.refreshPR(rp, id)
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbDeclinePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbPR(w, rp, rc)
	if !ok {
		return
	}
	if err := s.closePR(rp, id, rc.pr.name); err != nil {
		bbError(w, http.StatusBadRequest, "You can't decline a pull request that is not open.")
		return
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbMergeTaskURL(r *http.Request, rp *repo, number int, task string) string {
	return baseURLFromRequest(r) + "/2.0/repositories/" + rp.fullName() + "/pullrequests/" + strconv.Itoa(number) + "/merge/task-status/" + task
}

func (s *Server) bbMergePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		MergeStrategy     string `json:"merge_strategy"`
		Message           string `json:"message"`
		CloseSourceBranch bool   `json:"close_source_branch"`
	}
	if !decodeJSONBody(w, r, BitbucketCloud, &body) {
		return
	}
	strategy := body.MergeStrategy
	switch strategy {
	case "", "merge_commit":
		strategy = "merge_commit"
	case "squash":
	case "fast_forward":
		bbError(w, http.StatusBadRequest, "fast_forward merges are not supported by this server.")
		return
	default:
		bbError(w, http.StatusBadRequest, strategy+" is not a valid choice.")
		return
	}

	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		bbError(w, http.StatusNotFound, "Pull request not found")
		return
	}
	if pr.asyncMerge != nil {
		loc := s.bbMergeTaskURL(r, rp, pr.number, pr.asyncMerge.task)
		s.mu.Unlock()
		w.Header().Set("Location", loc)
		writeEmpty(w, http.StatusAccepted)
		return
	}
	switch pr.state {
	case stateMerged:
		s.mu.Unlock()
		bbError(w, http.StatusBadRequest, "You can't merge a pull request that has already been merged.")
		return
	case stateClosed:
		s.mu.Unlock()
		bbError(w, http.StatusBadRequest, "You can't merge a declined pull request.")
		return
	default:
	}
	if pr.conflicts {
		s.mu.Unlock()
		bbError(w, http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.")
		return
	}
	if missing := s.missingRequiredLocked(rp, pr); len(missing) > 0 {
		n := len(rp.protection[pr.target])
		s.mu.Unlock()
		bbError(w, http.StatusBadRequest, fmt.Sprintf("You can't merge until you have %d successful builds.", n))
		return
	}
	delay := s.behavior[BitbucketCloud].AsyncMergeDelay.Duration
	if delay > 0 || r.URL.Query().Get("async") == "true" {
		task := uuid.NewString()
		pr.asyncMerge = &asyncMerge{
			dueAt:    s.now().Add(delay),
			task:     task,
			author:   rc.pr.name,
			strategy: strategy,
			message:  body.Message,
		}
		pr.closeSourceBranch = body.CloseSourceBranch
		s.mergeTasks[task] = &mergeTask{prID: id}
		loc := s.bbMergeTaskURL(r, rp, pr.number, task)
		s.mu.Unlock()
		w.Header().Set("Location", loc)
		writeEmpty(w, http.StatusAccepted)
		return
	}
	pr.closeSourceBranch = body.CloseSourceBranch
	s.mu.Unlock()

	_, err := s.landMerge(rp, id, mergeOpts{author: rc.pr.name, squash: strategy == "squash", req: body.Message})
	if err != nil {
		switch {
		case errors.Is(err, errMergeConflict):
			bbError(w, http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.")
		case errors.Is(err, errPRNotOpen):
			bbError(w, http.StatusBadRequest, "You can't merge a pull request that is not open.")
		default:
			bbError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbTaskStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.bbPR(w, rp, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	task := s.mergeTasks[rc.param("task")]
	if task == nil || !task.done {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"task_status": "PENDING"})
		return
	}
	if task.failure != "" {
		msg := task.failure
		s.mu.Unlock()
		bbError(w, http.StatusBadRequest, msg)
		return
	}
	pr := s.prs[id]
	var result any
	if pr != nil {
		result = s.bbPRJSONLocked(rp, pr, baseURLFromRequest(r))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"task_status": "SUCCESS", "merge_result": result})
}

func (s *Server) bbGetCommit(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("rev"))
	if !ok {
		bbError(w, http.StatusNotFound, "Commit not found")
		return
	}
	c := s.commitDetails(rp.dir, sha)
	msg := strings.TrimRight(c.message, "\n") + "\n"
	base := baseURLFromRequest(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"type":    "commit",
		"hash":    sha,
		"message": msg,
		"date":    ts(BitbucketCloud, c.when),
		"author":  map[string]any{"type": "author", "raw": c.authorName + " <" + c.authorEmail + ">"},
		"links": map[string]any{
			"self": map[string]any{"href": base + "/2.0/repositories/" + rp.fullName() + "/commit/" + sha},
			"html": map[string]any{"href": base + "/" + rp.fullName() + "/commits/" + sha},
		},
	})
}

var bbBuildStates = []string{"SUCCESSFUL", "FAILED", "INPROGRESS", "STOPPED"}

func bbBuildJSON(r *http.Request, rp *repo, cs *commitStatus) map[string]any {
	base := baseURLFromRequest(r)
	return map[string]any{
		"type":        "build",
		"key":         cs.context,
		"state":       cs.state,
		"name":        cs.name,
		"url":         cs.targetURL,
		"description": cs.description,
		"refname":     cs.ref,
		"created_on":  ts(BitbucketCloud, cs.createdAt),
		"updated_on":  ts(BitbucketCloud, cs.updatedAt),
		"commit":      map[string]any{"hash": cs.sha, "type": "commit"},
		"links": map[string]any{
			"self": map[string]any{"href": base + "/2.0/repositories/" + rp.fullName() + "/commit/" + cs.sha + "/statuses/build/" + url.PathEscape(cs.context)},
		},
	}
}

func (s *Server) bbCreateBuild(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	var body struct {
		Key         string `json:"key"`
		State       string `json:"state"`
		Name        string `json:"name"`
		URL         string `json:"url"`
		Description string `json:"description"`
		Refname     string `json:"refname"`
	}
	if !decodeJSONBody(w, r, BitbucketCloud, &body) {
		return
	}
	if body.Key == "" {
		writeProviderErrorExtra(w, BitbucketCloud, http.StatusBadRequest, "key: This field is required.",
			map[string]any{"fields": map[string]any{"key": []string{"This field is required."}}})
		return
	}
	if len(body.Key) > 40 {
		writeProviderErrorExtra(w, BitbucketCloud, http.StatusBadRequest, "key: Ensure this value has at most 40 characters.",
			map[string]any{"fields": map[string]any{"key": []string{"Ensure this value has at most 40 characters."}}})
		return
	}
	if !slices.Contains(bbBuildStates, body.State) {
		writeProviderErrorExtra(w, BitbucketCloud, http.StatusBadRequest, "state: "+strconv.Quote(body.State)+" is not a valid choice.",
			map[string]any{"fields": map[string]any{"state": []string{body.State + " is not a valid choice."}}})
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("rev"))
	if !ok {
		bbError(w, http.StatusNotFound, "Commit not found")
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
	cs.name = body.Name
	cs.targetURL = body.URL
	cs.description = body.Description
	cs.ref = body.Refname
	cs.updatedAt = now
	out := bbBuildJSON(r, rp, cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) bbGetBuild(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("rev"))
	if !ok {
		bbError(w, http.StatusNotFound, "Commit not found")
		return
	}
	s.mu.Lock()
	var found *commitStatus
	for _, cs := range s.statuses {
		if cs.repoID == rp.id && cs.kind == statusKindBuild && cs.sha == sha && cs.context == rc.param("key") {
			found = cs
		}
	}
	if found == nil {
		s.mu.Unlock()
		bbError(w, http.StatusNotFound, "Build status not found")
		return
	}
	out := bbBuildJSON(r, rp, found)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) bbListBuilds(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.bbRepo(w, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("rev"))
	if !ok {
		bbError(w, http.StatusNotFound, "Commit not found")
		return
	}
	s.mu.Lock()
	items := []any{}
	for i := len(s.statuses) - 1; i >= 0; i-- {
		cs := s.statuses[i]
		if cs.repoID == rp.id && cs.kind == statusKindBuild && cs.sha == sha {
			items = append(items, bbBuildJSON(r, rp, cs))
		}
	}
	s.mu.Unlock()
	bbPage(w, r, items, 10, 100)
}
