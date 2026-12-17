package scmserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const bbAPI = "/2.0"

// bbTask is a Bitbucket Cloud asynchronous merge task.
type bbTask struct {
	failure string
	status  string // PENDING | SUCCESS | FAILED
	prID    int64
	repoID  int64
}

var bbBuildStates = []string{"SUCCESSFUL", "FAILED", "INPROGRESS", "STOPPED"}

type bbHandler func(w http.ResponseWriter, r *http.Request, pr principal, rp *repo)

func (s *Server) registerBitbucket(mux *http.ServeMux) {
	mux.HandleFunc("GET "+bbAPI+"/user", s.rest(BitbucketCloud, func(w http.ResponseWriter, r *http.Request, pr principal) {
		writeJSON(w, http.StatusOK, bitbucketUserJSON(pr.name))
	}))
	const repoBase = bbAPI + "/repositories/{w}/{s}"
	mux.HandleFunc("GET "+repoBase, s.bbRepo(s.bbGetRepo))
	mux.HandleFunc("GET "+repoBase+"/{$}", s.bbRepo(s.bbGetRepo))
	mux.HandleFunc("GET "+repoBase+"/pullrequests", s.bbRepo(s.bbListPRs))
	mux.HandleFunc("GET "+repoBase+"/pullrequests/{$}", s.bbRepo(s.bbListPRs))
	mux.HandleFunc("POST "+repoBase+"/pullrequests", s.bbRepo(s.bbCreatePR))
	mux.HandleFunc("POST "+repoBase+"/pullrequests/{$}", s.bbRepo(s.bbCreatePR))
	mux.HandleFunc("GET "+repoBase+"/pullrequests/{id}", s.bbRepo(s.bbGetPR))
	mux.HandleFunc("PUT "+repoBase+"/pullrequests/{id}", s.bbRepo(s.bbUpdatePR))
	mux.HandleFunc("POST "+repoBase+"/pullrequests/{id}/decline", s.bbRepo(s.bbDecline))
	mux.HandleFunc("POST "+repoBase+"/pullrequests/{id}/merge", s.bbRepo(s.bbMerge))
	mux.HandleFunc("GET "+repoBase+"/pullrequests/{id}/merge/task-status/{task}", s.bbRepo(s.bbTaskStatus))
	mux.HandleFunc("GET "+repoBase+"/commit/{rev}", s.bbRepo(s.bbGetCommit))
	mux.HandleFunc("POST "+repoBase+"/commit/{rev}/statuses/build", s.bbRepo(s.bbCreateBuild))
	mux.HandleFunc("POST "+repoBase+"/commit/{rev}/statuses/build/{$}", s.bbRepo(s.bbCreateBuild))
	mux.HandleFunc("GET "+repoBase+"/commit/{rev}/statuses/build/{key}", s.bbRepo(s.bbGetBuild))
	mux.HandleFunc("GET "+repoBase+"/commit/{rev}/statuses", s.bbRepo(s.bbListBuilds))
}

func (s *Server) bbRepo(h bbHandler) http.HandlerFunc {
	return s.rest(BitbucketCloud, func(w http.ResponseWriter, r *http.Request, pr principal) {
		ws, slug := r.PathValue("w"), r.PathValue("s")
		rp := s.findRepo(BitbucketCloud, ws, "", slug)
		if rp == nil {
			writeBitbucketError(w, http.StatusNotFound, fmt.Sprintf("Repository %s/%s not found", ws, slug), nil)
			return
		}
		h(w, r, pr, rp)
	})
}

func bbPRNotFound(w http.ResponseWriter) {
	writeBitbucketError(w, http.StatusNotFound, "Pull request not found", nil)
}

func (s *Server) bbPR(w http.ResponseWriter, r *http.Request, rp *repo) (int64, bool) {
	n, err := strconv.Atoi(r.PathValue("id"))
	if err == nil {
		if id, ok := s.prIDByNumber(rp, n); ok {
			return id, true
		}
	}
	bbPRNotFound(w)
	return 0, false
}

