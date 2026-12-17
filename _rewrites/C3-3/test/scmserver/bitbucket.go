package scmserver

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const bbPrefix = "/2.0"

// registerBitbucket registers the Bitbucket Cloud REST routes (B-BB).
func (s *Server) registerBitbucket(mux *http.ServeMux) {
	p := BitbucketCloud
	s.handle(mux, p, "GET "+bbPrefix+"/user", func(w http.ResponseWriter, _ *http.Request, pr *principal) {
		writeJSON(w, http.StatusOK, bitbucketUser(pr.name))
	})
	repoBase := bbPrefix + "/repositories/{workspace}/{slug}"
	s.handle(mux, p, "GET "+repoBase, s.bbRepoHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
		writeJSON(w, http.StatusOK, bitbucketRepoJSON(rp, requestBase(r)))
	}))
	s.handle(mux, p, "GET "+repoBase+"/pullrequests", s.bbRepoHandler(s.bbListPRs))
	s.handle(mux, p, "GET "+repoBase+"/pullrequests/{$}", s.bbRepoHandler(s.bbListPRs))
	s.handle(mux, p, "POST "+repoBase+"/pullrequests", s.bbRepoHandler(s.bbCreatePR))
	s.handle(mux, p, "POST "+repoBase+"/pullrequests/{$}", s.bbRepoHandler(s.bbCreatePR))
	s.handle(mux, p, "GET "+repoBase+"/pullrequests/{id}", s.bbPRHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
		s.bbWritePR(w, r, http.StatusOK, pr)
	}))
	s.handle(mux, p, "PUT "+repoBase+"/pullrequests/{id}", s.bbPRHandler(s.bbUpdatePR))
	s.handle(mux, p, "POST "+repoBase+"/pullrequests/{id}/decline", s.bbPRHandler(s.bbDeclinePR))
	s.handle(mux, p, "POST "+repoBase+"/pullrequests/{id}/merge", s.bbPRHandler(s.bbMergePR))
	s.handle(mux, p, "GET "+repoBase+"/pullrequests/{id}/merge/task-status/{task}", s.bbPRHandler(s.bbTaskStatus))
	s.handle(mux, p, "GET "+repoBase+"/commit/{rev}", s.bbRepoHandler(s.bbGetCommit))
	s.handle(mux, p, "POST "+repoBase+"/commit/{rev}/statuses/build", s.bbRepoHandler(s.bbCreateStatus))
	s.handle(mux, p, "POST "+repoBase+"/commit/{rev}/statuses/build/{$}", s.bbRepoHandler(s.bbCreateStatus))
	s.handle(mux, p, "GET "+repoBase+"/commit/{rev}/statuses/build/{key}", s.bbRepoHandler(s.bbGetStatus))
	s.handle(mux, p, "GET "+repoBase+"/commit/{rev}/statuses", s.bbRepoHandler(s.bbListStatuses))
	s.handle(mux, p, "GET "+repoBase+"/commit/{rev}/statuses/{$}", s.bbRepoHandler(s.bbListStatuses))
}

func (s *Server) bbRepoHandler(h func(http.ResponseWriter, *http.Request, *principal, *repo)) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, pr *principal) {
		ws, slug := r.PathValue("workspace"), r.PathValue("slug")
		rp := s.findRepo(BitbucketCloud, ws, "", slug)
		if rp == nil {
			writeBitbucketError(w, http.StatusNotFound, "Repository "+ws+"/"+slug+" not found", nil)
			return
		}
		h(w, r, pr, rp)
	}
}

func (s *Server) bbPRHandler(h func(http.ResponseWriter, *http.Request, *principal, *pullRequest)) authedHandler {
	return s.bbRepoHandler(func(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
		n, ok := pathInt(r, "id")
		var pr *pullRequest
		if ok {
			s.mu.Lock()
			pr = s.prByNumberLocked(rp, n)
			s.mu.Unlock()
		}
		if pr == nil {
			writeBitbucketError(w, http.StatusNotFound, "Pull request not found", nil)
			return
		}
		h(w, r, p, pr)
	})
}

// ---- JSON ----

// bitbucketUser renders a Bitbucket Cloud account.
func bitbucketUser(name string) obj {
	return obj{
		"type":         "user",
		"uuid":         "{" + uuid.NewSHA1(uuid.NameSpaceOID, []byte("bb-user:"+name)).String() + "}",
		"username":     name,
		"nickname":     name,
		"display_name": name,
		"account_id":   "557058:" + uuid.NewSHA1(uuid.NameSpaceOID, []byte("bb-account:"+name)).String(),
	}
}

