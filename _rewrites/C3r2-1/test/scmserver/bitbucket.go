package scmserver

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const bbAPI = "/2.0"
const bbRepoBase = bbAPI + "/repositories/{workspace}/{slug}"

func (s *Server) bitbucketRoutes(rt *router) {
	rt.handle(http.MethodGet, bbAPI+"/user", func(c *reqCtx) { c.json(http.StatusOK, bbUserJSON(c.principal.name)) })
	rt.handle(http.MethodGet, bbRepoBase, s.bbGetRepo)
	rt.handle(http.MethodGet, bbRepoBase+"/pullrequests", s.bbListPRs)
	rt.handle(http.MethodPost, bbRepoBase+"/pullrequests", s.bbCreatePR)
	rt.handle(http.MethodGet, bbRepoBase+"/pullrequests/{id}", s.bbGetPR)
	rt.handle(http.MethodPut, bbRepoBase+"/pullrequests/{id}", s.bbUpdatePR)
	rt.handle(http.MethodPost, bbRepoBase+"/pullrequests/{id}/decline", s.bbDecline)
	rt.handle(http.MethodPost, bbRepoBase+"/pullrequests/{id}/merge", s.bbMerge)
	rt.handle(http.MethodGet, bbRepoBase+"/pullrequests/{id}/merge/task-status/{task}", s.bbTaskStatus)
	rt.handle(http.MethodGet, bbRepoBase+"/commit/{rev}", s.bbGetCommit)
	rt.handle(http.MethodPost, bbRepoBase+"/commit/{rev}/statuses/build", s.bbCreateBuild)
	rt.handle(http.MethodGet, bbRepoBase+"/commit/{rev}/statuses/build/{key}", s.bbGetBuild)
	rt.handle(http.MethodGet, bbRepoBase+"/commit/{rev}/statuses", s.bbListBuilds)
}

// ---- JSON ----

func bbUserJSON(name string) map[string]any {
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("bitbucket-user:"+name)).String()
	return map[string]any{
		"type":         "user",
		"uuid":         "{" + id + "}",
		"username":     name,
		"nickname":     name,
		"display_name": name,
		"account_id":   fmt.Sprintf("%d", stableUserID("user:"+name)),
	}
}

func bbRepoJSON(base string, r *repo) map[string]any {
	full := r.fullName()
	return map[string]any{
		"type":       "repository",
		"full_name":  full,
		"name":       r.name,
		"slug":       r.name,
		"uuid":       r.uuid,
		"is_private": true,
		"scm":        "git",
		"mainbranch": map[string]any{"name": r.defaultBranch, "type": "branch"},
		"workspace":  map[string]any{"slug": r.owner, "type": "workspace"},
		"links": map[string]any{
			"html":  map[string]any{"href": base + "/" + full},
			"self":  map[string]any{"href": base + bbAPI + "/repositories/" + full},
			"clone": []any{map[string]any{"name": "https", "href": base + "/" + full + ".git"}},
		},
		"created_on": providerTime(BitbucketCloud, r.createdAt),
	}
}

func bbState(pr *pullRequest) string {
	switch pr.state {
	case stateClosed:
		return "DECLINED"
	case stateMerged:
		return "MERGED"
	default:
		return "OPEN"
	}
}