func bbUUID(kind, key string) string {
	return "{" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("scmserver-"+kind+"-"+key)).String() + "}"
}

func bitbucketUserJSON(name string) map[string]any {
	return map[string]any{
		"type":         "user",
		"uuid":         bbUUID("user", name),
		"username":     name,
		"nickname":     name,
		"display_name": name,
		"account_id":   fmt.Sprintf("scmserver:%d", stableUserID(name)),
	}
}

func bitbucketRepoJSON(base string, rp *repo) map[string]any {
	return map[string]any{
		"type":       "repository",
		"full_name":  rp.fullName(),
		"name":       rp.name,
		"slug":       rp.name,
		"uuid":       rp.uuid,
		"scm":        "git",
		"is_private": true,
		"mainbranch": map[string]any{"name": rp.defaultBranch, "type": "branch"},
		"workspace":  map[string]any{"slug": rp.owner, "type": "workspace"},
		"links": map[string]any{
			"html":  map[string]any{"href": base + "/" + rp.fullName()},
			"self":  map[string]any{"href": base + bbAPI + "/repositories/" + rp.fullName()},
			"clone": []any{map[string]any{"name": "https", "href": cloneURL(base, rp)}},
		},
		"created_on": timeOrNil(rp.createdAt, layoutBitbucket),
	}
}

func bbBranchJSON(rp *repo, branch, sha string) map[string]any {
	var commit any
	if sha != "" {
		commit = map[string]any{"hash": abbrev(sha, 12), "type": "commit"}
	}
	return map[string]any{
		"branch":     map[string]any{"name": branch},
		"commit":     commit,
		"repository": map[string]any{"full_name": rp.fullName(), "name": rp.name, "uuid": rp.uuid, "type": "repository"},
	}
}

// bitbucketPRJSON renders a pull request (B-BB5).
func bitbucketPRJSON(base string, v prView) map[string]any {
	pr, rp := v.pr, v.rp
	state := "OPEN"
	switch pr.state {
	case stateClosed:
		state = "DECLINED"
	case stateMerged:
		state = "MERGED"
	}
	var mergeCommit any
	if pr.state == stateMerged && pr.mergeCommitSHA != "" {
		mergeCommit = map[string]any{"hash": abbrev(pr.mergeCommitSHA, 12), "type": "commit"}
	}
	return map[string]any{
		"type":                "pullrequest",
		"id":                  pr.number,
		"title":               pr.title,
		"description":         pr.body,
		"summary":             map[string]any{"raw": pr.body, "markup": "markdown"},
		"state":               state,
		"author":              bitbucketUserJSON(pr.author),
		"source":              bbBranchJSON(rp, pr.source, pr.headSHA),
		"destination":         bbBranchJSON(rp, pr.target, pr.baseSHA),
		"merge_commit":        mergeCommit,
		"close_source_branch": pr.closeSourceBranch,
		"created_on":          timeOrNil(pr.createdAt, layoutBitbucket),
		"updated_on":          timeOrNil(pr.updatedAt, layoutBitbucket),
		"comment_count":       0,
		"task_count":          0,
		"reason":              "",
		"links": map[string]any{
			"html": map[string]any{"href": base + "/" + rp.fullName() + "/pull-requests/" + strconv.Itoa(pr.number)},
			"self": map[string]any{"href": base + bbAPI + "/repositories/" + rp.fullName() + "/pullrequests/" + strconv.Itoa(pr.number)},
		},
	}
}

func (s *Server) bbWritePR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	v, ok := s.view(rp, id)
	if !ok {
		bbPRNotFound(w)
		return
	}
	writeJSON(w, status, bitbucketPRJSON(baseURL(r), v))
}

func (s *Server) bbGetRepo(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	writeJSON(w, http.StatusOK, bitbucketRepoJSON(baseURL(r), rp))
}