// bitbucketRepoJSON renders a Bitbucket Cloud repository.
func bitbucketRepoJSON(r *repo, base string) obj {
	full := r.fullName()
	return obj{
		"type":       "repository",
		"full_name":  full,
		"name":       r.name,
		"slug":       r.name,
		"uuid":       r.uuid,
		"is_private": true,
		"scm":        "git",
		"mainbranch": obj{"name": r.defaultBranch, "type": "branch"},
		"workspace":  obj{"slug": r.owner, "type": "workspace"},
		"links": obj{
			"html":  obj{"href": base + "/" + full},
			"self":  obj{"href": base + bbPrefix + "/repositories/" + full},
			"clone": []obj{{"name": "https", "href": base + "/" + full + ".git"}},
		},
		"created_on": fmtTime(BitbucketCloud, r.createdAt),
	}
}

func bbBranchSide(r *repo, branch, sha, base string) obj {
	side := obj{
		"branch":     obj{"name": branch},
		"repository": obj{"type": "repository", "full_name": r.fullName(), "name": r.name, "uuid": r.uuid},
	}
	if sha != "" {
		side["commit"] = obj{"hash": shortSHA(sha, 12), "type": "commit",
			"links": obj{"self": obj{"href": base + bbPrefix + "/repositories/" + r.fullName() + "/commit/" + shortSHA(sha, 12)}}}
	}
	return side
}

// bbPullLocked renders a Bitbucket Cloud pull request (B-BB5). Callers hold s.mu.
func (s *Server) bbPullLocked(pr *pullRequest, base string) obj {
	r := pr.repo
	state := "OPEN"
	switch pr.state {
	case stateClosed:
		state = "DECLINED"
	case stateMerged:
		state = "MERGED"
	}
	full := r.fullName()
	n := strconv.Itoa(pr.number)
	var mergeCommit, closedBy any
	if pr.state == stateMerged && pr.mergeCommitSHA != "" {
		mergeCommit = obj{"hash": shortSHA(pr.mergeCommitSHA, 12), "type": "commit"}
	}
	if pr.state != stateOpen {
		closedBy = bitbucketUser(pr.author)
	}
	return obj{
		"type":                "pullrequest",
		"id":                  pr.number,
		"title":               pr.title,
		"description":         pr.body,
		"summary":             obj{"raw": pr.body, "markup": "markdown"},
		"state":               state,
		"author":              bitbucketUser(pr.author),
		"source":              bbBranchSide(r, pr.source, pr.headSHA, base),
		"destination":         bbBranchSide(r, pr.target, pr.baseSHA, base),
		"merge_commit":        mergeCommit,
		"closed_by":           closedBy,
		"created_on":          fmtTime(BitbucketCloud, pr.createdAt),
		"updated_on":          fmtTime(BitbucketCloud, pr.updatedAt),
		"close_source_branch": pr.closeSourceBranch,
		"comment_count":       0,
		"task_count":          0,
		"reason":              "",
		"links": obj{
			"html":  obj{"href": base + "/" + full + "/pull-requests/" + n},
			"self":  obj{"href": base + bbPrefix + "/repositories/" + full + "/pullrequests/" + n},
			"merge": obj{"href": base + bbPrefix + "/repositories/" + full + "/pullrequests/" + n + "/merge"},
		},
	}
}