func (s *Server) bbPRJSONLocked(base string, pr *pullRequest) map[string]any {
	r := pr.repo
	repoRef := map[string]any{"full_name": r.fullName(), "name": r.name, "uuid": r.uuid, "type": "repository"}
	side := func(branch, sha string) map[string]any {
		out := map[string]any{"branch": map[string]any{"name": branch}, "repository": repoRef}
		if sha != "" {
			out["commit"] = map[string]any{"hash": shortSHA(sha, 12), "type": "commit"}
		} else {
			out["commit"] = nil
		}
		return out
	}
	var mergeCommit any
	if pr.state == stateMerged && pr.mergeCommitSHA != "" {
		mergeCommit = map[string]any{"hash": shortSHA(pr.mergeCommitSHA, 12), "type": "commit"}
	}
	full := r.fullName()
	return map[string]any{
		"type":                "pullrequest",
		"id":                  pr.number,
		"title":               pr.title,
		"description":         pr.body,
		"summary":             map[string]any{"raw": pr.body, "markup": "markdown"},
		"state":               bbState(pr),
		"author":              bbUserJSON(pr.author),
		"source":              side(pr.source, pr.headSHA),
		"destination":         side(pr.target, pr.baseSHA),
		"merge_commit":        mergeCommit,
		"close_source_branch": pr.closeSourceBranch,
		"comment_count":       0,
		"task_count":          0,
		"reason":              "",
		"created_on":          providerTime(BitbucketCloud, pr.createdAt),
		"updated_on":          providerTime(BitbucketCloud, pr.updatedAt),
		"links": map[string]any{
			"html": map[string]any{"href": fmt.Sprintf("%s/%s/pull-requests/%d", base, full, pr.number)},
			"self": map[string]any{"href": fmt.Sprintf("%s%s/repositories/%s/pullrequests/%d", base, bbAPI, full, pr.number)},
		},
	}
}

// ---- helpers ----

func (s *Server) bbRepo(c *reqCtx) (*repo, bool) {
	r := s.findRepo(BitbucketCloud, c.param("workspace"), "", c.param("slug"))
	if r == nil {
		c.err(http.StatusNotFound, fmt.Sprintf("Repository %s/%s not found", c.param("workspace"), c.param("slug")))
		return nil, false
	}
	return r, true
}

func (s *Server) bbPR(c *reqCtx, r *repo) (*pullRequest, bool) {
	n, err := strconv.Atoi(c.param("id"))
	if err == nil {
		s.mu.Lock()
		pr := r.findPR(n)
		s.mu.Unlock()
		if pr != nil {
			return pr, true
		}
	}
	c.err(http.StatusNotFound, "Pull request not found")
	return nil, false
}

func (s *Server) bbWritePR(c *reqCtx, status int, pr *pullRequest) {
	s.mu.Lock()
	body := s.bbPRJSONLocked(c.base(), pr)
	s.mu.Unlock()
	c.json(status, body)
}

// bbPage writes a Bitbucket Cloud page envelope.
func bbPage(c *reqCtx, items []any, pg pageRequest, total int) {
	out := map[string]any{"pagelen": pg.perPage, "size": total, "page": pg.page, "values": pageSlice(items, pg)}
	last := pg.lastPage(total)
	if pg.page < last {
		out["next"] = pageURL(c.r, "pagelen", pg.perPage, pg.page+1)
	}
	if pg.page > 1 {
		out["previous"] = pageURL(c.r, "pagelen", pg.perPage, pg.page-1)
	}
	c.json(http.StatusOK, out)
}

// ---- BBQL (B-BB2) ----

type bbqlTerm struct {
	field string
	op    string
	value string
}

