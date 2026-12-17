package scmserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// gitlabRoutes registers the GitLab REST API (B-GL).
func (s *Server) gitlabRoutes(rt *router) {
	const v4 = "/api/v4"
	rt.handle(http.MethodGet, v4+"/user", authToken, s.glGetUser)
	rt.handle(http.MethodGet, v4+"/projects/{id}", authToken, s.glGetProject)
	rt.handle(http.MethodGet, v4+"/projects/{id}/merge_requests", authToken, s.glListMRs)
	rt.handle(http.MethodPost, v4+"/projects/{id}/merge_requests", authToken, s.glCreateMR)
	rt.handle(http.MethodGet, v4+"/projects/{id}/merge_requests/{iid}", authToken, s.glGetMR)
	rt.handle(http.MethodPut, v4+"/projects/{id}/merge_requests/{iid}", authToken, s.glUpdateMR)
	rt.handle(http.MethodPut, v4+"/projects/{id}/merge_requests/{iid}/merge", authToken, s.glMergeMR)
	rt.handle(http.MethodGet, v4+"/projects/{id}/labels", authToken, s.glListLabels)
	rt.handle(http.MethodPost, v4+"/projects/{id}/labels", authToken, s.glCreateLabel)
	rt.handle(http.MethodPost, v4+"/projects/{id}/statuses/{sha}", authToken, s.glSetStatus)
	rt.handle(http.MethodGet, v4+"/projects/{id}/repository/commits/{sha}/statuses", authToken, s.glListStatuses)
}

func glMessage(w http.ResponseWriter, status int, msg any) {
	writeJSON(w, status, map[string]any{"message": msg})
}

func glCloneURL(r *repo, base string) string { return base + "/" + r.fullName() + ".git" }

func (s *Server) glGetUser(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id":       stableUserID(rc.pr.key),
		"username": rc.pr.name,
		"name":     rc.pr.name,
		"state":    "active",
	})
}

// glProject resolves {id} (B-GL1) and refuses writes to archived projects (B-ARCH3).
func (s *Server) glProject(w http.ResponseWriter, r *http.Request, rc *routeCtx) (*repo, bool) {
	idParam := rc.param("id")
	s.mu.Lock()
	var rp *repo
	if n, err := strconv.ParseInt(idParam, 10, 64); err == nil {
		if cand, ok := s.repos[n]; ok && !cand.deleted && cand.provider == GitLab {
			rp = cand
		}
	} else if i := strings.LastIndex(idParam, "/"); i > 0 {
		rp = s.findRepoLocked(GitLab, idParam[:i], "", idParam[i+1:])
	}
	archived := rp != nil && rp.archived
	s.mu.Unlock()
	if rp == nil {
		glMessage(w, http.StatusNotFound, "404 Project Not Found")
		return nil, false
	}
	if archived && r.Method != http.MethodGet {
		if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/merge") {
			glMessage(w, http.StatusUnauthorized, "401 Unauthorized")
		} else {
			glMessage(w, http.StatusForbidden, "403 Forbidden")
		}
		return nil, false
	}
	return rp, true
}

// glMR resolves {iid} of a project.
func (s *Server) glMR(w http.ResponseWriter, rp *repo, rc *routeCtx) (int64, bool) {
	n, err := strconv.Atoi(rc.param("iid"))
	if err == nil {
		s.mu.Lock()
		pr := s.prByNumberLocked(rp.id, n)
		s.mu.Unlock()
		if pr != nil {
			return pr.id, true
		}
	}
	glMessage(w, http.StatusNotFound, "404 Merge Request Not Found")
	return 0, false
}

// glProjectJSONLocked renders a GitLab project. Caller holds s.mu.
func (s *Server) glProjectJSONLocked(r *repo, base string) map[string]any {
	ns := r.owner
	nsName := ns
	if i := strings.LastIndex(ns, "/"); i >= 0 {
		nsName = ns[i+1:]
	}
	return map[string]any{
		"id":                  r.id,
		"name":                r.name,
		"path":                r.name,
		"name_with_namespace": strings.ReplaceAll(r.fullName(), "/", " / "),
		"path_with_namespace": r.fullName(),
		"default_branch":      r.defaultBranch,
		"web_url":             base + "/" + r.fullName(),
		"http_url_to_repo":    glCloneURL(r, base),
		"git_http_url":        glCloneURL(r, base),
		"namespace": map[string]any{
			"id":        stableUserID("ns:" + ns),
			"name":      nsName,
			"path":      nsName,
			"full_path": ns,
			"kind":      "group",
		},
		"archived":   r.archived,
		"visibility": "public",
		"created_at": ts(GitLab, r.createdAt),
	}
}