func (s *Server) bbWritePR(w http.ResponseWriter, r *http.Request, status int, pr *pullRequest) {
	s.mu.Lock()
	out := s.bbPullLocked(pr, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// ---- BBQL (B-BB2) ----

type bbqlTerm struct {
	field, op, value string
}

var bbqlTermRe = regexp.MustCompile(`^\s*([A-Za-z_.]+)\s*(!=|!~|=|~)\s*(?:"((?:[^"\\]|\\.)*)"|([^\s"]+))\s*`)

var bbqlAndRe = regexp.MustCompile(`(?i)^AND\s+`)

// parseBBQL parses terms joined by AND.
func parseBBQL(q string) ([]bbqlTerm, error) {
	var terms []bbqlTerm
	rest := strings.TrimSpace(q)
	for rest != "" {
		m := bbqlTermRe.FindStringSubmatchIndex(rest)
		if m == nil {
			return nil, errors.New("Invalid query: " + q)
		}
		sub := bbqlTermRe.FindStringSubmatch(rest)
		value := sub[4]
		if m[6] >= 0 {
			v, err := strconv.Unquote(`"` + sub[3] + `"`)
			if err != nil {
				return nil, errors.New("Invalid query: " + q)
			}
			value = v
		}
		terms = append(terms, bbqlTerm{field: strings.ToLower(sub[1]), op: sub[2], value: value})
		rest = strings.TrimSpace(rest[m[1]:])
		if rest == "" {
			break
		}
		loc := bbqlAndRe.FindStringIndex(rest)
		if loc == nil {
			return nil, errors.New("Invalid query: " + q)
		}
		rest = rest[loc[1]:]
	}
	return terms, nil
}

func bbState(pr *pullRequest) string {
	switch pr.state {
	case stateClosed:
		return "DECLINED"
	case stateMerged:
		return "MERGED"
	}
	return "OPEN"
}

// matchBBQL reports whether pr matches every term.
func matchBBQL(pr *pullRequest, terms []bbqlTerm) bool {
	for _, t := range terms {
		var v string
		switch t.field {
		case "source.branch.name":
			v = pr.source
		case "destination.branch.name":
			v = pr.target
		case "state":
			v = bbState(pr)
		case "id":
			v = strconv.Itoa(pr.number)
		case "title":
			v = pr.title
		case "author.nickname", "author.display_name", "author.username":
			v = pr.author
		default:
			return false
		}
		var ok bool
		switch t.op {
		case "=":
			ok = v == t.value
			if t.field == "state" {
				ok = strings.EqualFold(v, t.value)
			}
		case "!=":
			ok = v != t.value
			if t.field == "state" {
				ok = !strings.EqualFold(v, t.value)
			}
		case "~":
			ok = strings.Contains(strings.ToLower(v), strings.ToLower(t.value))
		case "!~":
			ok = !strings.Contains(strings.ToLower(v), strings.ToLower(t.value))
		}
		if !ok {
			return false
		}
	}
	return true
}

// ---- pull requests ----

func (s *Server) bbListPRs(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	q := r.URL.Query()
	terms, err := parseBBQL(q.Get("q"))
	if err != nil {
		writeBitbucketError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	states := q["state"]
	hasStateTerm := false
	for _, t := range terms {
		if t.field == "state" {
			hasStateTerm = true
		}
	}
	if len(states) == 0 && !hasStateTerm {
		states = []string{"OPEN"}
	}
	pg := parsePage(r, "pagelen", 10, 50)
	base := requestBase(r)
	s.mu.Lock()
	var matched []*pullRequest
	for _, pr := range reverse(s.listablePRsLocked(rp)) {
		if len(states) > 0 {
			ok := false
			for _, st := range states {
				if strings.EqualFold(st, bbState(pr)) {
					ok = true
				}
			}
			if !ok {
				continue
			}
		}
		if !matchBBQL(pr, terms) {
			continue
		}
		matched = append(matched, pr)
	}
	values := make([]obj, 0, len(matched))
	for _, pr := range pageSlice(matched, pg) {
		values = append(values, s.bbPullLocked(pr, base))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, bbPage(r, pg, len(matched), values))
}

// bbPage renders a Bitbucket Cloud page envelope.
func bbPage(r *http.Request, pg pageRequest, total int, values []obj) obj {
	out := obj{"pagelen": pg.perPage, "size": total, "page": pg.page, "values": values}
	link := func(page int) string {
		u := url.URL{Scheme: "https", Host: r.Host, Path: r.URL.Path}
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(page))
		q.Set("pagelen", strconv.Itoa(pg.perPage))
		u.RawQuery = q.Encode()
		return u.String()
	}
	if pg.page < pg.totalPages(total) {
		out["next"] = link(pg.page + 1)
	}
	if pg.page > 1 {
		out["previous"] = link(pg.page - 1)
	}
	return out
}

type bbBranchRef struct {
	Branch *struct {
		Name string `json:"name"`
	} `json:"branch"`
}

func (b *bbBranchRef) name() string {
	if b == nil || b.Branch == nil {
		return ""
	}
	return b.Branch.Name
}

func (s *Server) bbCreatePR(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body struct {
		Title             string       `json:"title"`
		Description       string       `json:"description"`
		Source            *bbBranchRef `json:"source"`
		Destination       *bbBranchRef `json:"destination"`
		CloseSourceBranch bool         `json:"close_source_branch"`
	}
	if !decodeProviderBody(w, r, BitbucketCloud, &body) {
		return
	}
	if body.Title == "" {
		writeBitbucketError(w, http.StatusBadRequest, "title: This field is required.", map[string][]string{"title": {"This field is required."}})
		return
	}
	source := body.Source.name()
	target := body.Destination.name()
	if target == "" {
		target = rp.defaultBranch
	}
	headSHA := s.branchSHA(rp.dir, source)
	if source == "" || headSHA == "" {
		writeBitbucketError(w, http.StatusBadRequest, "source: Branch not found", map[string][]string{"source": {"Branch not found"}})
		return
	}
	baseSHA := s.branchSHA(rp.dir, target)
	if baseSHA == "" {
		writeBitbucketError(w, http.StatusBadRequest, "destination: Branch not found", map[string][]string{"destination": {"Branch not found"}})
		return
	}
	if s.isAncestor(rp.dir, headSHA, baseSHA) {
		writeBitbucketError(w, http.StatusBadRequest, "There are no changes to be pulled", nil)
		return
	}
	pr, err := s.createPR(rp, p.name, body.Title, body.Description, source, target, nil)
	if err != nil {
		var dup *duplicatePRError
		if errors.As(err, &dup) {
			existing := dup.existing
			s.mu.Lock()
			existing.title = body.Title
			existing.body = body.Description
			existing.updatedAt = s.now()
			s.mu.Unlock()
			s.bbWritePR(w, r, http.StatusOK, existing)
			return
		}
		writeBitbucketError(w, http.StatusInternalServerError, err.Error(), nil)
		return
	}
	s.mu.Lock()
	pr.closeSourceBranch = body.CloseSourceBranch
	s.mu.Unlock()
	w.Header().Set("Location", requestBase(r)+bbPrefix+"/repositories/"+rp.fullName()+"/pullrequests/"+strconv.Itoa(pr.number))
	s.bbWritePR(w, r, http.StatusCreated, pr)
}

func (s *Server) bbUpdatePR(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	var body struct {
		Title       *string      `json:"title"`
		Description *string      `json:"description"`
		Destination *bbBranchRef `json:"destination"`
	}
	if !decodeProviderBody(w, r, BitbucketCloud, &body) {
		return
	}
	s.mu.Lock()
	open := pr.state == stateOpen
	s.mu.Unlock()
	if !open {
		writeBitbucketError(w, http.StatusBadRequest, "Only open pull requests can be updated.", nil)
		return
	}
	target := body.Destination.name()
	if target != "" && s.branchSHA(pr.repo.dir, target) == "" {
		writeBitbucketError(w, http.StatusBadRequest, "destination: Branch not found", map[string][]string{"destination": {"Branch not found"}})
		return
	}
	s.mu.Lock()
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
	}
	if body.Description != nil {
		pr.body = *body.Description
	}
	pr.updatedAt = s.now()
	s.mu.Unlock()
	if target != "" {
		s.retarget(pr, target)
	}
	s.bbWritePR(w, r, http.StatusOK, pr)
}

func (s *Server) bbDeclinePR(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	if err := s.closePR(pr, p.name); err != nil {
		writeBitbucketError(w, http.StatusBadRequest, "Only open pull requests can be declined.", nil)
		return
	}
	s.bbWritePR(w, r, http.StatusOK, pr)
}

func (s *Server) bbTaskLocation(r *http.Request, pr *pullRequest, task string) string {
	return requestBase(r) + bbPrefix + "/repositories/" + pr.repo.fullName() + "/pullrequests/" +
		strconv.Itoa(pr.number) + "/merge/task-status/" + task
}

func (s *Server) bbMergePR(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	var body struct {
		MergeStrategy     string `json:"merge_strategy"`
		Message           string `json:"message"`
		CloseSourceBranch bool   `json:"close_source_branch"`
	}
	if !decodeProviderBody(w, r, BitbucketCloud, &body) {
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
			map[string][]string{"merge_strategy": {body.MergeStrategy + " is not a valid choice."}})
		return
	}
	s.mu.Lock()
	if am := pr.asyncMerge; am != nil {
		loc := s.bbTaskLocation(r, pr, am.taskID)
		s.mu.Unlock()
		w.Header().Set("Location", loc)
		writeEmpty(w, http.StatusAccepted)
		return
	}
	state := pr.state
	s.mu.Unlock()
	switch state {
	case stateMerged:
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge a pull request that is already merged.", nil)
		return
	case stateClosed:
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge a declined pull request.", nil)
		return
	}
	s.refresh(pr)
	s.mu.Lock()
	conflicts := pr.conflicts
	missing, _ := s.requiredReportLocked(pr)
	required := len(pr.repo.protection[pr.target])
	mergeMsg, squashMsg := defaultMergeMessages(pr, body.Message)
	s.mu.Unlock()
	if conflicts {
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.", nil)
		return
	}
	if len(missing) > 0 {
		writeBitbucketError(w, http.StatusBadRequest, "You can't merge until you have "+strconv.Itoa(required)+" successful builds.", nil)
		return
	}
	delay := s.Behavior(BitbucketCloud).AsyncMergeDelay.Duration
	if delay > 0 || r.URL.Query().Get("async") == "true" {
		taskID := uuid.NewString()
		s.mu.Lock()
		if pr.asyncMerge == nil {
			pr.asyncMerge = &asyncMerge{due: s.now().Add(delay), taskID: taskID, author: p.name, message: body.Message, squash: squash}
			pr.closeSourceBranch = body.CloseSourceBranch
			s.bbTasks[taskID] = &bbTask{prID: pr.id}
		}
		loc := s.bbTaskLocation(r, pr, pr.asyncMerge.taskID)
		s.mu.Unlock()
		w.Header().Set("Location", loc)
		writeEmpty(w, http.StatusAccepted)
		return
	}
	if err := s.landMerge(pr, mergeOptions{author: p.name, mergeMsg: mergeMsg, squashMsg: squashMsg, squash: squash}); err != nil {
		if errors.Is(err, errMergeConflict) {
			writeBitbucketError(w, http.StatusBadRequest, "You can't merge until you resolve all merge conflicts.", nil)
			return
		}
		writeBitbucketError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	s.bbWritePR(w, r, http.StatusOK, pr)
}

func (s *Server) bbTaskStatus(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	s.mu.Lock()
	task := s.bbTasks[r.PathValue("task")]
	if task == nil || task.prID != pr.id {
		s.mu.Unlock()
		writeBitbucketError(w, http.StatusNotFound, "Task not found", nil)
		return
	}
	switch {
	case !task.done:
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, obj{"task_status": "PENDING"})
	case task.err != "":
		msg := task.err
		s.mu.Unlock()
		writeBitbucketError(w, http.StatusBadRequest, msg, nil)
	default:
		out := s.bbPullLocked(pr, requestBase(r))
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, obj{"task_status": "SUCCESS", "merge_result": out})
	}
}