// parseBBQL parses `<field> <op> "<value>"` terms joined by AND.
func parseBBQL(q string) ([]bbqlTerm, error) {
	var terms []bbqlTerm
	i := 0
	skipSpace := func() {
		for i < len(q) && unicode.IsSpace(rune(q[i])) {
			i++
		}
	}
	for {
		skipSpace()
		if i >= len(q) {
			break
		}
		start := i
		for i < len(q) && !unicode.IsSpace(rune(q[i])) && !strings.ContainsRune("=!~", rune(q[i])) {
			i++
		}
		field := q[start:i]
		skipSpace()
		var op string
		switch {
		case strings.HasPrefix(q[i:], "!="):
			op = "!="
		case strings.HasPrefix(q[i:], "!~"):
			op = "!~"
		case strings.HasPrefix(q[i:], "="):
			op = "="
		case strings.HasPrefix(q[i:], "~"):
			op = "~"
		default:
			return nil, fmt.Errorf("invalid query: expected an operator after %q", field)
		}
		i += len(op)
		skipSpace()
		var value string
		if i < len(q) && q[i] == '"' {
			j := i + 1
			for j < len(q) && q[j] != '"' {
				if q[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(q) {
				return nil, errors.New("invalid query: unterminated string")
			}
			raw := q[i : j+1]
			v, err := strconv.Unquote(raw)
			if err != nil {
				v = raw[1 : len(raw)-1]
			}
			value = v
			i = j + 1
		} else {
			start := i
			for i < len(q) && !unicode.IsSpace(rune(q[i])) {
				i++
			}
			value = q[start:i]
		}
		terms = append(terms, bbqlTerm{field: field, op: op, value: value})
		skipSpace()
		if i >= len(q) {
			break
		}
		if len(q)-i >= 3 && strings.EqualFold(q[i:i+3], "AND") {
			i += 3
			continue
		}
		return nil, fmt.Errorf("invalid query near %q", q[i:])
	}
	return terms, nil
}

func (t bbqlTerm) matches(pr *pullRequest) bool {
	var actual string
	caseInsensitive := false
	switch t.field {
	case "source.branch.name":
		actual = pr.source
	case "destination.branch.name":
		actual = pr.target
	case "state":
		actual, caseInsensitive = bbState(pr), true
	case "id":
		actual = strconv.Itoa(pr.number)
	case "title":
		actual = pr.title
	case "author.nickname", "author.display_name", "author.username":
		actual = pr.author
	default:
		return false
	}
	switch t.op {
	case "=":
		if caseInsensitive {
			return strings.EqualFold(actual, t.value)
		}
		return actual == t.value
	case "!=":
		if caseInsensitive {
			return !strings.EqualFold(actual, t.value)
		}
		return actual != t.value
	case "~":
		return strings.Contains(strings.ToLower(actual), strings.ToLower(t.value))
	case "!~":
		return !strings.Contains(strings.ToLower(actual), strings.ToLower(t.value))
	}
	return false
}

// ---- handlers ----

func (s *Server) bbGetRepo(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	s.mu.Lock()
	body := bbRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, body)
}

func (s *Server) bbListPRs(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	terms, err := parseBBQL(q.Get("q"))
	if err != nil {
		c.err(http.StatusBadRequest, err.Error())
		return
	}
	states := map[string]bool{}
	for _, st := range q["state"] {
		states[strings.ToUpper(st)] = true
	}
	hasStateTerm := false
	for _, t := range terms {
		if t.field == "state" {
			hasStateTerm = true
		}
	}
	if len(states) == 0 && !hasStateTerm {
		states["OPEN"] = true
	}
	pg := parsePage(c.r, "pagelen", 10, 50)
	s.mu.Lock()
	now := s.now()
	var matched []*pullRequest
	for _, pr := range r.livePRs() {
		if pr.hidden(now) {
			continue
		}
		if len(states) > 0 && !states[bbState(pr)] {
			continue
		}
		ok := true
		for _, t := range terms {
			if !t.matches(pr) {
				ok = false
				break
			}
		}
		if ok {
			matched = append(matched, pr)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].number > matched[j].number })
	items := make([]any, 0, len(matched))
	for _, pr := range matched {
		items = append(items, s.bbPRJSONLocked(c.base(), pr))
	}
	s.mu.Unlock()
	bbPage(c, items, pg, len(items))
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
	CloseSourceBranch *bool `json:"close_source_branch"`
}