func (s *Server) glGetProject(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	out := s.glProjectJSONLocked(rp, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// glMergeStatusLocked implements B-GL4's merge_status/detailed_merge_status table. Caller holds s.mu.
func (s *Server) glMergeStatusLocked(r *repo, pr *pullRequest) (string, string) {
	switch {
	case pr.state != stateOpen:
		return "can_be_merged", "not_open"
	case !s.mergeabilityKnownLocked(pr):
		return "checking", "checking"
	case pr.conflicts:
		return "cannot_be_merged", "conflict"
	}
	missing := s.missingRequiredLocked(r, pr)
	if len(missing) == 0 {
		return "can_be_merged", "mergeable"
	}
	for _, ctx := range missing {
		if cs := s.latestStatusLocked(r.id, pr.headSHA, ctx); cs != nil && (cs.state == "pending" || cs.state == "running") {
			return "can_be_merged", "ci_still_running"
		}
	}
	return "can_be_merged", "ci_must_pass"
}

// glMRJSONLocked renders a GitLab merge request (B-GL4). Caller holds s.mu.
func (s *Server) glMRJSONLocked(r *repo, pr *pullRequest, base string) map[string]any {
	state := "opened"
	switch pr.state {
	case stateClosed:
		state = "closed"
	case stateMerged:
		state = "merged"
	default:
	}
	ms, dms := s.glMergeStatusLocked(r, pr)
	var mergeSHA, squashSHA any
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
		if pr.squashed && pr.squashCommitSHA != "" {
			squashSHA = pr.squashCommitSHA
		}
	}
	author := map[string]any{"id": stableUserID("user:" + pr.author), "username": pr.author, "name": pr.author, "state": "active"}
	return map[string]any{
		"id":                    pr.id,
		"iid":                   pr.number,
		"project_id":            r.id,
		"source_project_id":     r.id,
		"target_project_id":     r.id,
		"title":                 pr.title,
		"description":           pr.body,
		"state":                 state,
		"source_branch":         pr.source,
		"target_branch":         pr.target,
		"sha":                   pr.headSHA,
		"author":                author,
		"labels":                append([]string{}, pr.labels...),
		"created_at":            ts(GitLab, pr.createdAt),
		"updated_at":            ts(GitLab, pr.updatedAt),
		"merged_at":             tsPtr(GitLab, pr.mergedAt),
		"closed_at":             tsPtr(GitLab, pr.closedAt),
		"web_url":               base + "/" + r.fullName() + "/-/merge_requests/" + strconv.Itoa(pr.number),
		"has_conflicts":         pr.conflicts,
		"diff_refs":             map[string]any{"base_sha": pr.baseSHA, "head_sha": pr.headSHA, "start_sha": pr.baseSHA},
		"merge_commit_sha":      mergeSHA,
		"squash_commit_sha":     squashSHA,
		"squash":                pr.squashed,
		"merge_status":          ms,
		"detailed_merge_status": dms,
		"draft":                 false,
		"work_in_progress":      false,
		"references":            map[string]any{"short": "!" + strconv.Itoa(pr.number), "full": r.fullName() + "!" + strconv.Itoa(pr.number)},
	}
}

func (s *Server) glWriteMR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		glMessage(w, http.StatusNotFound, "404 Merge Request Not Found")
		return
	}
	out := s.glMRJSONLocked(rp, pr, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// splitLabels parses a GitLab labels value: a comma-separated string or an array.
func splitLabels(raw json.RawMessage) ([]string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var out []string
	var str string
	if json.Unmarshal(raw, &str) == nil {
		for _, l := range strings.Split(str, ",") {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
		return out, true
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		for _, l := range arr {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
		return out, true
	}
	return nil, false
}

// glEnsureLabelsLocked creates missing project labels with color #6699cc. Caller holds s.mu.
func (s *Server) glEnsureLabelsLocked(rp *repo, names []string) {
	for _, n := range names {
		if findLabelLocked(rp, n) == nil {
			rp.labels = append(rp.labels, &repoLabel{id: s.nextIDLocked(), name: n, color: "#6699cc"})
		}
	}
}

func (s *Server) glListMRs(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	var wantLabels []string
	if v := q.Get("labels"); v != "" {
		for _, l := range strings.Split(v, ",") {
			if l = strings.TrimSpace(l); l != "" {
				wantLabels = append(wantLabels, l)
			}
		}
	}
	s.mu.Lock()
	var list []*pullRequest
	for _, pr := range s.prsOfRepoLocked(rp.id) {
		if s.hiddenLocked(pr) {
			continue
		}
		switch state {
		case "opened":
			if pr.state != stateOpen {
				continue
			}
		case "closed":
			if pr.state != stateClosed {
				continue
			}
		case "merged":
			if pr.state != stateMerged {
				continue
			}
		case "", "all":
		default:
			continue
		}
		if v := q.Get("source_branch"); v != "" && pr.source != v {
			continue
		}
		if v := q.Get("target_branch"); v != "" && pr.target != v {
			continue
		}
		matched := true
		for _, l := range wantLabels {
			if !slices.Contains(pr.labels, l) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		list = append(list, pr)
	}
	slices.Reverse(list)
	pw := paginate(w, r, len(list), pageParams{sizeParam: "per_page", defaultSize: 20, maxSize: 100, linkHeader: true, gitlab: true})
	out := []any{}
	base := baseURLFromRequest(r)
	for _, pr := range pageSlice(list, pw) {
		out = append(out, s.glMRJSONLocked(rp, pr, base))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) glCreateMR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	var body struct {
		Labels       json.RawMessage `json:"labels"`
		Title        string          `json:"title"`
		SourceBranch string          `json:"source_branch"`
		TargetBranch string          `json:"target_branch"`
		Description  string          `json:"description"`
	}
	if !decodeJSONBody(w, r, GitLab, &body) {
		return
	}
	var missing []string
	if body.Title == "" {
		missing = append(missing, "title")
	}
	if body.SourceBranch == "" {
		missing = append(missing, "source_branch")
	}
	if body.TargetBranch == "" {
		missing = append(missing, "target_branch")
	}
	if len(missing) == 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": missing[0] + " is missing"})
		return
	}
	if len(missing) > 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": strings.Join(missing, ", ") + " are missing"})
		return
	}
	if _, ok := s.branchSHA(rp.dir, body.SourceBranch); !ok {
		glMessage(w, http.StatusBadRequest, map[string]any{"source_branch": []string{"does not exist"}})
		return
	}
	if _, ok := s.branchSHA(rp.dir, body.TargetBranch); !ok {
		glMessage(w, http.StatusBadRequest, map[string]any{"target_branch": []string{"does not exist"}})
		return
	}
	if body.SourceBranch == body.TargetBranch {
		glMessage(w, http.StatusBadRequest, []string{"You can't use same project/branch for source and target"})
		return
	}
	labels, _ := splitLabels(body.Labels)
	created, existing, _ := s.createPR(rp, body.Title, body.Description, body.SourceBranch, body.TargetBranch, rc.pr.name, labels,
		func() error {
			s.glEnsureLabelsLocked(rp, labels)
			return nil
		})
	if existing != nil {
		s.mu.Lock()
		n := existing.number
		s.mu.Unlock()
		glMessage(w, http.StatusConflict, []string{"Another open merge request already exists for this source branch: !" + strconv.Itoa(n)})
		return
	}
	s.glWriteMR(w, r, rp, created.id, http.StatusCreated)
}

func (s *Server) glGetMR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.glMR(w, rp, rc)
	if !ok {
		return
	}
	s.glWriteMR(w, r, rp, id, http.StatusOK)
}

func (s *Server) glUpdateMR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.glMR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Title        *string         `json:"title"`
		Description  *string         `json:"description"`
		TargetBranch *string         `json:"target_branch"`
		StateEvent   *string         `json:"state_event"`
		Labels       json.RawMessage `json:"labels"`
		AddLabels    json.RawMessage `json:"add_labels"`
		RemoveLabels json.RawMessage `json:"remove_labels"`
	}
	if !decodeJSONBody(w, r, GitLab, &body) {
		return
	}
	if body.TargetBranch != nil && *body.TargetBranch != "" {
		if _, ok := s.branchSHA(rp.dir, *body.TargetBranch); !ok {
			glMessage(w, http.StatusBadRequest, map[string]any{"target_branch": []string{"does not exist"}})
			return
		}
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		glMessage(w, http.StatusNotFound, "404 Merge Request Not Found")
		return
	}
	now := s.now()
	if body.Title != nil {
		pr.title = *body.Title
		pr.updatedAt = now
	}
	if body.Description != nil {
		pr.body = *body.Description
		pr.updatedAt = now
	}
	retarget := false
	if body.TargetBranch != nil && *body.TargetBranch != "" && *body.TargetBranch != pr.target && pr.state == stateOpen {
		pr.target = *body.TargetBranch
		pr.updatedAt = now
		retarget = true
	}
	if labels, ok := splitLabels(body.Labels); ok {
		s.glEnsureLabelsLocked(rp, labels)
		pr.labels = append([]string{}, labels...)
		pr.updatedAt = now
	}
	if labels, ok := splitLabels(body.AddLabels); ok {
		s.glEnsureLabelsLocked(rp, labels)
		for _, l := range labels {
			if !slices.Contains(pr.labels, l) {
				pr.labels = append(pr.labels, l)
			}
		}
		pr.updatedAt = now
	}
	if labels, ok := splitLabels(body.RemoveLabels); ok {
		pr.labels = slices.DeleteFunc(pr.labels, func(x string) bool { return slices.Contains(labels, x) })
		pr.updatedAt = now
	}
	state := pr.state
	s.mu.Unlock()

	if body.StateEvent != nil {
		switch {
		case *body.StateEvent == "close" && state == stateOpen:
			_ = s.closePR(rp, id, rc.pr.name)
		case *body.StateEvent == "reopen" && state == stateClosed:
			_ = s.reopenPR(rp, id, rc.pr.name)
		default:
		}
	}
	if retarget {
		s.refreshPR(rp, id)
	}
	s.glWriteMR(w, r, rp, id, http.StatusOK)
}