// runDueAsyncMerges lands every pending Bitbucket Cloud merge task that is due (B-BB6).
func (s *Server) runDueAsyncMerges() {
	now := s.now()
	s.mu.Lock()
	var due []*pullRequest
	for _, pr := range s.prs {
		if pr.asyncMerge != nil && !now.Before(pr.asyncMerge.due) {
			due = append(due, pr)
		}
	}
	s.mu.Unlock()
	for _, pr := range due {
		s.mu.Lock()
		am := pr.asyncMerge
		if am == nil {
			s.mu.Unlock()
			continue
		}
		mergeMsg, squashMsg := defaultMergeMessages(pr, am.message)
		s.mu.Unlock()
		err := s.landMerge(pr, mergeOptions{author: am.author, mergeMsg: mergeMsg, squashMsg: squashMsg, squash: am.squash})
		s.mu.Lock()
		if task := s.bbTasks[am.taskID]; task != nil {
			task.done = true
			if err != nil {
				task.err = err.Error()
				if errors.Is(err, errMergeConflict) {
					task.err = "You can't merge until you resolve all merge conflicts."
				}
			}
		}
		if pr.asyncMerge == am {
			pr.asyncMerge = nil
		}
		s.mu.Unlock()
	}
}

// ---- commits and build statuses ----