func (s *Server) bbCreatePR(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	var body bbPRBody
	if !c.decode(&body) {
		return
	}
	title, desc := "", ""
	if body.Title != nil {
		title = *body.Title
	}
	if body.Description != nil {
		desc = *body.Description
	}
	if title == "" {
		writeBitbucketError(c.w, http.StatusBadRequest, "title: This field is required.", map[string]any{"title": []string{"This field is required."}})
		return
	}
	src, dst := body.Source.Branch.Name, body.Destination.Branch.Name
	if dst == "" {
		s.mu.Lock()
		dst = r.defaultBranch
		s.mu.Unlock()
	}
	pr, err := s.createPR(c.r.Context(), r, prCreate{
		title: title, body: desc, source: src, target: dst, author: c.principal.name,
		check: func(chk prCheck) error {
			switch {
			case !chk.headOK:
				writeBitbucketError(c.w, http.StatusBadRequest, "source: Branch not found", map[string]any{"source": []string{"Branch not found"}})
			case !chk.baseOK:
				writeBitbucketError(c.w, http.StatusBadRequest, "destination: Branch not found", map[string]any{"destination": []string{"Branch not found"}})
			case chk.existing != nil:
				chk.existing.title = title
				chk.existing.body = desc
				chk.existing.updatedAt = s.now()
				c.json(http.StatusOK, s.bbPRJSONLocked(c.base(), chk.existing))
			case chk.ancestor:
				c.err(http.StatusBadRequest, "There are no changes to be pulled")
			default:
				return nil
			}
			return errAnswered
		},
	})
	if err != nil {
		if !errors.Is(err, errAnswered) {
			c.err(http.StatusNotFound, fmt.Sprintf("Repository %s not found", r.fullName()))
		}
		return
	}
	if body.CloseSourceBranch != nil {
		s.mu.Lock()
		pr.closeSourceBranch = *body.CloseSourceBranch
		s.mu.Unlock()
	}
	c.w.Header().Set("Location", fmt.Sprintf("%s%s/repositories/%s/pullrequests/%d", c.base(), bbAPI, r.fullName(), pr.number))
	s.bbWritePR(c, http.StatusCreated, pr)
}

func (s *Server) bbGetPR(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbPR(c, r)
	if !ok {
		return
	}
	s.bbWritePR(c, http.StatusOK, pr)
}

func (s *Server) bbUpdatePR(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbPR(c, r)
	if !ok {
		return
	}
	var body bbPRBody
	if !c.decode(&body) {
		return
	}
	ctx := c.r.Context()
	dst := body.Destination.Branch.Name
	if dst != "" {
		if _, exists := s.branchSHA(ctx, r.dir, dst); !exists {
			writeBitbucketError(c.w, http.StatusBadRequest, "destination: Branch not found", map[string]any{"destination": []string{"Branch not found"}})
			return
		}
	}
	s.mu.Lock()
	if pr.state != stateOpen {
		s.mu.Unlock()
		c.err(http.StatusBadRequest, "Only open pull requests can be updated.")
		return
	}
	now := s.now()
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
	}
	if body.Description != nil {
		pr.body = *body.Description
	}
	if body.CloseSourceBranch != nil {
		pr.closeSourceBranch = *body.CloseSourceBranch
	}
	retarget := dst != "" && dst != pr.target
	if retarget {
		pr.target = dst
	}
	pr.updatedAt = now
	s.mu.Unlock()
	if retarget {
		s.refresh(ctx, pr)
	}
	s.bbWritePR(c, http.StatusOK, pr)
}

func (s *Server) bbDecline(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbPR(c, r)
	if !ok {
		return
	}
	if err := s.closePR(pr); err != nil {
		c.err(http.StatusBadRequest, "You can't decline a pull request that is not open.")
		return
	}
	s.bbWritePR(c, http.StatusOK, pr)
}

func (s *Server) bbTaskLocation(base string, r *repo, number int, task string) string {
	return fmt.Sprintf("%s%s/repositories/%s/pullrequests/%d/merge/task-status/%s", base, bbAPI, r.fullName(), number, task)
}