func (s *Server) glMergeMR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	id, ok := s.glMR(w, rp, rc)
	if !ok {
		return
	}
	var raw map[string]json.RawMessage
	if !decodeJSONBody(w, r, GitLab, &raw) {
		return
	}
	str := func(key string) (string, bool) {
		v, ok := raw[key]
		if !ok || string(v) == "null" {
			return "", false
		}
		var out string
		if json.Unmarshal(v, &out) != nil {
			return "", false
		}
		return out, true
	}
	boolean := func(key string) bool {
		var b bool
		if v, ok := raw[key]; ok {
			_ = json.Unmarshal(v, &b)
		}
		return b
	}

	// Mergeability is computed synchronously (B-GL2).
	s.refreshPR(rp, id)
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		glMessage(w, http.StatusNotFound, "404 Merge Request Not Found")
		return
	}
	head := pr.headSHA
	open := pr.state == stateOpen
	conflicts := pr.conflicts
	missing := s.missingRequiredLocked(rp, pr)
	s.mu.Unlock()

	sha, hasSHA := str("sha")
	if hasSHA && !strings.EqualFold(sha, head) {
		glMessage(w, http.StatusConflict, "SHA does not match HEAD of source branch: "+head)
		return
	}
	if !open || conflicts || len(missing) > 0 {
		glMessage(w, http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	msg, hasMsg := str("merge_commit_message")
	if hasMsg && strings.TrimSpace(msg) == "" {
		glMessage(w, http.StatusUnprocessableEntity, "Branch cannot be merged")
		return
	}
	squashMsg, _ := str("squash_commit_message")
	_, err := s.landMerge(rp, id, mergeOpts{
		author:       rc.pr.name,
		squash:       boolean("squash"),
		req:          msg,
		squashReq:    squashMsg,
		expectedHead: sha,
	})
	if err != nil {
		var hm *headMismatchError
		if errors.As(err, &hm) {
			glMessage(w, http.StatusConflict, "SHA does not match HEAD of source branch: "+hm.head)
			return
		}
		glMessage(w, http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	s.glWriteMR(w, r, rp, id, http.StatusOK)
}

// ---- labels ----

func glLabelJSON(l *repoLabel) map[string]any {
	return map[string]any{
		"id":          l.id,
		"name":        l.name,
		"color":       l.color,
		"text_color":  "#FFFFFF",
		"description": l.description,
	}
}

func (s *Server) glListLabels(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	labels := append([]*repoLabel(nil), rp.labels...)
	pw := paginate(w, r, len(labels), pageParams{sizeParam: "per_page", defaultSize: 20, maxSize: 100, linkHeader: true, gitlab: true})
	out := []any{}
	for _, l := range pageSlice(labels, pw) {
		out = append(out, glLabelJSON(l))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) glCreateLabel(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeJSONBody(w, r, GitLab, &body) {
		return
	}
	if body.Name == "" {
		glMessage(w, http.StatusBadRequest, "name is missing")
		return
	}
	if body.Color == "" {
		body.Color = "#6699cc"
	}
	s.mu.Lock()
	if findLabelLocked(rp, body.Name) != nil {
		s.mu.Unlock()
		glMessage(w, http.StatusConflict, "Label already exists")
		return
	}
	l := &repoLabel{id: s.nextIDLocked(), name: body.Name, color: body.Color, description: body.Description}
	rp.labels = append(rp.labels, l)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, glLabelJSON(l))
}

// ---- commit statuses (B-GL3) ----

// glTransitions maps a target state to its event and allowed from-states.
var glTransitions = map[string]struct {
	event string
	from  []string
}{
	"pending":  {"enqueue", []string{"created", "skipped", "manual", "scheduled"}},
	"running":  {"run", []string{"pending"}},
	"success":  {"success", []string{"created", "waiting_for_resource", "preparing", "pending", "running"}},
	"failed":   {"drop", []string{"created", "waiting_for_resource", "preparing", "pending", "running", "manual", "scheduled"}},
	"canceled": {"cancel", []string{"created", "waiting_for_resource", "preparing", "pending", "running", "manual", "scheduled"}},
	"skipped":  {"skip", []string{"created", "waiting_for_resource", "preparing"}},
}

func (s *Server) glStatusJSON(cs *commitStatus) map[string]any {
	var targetURL any
	if cs.targetURL != "" {
		targetURL = cs.targetURL
	}
	return map[string]any{
		"id":            cs.id,
		"sha":           cs.sha,
		"ref":           cs.ref,
		"status":        cs.state,
		"name":          cs.context,
		"target_url":    targetURL,
		"description":   cs.description,
		"created_at":    ts(GitLab, cs.createdAt),
		"started_at":    tsPtr(GitLab, cs.startedAt),
		"finished_at":   tsPtr(GitLab, cs.completedAt),
		"allow_failure": false,
		"author":        map[string]any{"username": cs.name, "name": cs.name},
	}
}

func (s *Server) glSetStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	var body struct {
		State       string `json:"state"`
		Ref         string `json:"ref"`
		Name        string `json:"name"`
		Context     string `json:"context"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
	}
	if !decodeJSONBody(w, r, GitLab, &body) {
		return
	}
	q := r.URL.Query()
	if body.State == "" {
		body.State = q.Get("state")
	}
	tr, valid := glTransitions[body.State]
	if !valid {
		glMessage(w, http.StatusBadRequest, "state does not have a valid value")
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("sha"))
	if !ok {
		glMessage(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	name := body.Name
	if name == "" {
		name = body.Context
	}
	if name == "" {
		name = "default"
	}
	s.mu.Lock()
	now := s.now()
	cs := s.latestStatusLocked(rp.id, sha, name, statusKindStatus)
	isNew := false
	if cs == nil || (cs.state != "pending" && cs.state != "running") {
		cs = &commitStatus{
			id: 0, repoID: rp.id, kind: statusKindStatus, sha: sha, context: name, state: "created",
			name: rc.pr.name, createdAt: now,
		}
		isNew = true
	}
	from := cs.state
	if body.State == "running" && from == "created" {
		from = "pending"
	}
	if !slices.Contains(tr.from, from) {
		s.mu.Unlock()
		glMessage(w, http.StatusBadRequest, "Cannot transition status via :"+tr.event+" from :"+cs.state+
			" (Reason(s): Status cannot transition via \""+tr.event+"\")")
		return
	}
	if isNew {
		cs.id = s.nextIDLocked()
		s.statuses = append(s.statuses, cs)
	}
	cs.state = body.State
	cs.ref = body.Ref
	if body.TargetURL != "" {
		cs.targetURL = body.TargetURL
	}
	if body.Description != "" {
		cs.description = body.Description
	}
	cs.updatedAt = now
	if body.State == "running" && cs.startedAt == nil {
		t := now
		cs.startedAt = &t
	}
	switch body.State {
	case "success", "failed", "canceled", "skipped":
		t := now
		cs.completedAt = &t
	default:
	}
	out := s.glStatusJSON(cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) glListStatuses(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.glProject(w, r, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("sha"))
	if !ok {
		glMessage(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	s.mu.Lock()
	var list []*commitStatus
	for _, cs := range s.statuses {
		if cs.repoID == rp.id && cs.kind == statusKindStatus && cs.sha == sha {
			list = append(list, cs)
		}
	}
	pw := paginate(w, r, len(list), pageParams{sizeParam: "per_page", defaultSize: 20, maxSize: 100, linkHeader: true, gitlab: true})
	out := []any{}
	for _, cs := range pageSlice(list, pw) {
		out = append(out, s.glStatusJSON(cs))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}