func (s *Server) bbGetCommit(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	rev := r.PathValue("rev")
	c, ok := s.commitInfo(rp.dir, rev)
	if !ok {
		writeBitbucketError(w, http.StatusNotFound, "Commit not found", nil)
		return
	}
	base := requestBase(r)
	parents := make([]obj, 0, len(c.parents))
	for _, p := range c.parents {
		parents = append(parents, obj{"hash": p, "type": "commit"})
	}
	writeJSON(w, http.StatusOK, obj{
		"type":       "commit",
		"hash":       c.sha,
		"message":    c.message + "\n",
		"date":       fmtTime(BitbucketCloud, c.date),
		"author":     obj{"type": "author", "raw": c.authorName + " <" + c.authorEmail + ">"},
		"parents":    parents,
		"repository": obj{"type": "repository", "full_name": rp.fullName(), "name": rp.name, "uuid": rp.uuid},
		"links": obj{
			"self": obj{"href": base + bbPrefix + "/repositories/" + rp.fullName() + "/commit/" + c.sha},
			"html": obj{"href": base + "/" + rp.fullName() + "/commits/" + c.sha},
		},
	})
}

func bbStatusJSON(cs *commitStatus, rp *repo, base string) obj {
	return obj{
		"type":        "build",
		"key":         cs.context,
		"state":       cs.state,
		"name":        cs.name,
		"url":         cs.targetURL,
		"description": cs.description,
		"refname":     cs.ref,
		"created_on":  fmtTime(BitbucketCloud, cs.createdAt),
		"updated_on":  fmtTime(BitbucketCloud, cs.updatedAt),
		"commit":      obj{"hash": cs.sha, "type": "commit"},
		"links": obj{
			"self": obj{"href": base + bbPrefix + "/repositories/" + rp.fullName() + "/commit/" + cs.sha + "/statuses/build/" + url.PathEscape(cs.context)},
		},
	}
}