func (s *Server) bbMerge(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbPR(c, r)
	if !ok {
		return
	}
	var body struct {
		MergeStrategy     string `json:"merge_strategy"`
		Message           string `json:"message"`
		CloseSourceBranch *bool  `json:"close_source_branch"`
	}
	if !c.decode(&body) {
		return
	}
	squash := false
	switch body.MergeStrategy {
	case "", "merge_commit":
	case "squash":
		squash = true
	case "fast_forward":
		c.err(http.StatusBadRequest, "fast_forward is not an allowed merge strategy for this repository.")
		return
	default:
		c.err(http.StatusBadRequest, fmt.Sprintf("%s is not a valid choice.", body.MergeStrategy))
		return
	}
	ctx := c.r.Context()
	b := s.Behavior(BitbucketCloud)
	s.mu.Lock()
	if t := pr.asyncMerge; t != nil {
		loc := t.location
		s.mu.Unlock()
		c.w.Header().Set("Location", loc)
		c.empty(http.StatusAccepted)
		return
	}
	state := pr.state
	s.mu.Unlock()
	switch state {
	case stateMerged:
		c.err(http.StatusBadRequest, "You can't merge a pull request that is already merged.")
		return
	case stateClosed:
		c.err(http.StatusBadRequest, "You can't merge a declined pull request.")
		return
	}
	s.refresh(ctx, pr)
	s.mu.Lock()
	conflicts := pr.conflicts
	missing := s.missingRequiredLocked(pr)
	required := len(pr.repo.protection[pr.target])
	sn := snapshotLocked(pr)
	if body.CloseSourceBranch != nil {
		pr.closeSourceBranch = *body.CloseSourceBranch
	}
	closeSource := pr.closeSourceBranch
	s.mu.Unlock()
	if conflicts {
		c.err(http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.")
		return
	}
	if len(missing) > 0 {
		c.err(http.StatusBadRequest, fmt.Sprintf("You can't merge until you have %d successful builds.", required))
		return
	}
	mergeMsg, squashMsg := defaultMessages(sn, body.Message)
	async := b.AsyncMergeDelay.Duration > 0 || strings.EqualFold(c.query("async"), "true")
	if async {
		s.mu.Lock()
		if t := pr.asyncMerge; t != nil {
			loc := t.location
			s.mu.Unlock()
			c.w.Header().Set("Location", loc)
			c.empty(http.StatusAccepted)
			return
		}
		task := uuid.NewString()
		msg := mergeMsg
		if squash {
			msg = squashMsg
		}
		t := &mergeTask{
			id: task, prID: pr.id, due: s.now().Add(b.AsyncMergeDelay.Duration), author: c.principal.name,
			squash: squash, message: msg, status: "PENDING", location: s.bbTaskLocation(c.base(), r, sn.number, task),
		}
		pr.asyncMerge = t
		s.mergeTasks[task] = t
		s.mu.Unlock()
		c.w.Header().Set("Location", t.location)
		c.empty(http.StatusAccepted)
		return
	}
	_, err := s.landMerge(ctx, pr, landOpts{author: c.principal.name, squash: squash, mergeMessage: mergeMsg, squashMessage: squashMsg})
	if err != nil {
		switch {
		case errors.Is(err, errMergeConflict):
			c.err(http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.")
		case errors.Is(err, errPRNotOpen):
			c.err(http.StatusBadRequest, "You can't merge a pull request that is not open.")
		default:
			c.err(http.StatusBadRequest, err.Error())
		}
		return
	}
	if closeSource {
		r.gitMu.Lock()
		s.deleteBranchLocked(ctx, r, sn.source, c.principal.name)
		r.gitMu.Unlock()
	}
	s.bbWritePR(c, http.StatusOK, pr)
}

func (s *Server) bbTaskStatus(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	pr, ok := s.bbPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	t := s.mergeTasks[c.param("task")]
	var status, failure string
	if t != nil && t.prID == pr.id {
		status, failure = t.status, t.failure
	}
	var result map[string]any
	if status == "SUCCESS" {
		result = s.bbPRJSONLocked(c.base(), pr)
	}
	s.mu.Unlock()
	switch status {
	case "SUCCESS":
		c.json(http.StatusOK, map[string]any{"task_status": "SUCCESS", "merge_result": result})
	case "FAILED":
		c.err(http.StatusBadRequest, failure)
	default:
		c.json(http.StatusOK, map[string]any{"task_status": "PENDING"})
	}
}

// ---- commits and build statuses ----

func (s *Server) bbResolve(c *reqCtx, r *repo) (string, bool) {
	sha, ok := s.resolveCommit(c.r.Context(), r.dir, c.param("rev"))
	if !ok {
		c.err(http.StatusNotFound, fmt.Sprintf("Commit not found: %s", c.param("rev")))
		return "", false
	}
	return sha, true
}

func (s *Server) bbGetCommit(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	sha, ok := s.bbResolve(c, r)
	if !ok {
		return
	}
	commit, ok := s.readCommit(c.r.Context(), r.dir, sha)
	if !ok {
		c.err(http.StatusNotFound, "Commit not found: "+sha)
		return
	}
	parents := []any{}
	for _, p := range commit.parents {
		parents = append(parents, map[string]any{"hash": p, "type": "commit"})
	}
	s.mu.Lock()
	repoJSON := bbRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{
		"type":       "commit",
		"hash":       commit.sha,
		"message":    commit.message + "\n",
		"date":       commit.authorDate.UTC().Format(time.RFC3339),
		"author":     map[string]any{"type": "author", "raw": commit.authorName + " <" + commit.authorEmail + ">"},
		"parents":    parents,
		"repository": repoJSON,
		"links":      map[string]any{"html": map[string]any{"href": fmt.Sprintf("%s/%s/commits/%s", c.base(), r.fullName(), commit.sha)}},
	})
}

var bbBuildStates = []string{"SUCCESSFUL", "FAILED", "INPROGRESS", "STOPPED"}

func (s *Server) bbBuildJSONLocked(base string, st *commitStatus) map[string]any {
	var refname any
	if st.ref != "" {
		refname = st.ref
	}
	return map[string]any{
		"type":        "build",
		"uuid":        "{" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("build:%d", st.id))).String() + "}",
		"key":         st.context,
		"state":       st.state,
		"name":        st.name,
		"url":         st.targetURL,
		"description": st.description,
		"refname":     refname,
		"created_on":  providerTime(BitbucketCloud, st.createdAt),
		"updated_on":  providerTime(BitbucketCloud, st.updatedAt),
		"commit":      map[string]any{"hash": st.sha, "type": "commit"},
		"links": map[string]any{
			"self": map[string]any{"href": fmt.Sprintf("%s%s/repositories/%s/commit/%s/statuses/build/%s", base, bbAPI, st.repo.fullName(), st.sha, st.context)},
		},
	}
}