// ---- BBQL (B-BB2) ----

type bbqlTerm struct {
	field string
	op    string
	value string
}

func parseBBQL(q string) ([]bbqlTerm, error) {
	var terms []bbqlTerm
	rest := strings.TrimSpace(q)
	for rest != "" {
		// field
		i := strings.IndexAny(rest, " =!~")
		if i <= 0 {
			return nil, fmt.Errorf("invalid query %q", q)
		}
		field := rest[:i]
		rest = strings.TrimLeft(rest[i:], " ")
		op := ""
		for _, candidate := range []string{"!=", "!~", "=", "~"} {
			if strings.HasPrefix(rest, candidate) {
				op = candidate
				break
			}
		}
		if op == "" {
			return nil, fmt.Errorf("invalid operator in query %q", q)
		}
		rest = strings.TrimLeft(rest[len(op):], " ")
		if !strings.HasPrefix(rest, `"`) {
			return nil, fmt.Errorf("expected a quoted value in query %q", q)
		}
		// find closing quote honoring escapes
		end := -1
		for j := 1; j < len(rest); j++ {
			if rest[j] == '\\' {
				j++
				continue
			}
			if rest[j] == '"' {
				end = j
				break
			}
		}
		if end < 0 {
			return nil, fmt.Errorf("unterminated value in query %q", q)
		}
		value, err := strconv.Unquote(rest[:end+1])
		if err != nil {
			return nil, fmt.Errorf("invalid value in query %q: %w", q, err)
		}
		terms = append(terms, bbqlTerm{field: field, op: op, value: value})
		rest = strings.TrimLeft(rest[end+1:], " ")
		if rest == "" {
			break
		}
		if len(rest) < 4 || !strings.EqualFold(rest[:4], "AND ") {
			return nil, fmt.Errorf("only AND is supported in query %q", q)
		}
		rest = strings.TrimLeft(rest[4:], " ")
	}
	return terms, nil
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

func (t bbqlTerm) match(pr *pullRequest) bool {
	var actual string
	switch t.field {
	case "source.branch.name":
		actual = pr.source
	case "destination.branch.name":
		actual = pr.target
	case "state":
		actual = bbState(pr)
	case "id":
		actual = strconv.Itoa(pr.number)
	case "title":
		actual = pr.title
	case "author.nickname", "author.display_name":
		actual = pr.author
	default:
		return false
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

func (s *Server) bbListPRs(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	q := r.URL.Query()
	terms, err := parseBBQL(q.Get("q"))
	if err != nil {
		writeBitbucketError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	states := q["state"]
	hasStateTerm := slices.ContainsFunc(terms, func(t bbqlTerm) bool { return t.field == "state" })
	if len(states) == 0 && !hasStateTerm {
		states = []string{"OPEN"}
	}
	base := baseURL(r)
	s.mu.Lock()
	var views []prView
	prs := s.listVisibleLocked(rp)
	for i := len(prs) - 1; i >= 0; i-- {
		pr := prs[i]
		if len(states) > 0 && !slices.ContainsFunc(states, func(st string) bool { return strings.EqualFold(st, bbState(pr)) }) {
			continue
		}
		ok := true
		for _, t := range terms {
			if !t.match(pr) {
				ok = false
				break
			}
		}
		if ok {
			views = append(views, s.viewLocked(rp, pr))
		}
	}
	s.mu.Unlock()
	p := newPager(r, "pagelen", 10, 50, len(views))
	values := []any{}
	for _, v := range pageOf(p, views) {
		values = append(values, bitbucketPRJSON(base, v))
	}
	writeJSON(w, http.StatusOK, bbPage(r, p, values))
}

// bbPage renders a Bitbucket Cloud page envelope.
func bbPage(r *http.Request, p pager, values []any) map[string]any {
	link := func(page int) string {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(page))
		q.Set("pagelen", strconv.Itoa(p.perPage))
		return baseURL(r) + r.URL.Path + "?" + q.Encode()
	}
	m := map[string]any{
		"pagelen": p.perPage,
		"size":    p.total,
		"page":    p.page,
		"values":  values,
	}
	if p.page < p.totalPages {
		m["next"] = link(p.page + 1)
	}
	if p.page > 1 {
		m["previous"] = link(p.page - 1)
	}
	return m
}

type bbPRBody struct {
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Source      *struct {
		Branch *struct {
			Name string `json:"name"`
		} `json:"branch"`
	} `json:"source"`
	Destination *struct {
		Branch *struct {
			Name string `json:"name"`
		} `json:"branch"`
	} `json:"destination"`
	CloseSourceBranch *bool `json:"close_source_branch"`
}

func (b bbPRBody) sourceBranch() string {
	if b.Source != nil && b.Source.Branch != nil {
		return b.Source.Branch.Name
	}
	return ""
}

func (b bbPRBody) destBranch() string {
	if b.Destination != nil && b.Destination.Branch != nil {
		return b.Destination.Branch.Name
	}
	return ""
}

func (s *Server) bbCreatePR(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body bbPRBody
	if !decodeBody(w, r, BitbucketCloud, &body) {
		return
	}
	if body.Title == nil || strings.TrimSpace(*body.Title) == "" {
		writeBitbucketError(w, http.StatusBadRequest, "title: This field is required.",
			map[string]any{"title": []string{"This field is required."}})
		return
	}
	ctx := r.Context()
	src, dst := body.sourceBranch(), body.destBranch()
	if dst == "" {
		dst = rp.defaultBranch
	}
	headSHA, ok := branchSHA(ctx, rp.dir, src)
	if src == "" || !ok {
		writeBitbucketError(w, http.StatusBadRequest, "source: Branch not found",
			map[string]any{"source": []string{"Branch not found"}})
		return
	}
	baseSHA, ok := branchSHA(ctx, rp.dir, dst)
	if !ok {
		writeBitbucketError(w, http.StatusBadRequest, "destination: Branch not found",
			map[string]any{"destination": []string{"Branch not found"}})
		return
	}
	if src == dst || isAncestor(ctx, rp.dir, headSHA, baseSHA) {
		writeBitbucketError(w, http.StatusBadRequest, "There are no changes to be pulled", nil)
		return
	}
	desc := ""
	if body.Description != nil {
		desc = *body.Description
	}
	s.mu.Lock()
	if existing := s.openPRForLocked(rp, src, dst); existing != nil {
		existing.title = *body.Title
		if body.Description != nil {
			existing.body = desc
		}
		existing.updatedAt = s.now()
		id := existing.id
		s.mu.Unlock()
		s.bbWritePR(w, r, rp, id, http.StatusOK)
		return
	}
	s.mu.Unlock()
	id := s.createPR(ctx, rp, createPROptions{title: *body.Title, body: desc, source: src, target: dst, author: pr.name})
	if body.CloseSourceBranch != nil {
		s.mu.Lock()
		if p, ok := s.prs[id]; ok {
			p.closeSourceBranch = *body.CloseSourceBranch
		}
		s.mu.Unlock()
	}
	v, _ := s.view(rp, id)
	w.Header().Set("Location", baseURL(r)+bbAPI+"/repositories/"+rp.fullName()+"/pullrequests/"+strconv.Itoa(v.pr.number))
	writeJSON(w, http.StatusCreated, bitbucketPRJSON(baseURL(r), v))
}

func (s *Server) bbGetPR(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbPR(w, r, rp)
	if !ok {
		return
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbUpdatePR(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbPR(w, r, rp)
	if !ok {
		return
	}
	var body bbPRBody
	if !decodeBody(w, r, BitbucketCloud, &body) {
		return
	}
	snap := s.prSnapshot(id)
	if snap == nil {
		bbPRNotFound(w)
		return
	}
	if !snap.isOpen() {
		writeBitbucketError(w, http.StatusBadRequest, "Only open pull requests can be updated.", nil)
		return
	}
	ctx := r.Context()
	dst := body.destBranch()
	if dst != "" && dst != snap.target {
		if _, ok := branchSHA(ctx, rp.dir, dst); !ok {
			writeBitbucketError(w, http.StatusBadRequest, "destination: Branch not found",
				map[string]any{"destination": []string{"Branch not found"}})
			return
		}
	}
	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		if body.Title != nil && *body.Title != "" {
			p.title = *body.Title
		}
		if body.Description != nil {
			p.body = *body.Description
		}
		if body.CloseSourceBranch != nil {
			p.closeSourceBranch = *body.CloseSourceBranch
		}
		p.updatedAt = s.now()
	}
	s.mu.Unlock()
	if dst != "" && dst != snap.target {
		s.retargetPR(ctx, rp, id, dst)
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbDecline(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbPR(w, r, rp)
	if !ok {
		return
	}
	if err := s.closePR(r.Context(), rp, id); err != nil {
		writeBitbucketError(w, http.StatusBadRequest, "Only open pull requests can be declined.", nil)
		return
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

func (s *Server) bbTaskURL(base string, rp *repo, number int, task string) string {
	return fmt.Sprintf("%s%s/repositories/%s/pullrequests/%d/merge/task-status/%s", base, bbAPI, rp.fullName(), number, task)
}

// bbMerge implements B-BB3.
func (s *Server) bbMerge(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	id, ok := s.bbPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		MergeStrategy     string `json:"merge_strategy"`
		Message           string `json:"message"`
		CloseSourceBranch bool   `json:"close_source_branch"`
	}
	if !decodeBody(w, r, BitbucketCloud, &body) {
		return
	}
	squash := false
	switch body.MergeStrategy {
	case "", "merge_commit":
	case "squash":
		squash = true
	case "fast_forward":
		writeBitbucketError(w, http.StatusBadRequest, "fast_forward is not an allowed merge strategy for this repository.", nil)
		return
	default:
		writeBitbucketError(w, http.StatusBadRequest, body.MergeStrategy+" is not a valid choice.",
			map[string]any{"merge_strategy": []string{body.MergeStrategy + " is not a valid choice."}})
		return
	}
	base := baseURL(r)
	s.mu.Lock()
	p, ok := s.prs[id]
	if !ok {
		s.mu.Unlock()
		bbPRNotFound(w)
		return
	}
	if p.asyncMerge != nil {
		loc := s.bbTaskURL(base, rp, p.number, p.asyncMerge.task)
		s.mu.Unlock()
		w.Header().Set("Location", loc)
		writeEmpty(w, http.StatusAccepted)
		return
	}
	switch p.state {
	case stateMerged:
		s.mu.Unlock()
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge a pull request that has already been merged.", nil)
		return
	case stateClosed:
		s.mu.Unlock()
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge a declined pull request.", nil)
		return
	}
	if p.conflicts {
		s.mu.Unlock()
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.", nil)
		return
	}
	if missing := s.missingRequiredLocked(rp, p); len(missing) > 0 {
		n := len(s.requiredContextsLocked(rp, p))
		s.mu.Unlock()
		writeBitbucketError(w, http.StatusBadRequest, fmt.Sprintf("You can't merge until you have %d successful builds.", n), nil)
		return
	}
	b := s.behaviorLocked(BitbucketCloud)
	if b.AsyncMergeDelay.Duration > 0 || r.URL.Query().Get("async") == "true" {
		task := uuid.NewString()
		p.asyncMerge = &asyncMerge{
			due: s.now().Add(b.AsyncMergeDelay.Duration), task: task, author: pr.name, message: body.Message, squash: squash,
		}
		p.closeSourceBranch = body.CloseSourceBranch
		s.bbTasks[task] = &bbTask{status: "PENDING", prID: id, repoID: rp.id}
		loc := s.bbTaskURL(base, rp, p.number, task)
		s.mu.Unlock()
		w.Header().Set("Location", loc)
		writeEmpty(w, http.StatusAccepted)
		return
	}
	p.closeSourceBranch = body.CloseSourceBranch
	s.mu.Unlock()
	_, err := s.landMerge(r.Context(), rp, id, mergeOptions{author: pr.name, message: body.Message, squash: squash})
	switch {
	case errors.Is(err, errMergeConflict):
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.", nil)
		return
	case err != nil:
		writeBitbucketError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	s.bbWritePR(w, r, rp, id, http.StatusOK)
}

// landAsyncMerge lands a due Bitbucket Cloud async merge.
func (s *Server) landAsyncMerge(ctx context.Context, rp *repo, prID int64) {
	s.mu.Lock()
	p, ok := s.prs[prID]
	if !ok || p.asyncMerge == nil {
		s.mu.Unlock()
		return
	}
	am := *p.asyncMerge
	s.mu.Unlock()
	_, err := s.landMerge(ctx, rp, prID, mergeOptions{author: am.author, message: am.message, squash: am.squash})
	s.mu.Lock()
	defer s.mu.Unlock()
	task := s.bbTasks[am.task]
	if err != nil {
		if p, ok := s.prs[prID]; ok && p.asyncMerge != nil && p.asyncMerge.task == am.task {
			p.asyncMerge = nil
		}
		if task != nil {
			task.status = "FAILED"
			task.failure = err.Error()
			if errors.Is(err, errMergeConflict) {
				task.failure = "You can't merge until you resolve all merge conflicts."
			}
		}
		return
	}
	if task != nil {
		task.status = "SUCCESS"
	}
}

func (s *Server) bbTaskStatus(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.bbPR(w, r, rp)
	if !ok {
		return
	}
	s.mu.Lock()
	task, ok := s.bbTasks[r.PathValue("task")]
	var t bbTask
	if ok {
		t = *task
	}
	s.mu.Unlock()
	if !ok || t.prID != id {
		writeBitbucketError(w, http.StatusNotFound, "Task not found", nil)
		return
	}
	switch t.status {
	case "SUCCESS":
		v, _ := s.view(rp, id)
		writeJSON(w, http.StatusOK, map[string]any{"task_status": "SUCCESS", "merge_result": bitbucketPRJSON(baseURL(r), v)})
	case "FAILED":
		writeBitbucketError(w, http.StatusBadRequest, t.failure, nil)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"task_status": "PENDING"})
	}
}

// ---- commits and build statuses ----

func (s *Server) bbGetCommit(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	c, ok := readCommit(r.Context(), rp.dir, r.PathValue("rev"))
	if !ok {
		writeBitbucketError(w, http.StatusNotFound, "Commit not found", nil)
		return
	}
	parents := []any{}
	for _, p := range c.parents {
		parents = append(parents, map[string]any{"hash": p, "type": "commit"})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"type":       "commit",
		"hash":       c.sha,
		"message":    c.message + "\n",
		"date":       timeOrNil(c.committerDate, layoutBitbucket),
		"author":     map[string]any{"raw": c.authorName + " <" + c.authorEmail + ">", "type": "author"},
		"parents":    parents,
		"repository": map[string]any{"full_name": rp.fullName(), "uuid": rp.uuid, "type": "repository"},
		"links":      map[string]any{"html": map[string]any{"href": baseURL(r) + "/" + rp.fullName() + "/commits/" + c.sha}},
	})
}

func bbBuildJSON(base string, rp *repo, cs commitStatus) map[string]any {
	return map[string]any{
		"type":        "build",
		"key":         cs.context,
		"state":       cs.state,
		"name":        cs.name,
		"url":         cs.targetURL,
		"description": cs.description,
		"refname":     nilIfEmpty(cs.ref),
		"uuid":        bbUUID("status", strconv.FormatInt(cs.id, 10)),
		"created_on":  timeOrNil(cs.createdAt, layoutBitbucket),
		"updated_on":  timeOrNil(cs.updatedAt, layoutBitbucket),
		"commit":      map[string]any{"hash": cs.sha, "type": "commit"},
		"repository":  map[string]any{"full_name": rp.fullName(), "uuid": rp.uuid, "type": "repository"},
		"links": map[string]any{
			"self": map[string]any{"href": base + bbAPI + "/repositories/" + rp.fullName() + "/commit/" + cs.sha + "/statuses/build/" + cs.context},
		},
	}
}

func (s *Server) bbResolve(w http.ResponseWriter, r *http.Request, rp *repo) (string, bool) {
	sha, ok := resolveCommit(r.Context(), rp.dir, r.PathValue("rev"))
	if !ok {
		writeBitbucketError(w, http.StatusNotFound, "Commit not found", nil)
		return "", false
	}
	return sha, true
}

func (s *Server) bbCreateBuild(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	var body struct {
		Key         string `json:"key"`
		State       string `json:"state"`
		Name        string `json:"name"`
		URL         string `json:"url"`
		Description string `json:"description"`
		Refname     string `json:"refname"`
	}
	if !decodeBody(w, r, BitbucketCloud, &body) {
		return
	}
	if body.Key == "" {
		writeBitbucketError(w, http.StatusBadRequest, "key: This field is required.", map[string]any{"key": []string{"This field is required."}})
		return
	}
	if len(body.Key) > 40 {
		writeBitbucketError(w, http.StatusBadRequest, "key: Ensure this value has at most 40 characters.",
			map[string]any{"key": []string{"Ensure this value has at most 40 characters."}})
		return
	}
	if !slices.Contains(bbBuildStates, body.State) {
		writeBitbucketError(w, http.StatusBadRequest, "state: "+body.State+" is not a valid choice.",
			map[string]any{"state": []string{body.State + " is not a valid choice."}})
		return
	}
	sha, ok := s.bbResolve(w, r, rp)
	if !ok {
		return
	}
	s.mu.Lock()
	var cs *commitStatus
	for _, existing := range s.statusesForLocked(rp, sha) {
		if existing.context == body.Key {
			cs = existing
		}
	}
	if cs == nil {
		cs = s.addStatusLocked(&commitStatus{repoID: rp.id, sha: sha, context: body.Key})
	} else {
		cs.updatedAt = s.now()
	}
	cs.state = body.State
	cs.name = body.Name
	cs.targetURL = body.URL
	cs.description = body.Description
	cs.ref = body.Refname
	c := *cs
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, bbBuildJSON(baseURL(r), rp, c))
}

func (s *Server) bbGetBuild(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	sha, ok := s.bbResolve(w, r, rp)
	if !ok {
		return
	}
	key := r.PathValue("key")
	s.mu.Lock()
	var found *commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		if cs.context == key {
			c := *cs
			found = &c
		}
	}
	s.mu.Unlock()
	if found == nil {
		writeBitbucketError(w, http.StatusNotFound, "Build status not found", nil)
		return
	}
	writeJSON(w, http.StatusOK, bbBuildJSON(baseURL(r), rp, *found))
}

func (s *Server) bbListBuilds(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	sha, ok := s.bbResolve(w, r, rp)
	if !ok {
		return
	}
	s.mu.Lock()
	var list []commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		list = append(list, *cs)
	}
	s.mu.Unlock()
	p := newPager(r, "pagelen", 10, 100, len(list))
	values := []any{}
	for _, cs := range pageOf(p, list) {
		values = append(values, bbBuildJSON(baseURL(r), rp, cs))
	}
	writeJSON(w, http.StatusOK, bbPage(r, p, values))
}