func (s *Server) bbCreateStatus(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body struct {
		Key         string `json:"key"`
		State       string `json:"state"`
		Name        string `json:"name"`
		URL         string `json:"url"`
		Description string `json:"description"`
		Refname     string `json:"refname"`
	}
	if !decodeProviderBody(w, r, BitbucketCloud, &body) {
		return
	}
	if body.Key == "" {
		writeBitbucketError(w, http.StatusBadRequest, "key: This field is required.", map[string][]string{"key": {"This field is required."}})
		return
	}
	if len(body.Key) > 40 {
		writeBitbucketError(w, http.StatusBadRequest, "key: Ensure this value has at most 40 characters.",
			map[string][]string{"key": {"Ensure this value has at most 40 characters."}})
		return
	}
	switch body.State {
	case "SUCCESSFUL", "FAILED", "INPROGRESS", "STOPPED":
	default:
		writeBitbucketError(w, http.StatusBadRequest, "state: "+body.State+" is not a valid choice.",
			map[string][]string{"state": {body.State + " is not a valid choice."}})
		return
	}
	rev := r.PathValue("rev")
	sha := s.resolveCommit(rp.dir, rev)
	if sha == "" {
		writeBitbucketError(w, http.StatusNotFound, "Commit not found", nil)
		return
	}
	now := s.now()
	s.mu.Lock()
	cs := s.latestStatusLocked(rp.id, sha, body.Key, nil)
	if cs == nil {
		cs = &commitStatus{repoID: rp.id, sha: sha, context: body.Key, author: p.name}
		s.addStatusLocked(cs)
	}
	cs.state = body.State
	cs.name = body.Name
	cs.targetURL = body.URL
	cs.description = body.Description
	cs.ref = body.Refname
	cs.updatedAt = now
	out := bbStatusJSON(cs, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) bbGetStatus(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	sha := s.resolveCommit(rp.dir, r.PathValue("rev"))
	s.mu.Lock()
	var cs *commitStatus
	if sha != "" {
		cs = s.latestStatusLocked(rp.id, sha, r.PathValue("key"), nil)
	}
	if cs == nil {
		s.mu.Unlock()
		writeBitbucketError(w, http.StatusNotFound, "Build status not found", nil)
		return
	}
	out := bbStatusJSON(cs, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) bbListStatuses(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	sha := s.resolveCommit(rp.dir, r.PathValue("rev"))
	if sha == "" {
		writeBitbucketError(w, http.StatusNotFound, "Commit not found", nil)
		return
	}
	pg := parsePage(r, "pagelen", 10, 100)
	base := requestBase(r)
	s.mu.Lock()
	list := reverse(s.statusesLocked(rp.id, sha))
	values := make([]obj, 0, len(list))
	for _, cs := range pageSlice(list, pg) {
		values = append(values, bbStatusJSON(cs, rp, base))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, bbPage(r, pg, len(list), values))
}