func (s *Server) bbCreateBuild(c *reqCtx) {
	r, ok := s.bbRepo(c)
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
	if !c.decode(&body) {
		return
	}
	if body.Key == "" {
		writeBitbucketError(c.w, http.StatusBadRequest, "key: This field is required.", map[string]any{"key": []string{"This field is required."}})
		return
	}
	if len(body.Key) > 40 {
		writeBitbucketError(c.w, http.StatusBadRequest, "key: Ensure this value has at most 40 characters.", map[string]any{"key": []string{"Ensure this value has at most 40 characters."}})
		return
	}
	if !containsString(bbBuildStates, body.State) {
		writeBitbucketError(c.w, http.StatusBadRequest, fmt.Sprintf("state: %q is not a valid choice.", body.State), map[string]any{"state": []string{"not a valid choice"}})
		return
	}
	sha, ok := s.bbResolve(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	now := s.now()
	var st *commitStatus
	for _, existing := range s.statusesForLocked(r, sha) {
		if existing.context == body.Key {
			st = existing
		}
	}
	if st == nil {
		st = &commitStatus{repo: r, sha: sha, context: body.Key, createdAt: now, creator: c.principal.name}
		s.addStatusLocked(st)
	}
	st.state, st.name, st.targetURL, st.description, st.ref = body.State, body.Name, body.URL, body.Description, body.Refname
	st.updatedAt = now
	out := s.bbBuildJSONLocked(c.base(), st)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

func (s *Server) bbGetBuild(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	sha, ok := s.bbResolve(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	var out map[string]any
	for _, st := range s.statusesForLocked(r, sha) {
		if st.context == c.param("key") {
			out = s.bbBuildJSONLocked(c.base(), st)
		}
	}
	s.mu.Unlock()
	if out == nil {
		c.err(http.StatusNotFound, "Build status not found")
		return
	}
	c.json(http.StatusOK, out)
}

func (s *Server) bbListBuilds(c *reqCtx) {
	r, ok := s.bbRepo(c)
	if !ok {
		return
	}
	sha, ok := s.bbResolve(c, r)
	if !ok {
		return
	}
	pg := parsePage(c.r, "pagelen", 10, 100)
	s.mu.Lock()
	items := []any{}
	for _, st := range s.statusesForLocked(r, sha) {
		items = append(items, s.bbBuildJSONLocked(c.base(), st))
	}
	s.mu.Unlock()
	bbPage(c, items, pg, len(items))
}
