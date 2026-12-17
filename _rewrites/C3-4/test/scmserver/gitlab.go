package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const glAPI = "/api/v4"

type glHandler func(w http.ResponseWriter, r *http.Request, pr principal, rp *repo)

func (s *Server) registerGitLab(mux *http.ServeMux) {
	mux.HandleFunc("GET "+glAPI+"/user", s.rest(GitLab, func(w http.ResponseWriter, r *http.Request, pr principal) {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": stableUserID(pr.key), "username": pr.name, "name": pr.name, "state": "active",
		})
	}))
	mux.HandleFunc("GET "+glAPI+"/projects/{id}", s.glProject(s.glGetProject))
	mux.HandleFunc("GET "+glAPI+"/projects/{id}/merge_requests", s.glProject(s.glListMRs))
	mux.HandleFunc("POST "+glAPI+"/projects/{id}/merge_requests", s.glProject(s.glCreateMR))
	mux.HandleFunc("GET "+glAPI+"/projects/{id}/merge_requests/{iid}", s.glProject(s.glGetMR))
	mux.HandleFunc("PUT "+glAPI+"/projects/{id}/merge_requests/{iid}", s.glProject(s.glUpdateMR))
	mux.HandleFunc("PUT "+glAPI+"/projects/{id}/merge_requests/{iid}/merge", s.glProject(s.glMergeMR))
	mux.HandleFunc("GET "+glAPI+"/projects/{id}/labels", s.glProject(s.glListLabels))
	mux.HandleFunc("POST "+glAPI+"/projects/{id}/labels", s.glProject(s.glCreateLabel))
	mux.HandleFunc("POST "+glAPI+"/projects/{id}/statuses/{sha}", s.glProject(s.glSetStatus))
	mux.HandleFunc("GET "+glAPI+"/projects/{id}/repository/commits/{sha}/statuses", s.glProject(s.glListStatuses))
	mux.HandleFunc("GET "+glAPI+"/projects/{id}/repository/commits/{sha}", s.glProject(s.glGetCommit))
}

func glError(w http.ResponseWriter, status int, msg any) {
	writeJSON(w, status, map[string]any{"message": msg})
}

// glProject resolves {id} (numeric ID or URL-encoded full path) (B-GL1).
func (s *Server) glProject(h glHandler) http.HandlerFunc {
	return s.rest(GitLab, func(w http.ResponseWriter, r *http.Request, pr principal) {
		idParam := r.PathValue("id")
		var rp *repo
		if n, err := strconv.ParseInt(idParam, 10, 64); err == nil {
			if found, err := s.repoByID(n); err == nil && found.provider == GitLab {
				rp = found
			}
		} else if i := strings.LastIndex(idParam, "/"); i > 0 {
			rp = s.findRepo(GitLab, idParam[:i], "", idParam[i+1:])
		}
		if rp == nil {
			glError(w, http.StatusNotFound, "404 Project Not Found")
			return
		}
		h(w, r, pr, rp)
	})
}

func (s *Server) glMR(w http.ResponseWriter, r *http.Request, rp *repo) (int64, bool) {
	n, err := strconv.Atoi(r.PathValue("iid"))
	if err == nil {
		if id, ok := s.prIDByNumber(rp, n); ok {
			return id, true
		}
	}
	glError(w, http.StatusNotFound, "404 Merge Request Not Found")
	return 0, false
}

func gitlabProjectJSON(base string, rp *repo) map[string]any {
	ns := rp.owner
	nsName := ns
	if i := strings.LastIndex(ns, "/"); i >= 0 {
		nsName = ns[i+1:]
	}
	return map[string]any{
		"id":                  rp.id,
		"name":                rp.name,
		"path":                rp.name,
		"path_with_namespace": rp.fullName(),
		"name_with_namespace": strings.ReplaceAll(rp.fullName(), "/", " / "),
		"default_branch":      rp.defaultBranch,
		"web_url":             base + "/" + rp.fullName(),
		"http_url_to_repo":    cloneURL(base, rp),
		"git_http_url":        cloneURL(base, rp),
		"namespace":           map[string]any{"full_path": ns, "path": nsName, "name": nsName, "kind": "group"},
		"description":         "",
		"created_at":          timeOrNil(rp.createdAt, layoutGitLab),
		"visibility":          "private",
	}
}

func glMergeStatus(v prView) (string, string) {
	pr := v.pr
	switch {
	case !pr.isOpen():
		return "can_be_merged", "not_open"
	case !v.known:
		return "checking", "checking"
	case pr.conflicts:
		return "cannot_be_merged", "conflict"
	case len(v.missing) > 0 && v.pendingRequired:
		return "can_be_merged", "ci_still_running"
	case len(v.missing) > 0:
		return "can_be_merged", "ci_must_pass"
	default:
		return "can_be_merged", "mergeable"
	}
}

// gitlabMRJSON renders a merge request (B-GL4).
func gitlabMRJSON(base string, v prView) map[string]any {
	pr, rp := v.pr, v.rp
	state := "opened"
	switch pr.state {
	case stateClosed:
		state = "closed"
	case stateMerged:
		state = "merged"
	}
	ms, dms := glMergeStatus(v)
	labels := []string{}
	for _, l := range v.labels {
		labels = append(labels, l.name)
	}
	author := map[string]any{"id": stableUserID(pr.author), "username": pr.author, "name": pr.author, "state": "active"}
	m := map[string]any{
		"id":                    pr.id,
		"iid":                   pr.number,
		"project_id":            rp.id,
		"source_project_id":     rp.id,
		"target_project_id":     rp.id,
		"title":                 pr.title,
		"description":           pr.body,
		"state":                 state,
		"source_branch":         pr.source,
		"target_branch":         pr.target,
		"sha":                   pr.headSHA,
		"author":                author,
		"labels":                labels,
		"created_at":            timeOrNil(pr.createdAt, layoutGitLab),
		"updated_at":            timeOrNil(pr.updatedAt, layoutGitLab),
		"merged_at":             timePtrOrNil(pr.mergedAt, layoutGitLab),
		"closed_at":             nil,
		"web_url":               base + "/" + rp.fullName() + "/-/merge_requests/" + strconv.Itoa(pr.number),
		"has_conflicts":         pr.conflicts,
		"merge_status":          ms,
		"detailed_merge_status": dms,
		"diff_refs":             map[string]any{"base_sha": pr.baseSHA, "head_sha": pr.headSHA, "start_sha": pr.baseSHA},
		"merge_commit_sha":      nil,
		"squash_commit_sha":     nil,
		"squash":                pr.squashed,
		"draft":                 false,
		"work_in_progress":      false,
		"references":            map[string]any{"short": "!" + strconv.Itoa(pr.number), "full": rp.fullName() + "!" + strconv.Itoa(pr.number)},
	}
	if pr.state == stateClosed {
		m["closed_at"] = timePtrOrNil(pr.closedAt, layoutGitLab)
	}
	if pr.state == stateMerged {
		m["merge_commit_sha"] = nilIfEmpty(pr.mergeCommitSHA)
		if pr.squashed {
			m["squash_commit_sha"] = nilIfEmpty(pr.squashCommitSHA)
		}
	}
	return m
}

func gitlabLabelObjects(v prView) []any {
	out := []any{}
	for _, l := range v.labels {
		out = append(out, glLabelJSON(l))
	}
	return out
}

func glLabelJSON(l repoLabel) map[string]any {
	return map[string]any{
		"id": l.id, "name": l.name, "color": l.color, "description": nilIfEmpty(l.description),
		"text_color": "#FFFFFF",
	}
}

func (s *Server) glWriteMR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	v, ok := s.view(rp, id)
	if !ok {
		glError(w, http.StatusNotFound, "404 Merge Request Not Found")
		return
	}
	writeJSON(w, status, gitlabMRJSON(baseURL(r), v))
}

// glLabelList decodes a GitLab label list: a comma-separated string or an array of strings.
func glLabelList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		var out []string
		for _, l := range strings.Split(str, ",") {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
		return out
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		var out []string
		for _, l := range arr {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
		return out
	}
	return nil
}

func (s *Server) glGetProject(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	writeJSON(w, http.StatusOK, gitlabProjectJSON(baseURL(r), rp))
}

func (s *Server) glListMRs(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	q := r.URL.Query()
	state := q.Get("state")
	src, tgt := q.Get("source_branch"), q.Get("target_branch")
	wantLabels := glLabelList(json.RawMessage(strconv.Quote(q.Get("labels"))))
	base := baseURL(r)
	s.mu.Lock()
	var views []prView
	prs := s.listVisibleLocked(rp)
	for i := len(prs) - 1; i >= 0; i-- {
		pr := prs[i]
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
		default:
		}
		if src != "" && pr.source != src || tgt != "" && pr.target != tgt {
			continue
		}
		if !containsAll(pr.labels, wantLabels) {
			continue
		}
		views = append(views, s.viewLocked(rp, pr))
	}
	s.mu.Unlock()
	p := newPager(r, "per_page", 20, 100, len(views))
	out := []any{}
	for _, v := range pageOf(p, views) {
		out = append(out, gitlabMRJSON(base, v))
	}
	p.setGitLabHeaders(w)
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, out)
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

func (s *Server) glCreateMR(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body struct {
		Title        string          `json:"title"`
		SourceBranch string          `json:"source_branch"`
		TargetBranch string          `json:"target_branch"`
		Description  string          `json:"description"`
		Labels       json.RawMessage `json:"labels"`
	}
	if !decodeBody(w, r, GitLab, &body) {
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
	if len(missing) > 0 {
		verb := "are"
		if len(missing) == 1 {
			verb = "is"
		}
		glError(w, http.StatusBadRequest, strings.Join(missing, ", ")+" "+verb+" missing")
		return
	}
	ctx := r.Context()
	if _, ok := branchSHA(ctx, rp.dir, body.SourceBranch); !ok {
		glError(w, http.StatusBadRequest, map[string]any{"source_branch": []string{"does not exist"}})
		return
	}
	if _, ok := branchSHA(ctx, rp.dir, body.TargetBranch); !ok {
		glError(w, http.StatusBadRequest, map[string]any{"target_branch": []string{"does not exist"}})
		return
	}
	if body.SourceBranch == body.TargetBranch {
		glError(w, http.StatusBadRequest, []string{"You can't use same project/branch for source and target"})
		return
	}
	labels := glLabelList(body.Labels)
	s.mu.Lock()
	if existing := s.openPRForLocked(rp, body.SourceBranch, body.TargetBranch); existing != nil {
		n := existing.number
		s.mu.Unlock()
		glError(w, http.StatusConflict, []string{fmt.Sprintf("Another open merge request already exists for this source branch: !%d", n)})
		return
	}
	var names []string
	for _, l := range labels {
		lbl := s.ensureLabelLocked(rp, l, "#6699cc")
		if !slices.Contains(names, lbl.name) {
			names = append(names, lbl.name)
		}
	}
	s.mu.Unlock()
	id := s.createPR(ctx, rp, createPROptions{
		title: body.Title, body: body.Description, source: body.SourceBranch, target: body.TargetBranch,
		author: pr.name, labels: names,
	})
	s.glWriteMR(w, r, rp, id, http.StatusCreated)
}

func (s *Server) glGetMR(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.glMR(w, r, rp)
	if !ok {
		return
	}
	s.glWriteMR(w, r, rp, id, http.StatusOK)
}

func (s *Server) glUpdateMR(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.glMR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		Title        *string         `json:"title"`
		Description  *string         `json:"description"`
		TargetBranch *string         `json:"target_branch"`
		StateEvent   string          `json:"state_event"`
		Labels       json.RawMessage `json:"labels"`
		AddLabels    json.RawMessage `json:"add_labels"`
		RemoveLabels json.RawMessage `json:"remove_labels"`
	}
	if !decodeBody(w, r, GitLab, &body) {
		return
	}
	ctx := r.Context()
	snap := s.prSnapshot(id)
	if snap == nil {
		glError(w, http.StatusNotFound, "404 Merge Request Not Found")
		return
	}
	if body.TargetBranch != nil && *body.TargetBranch != "" && *body.TargetBranch != snap.target {
		if _, ok := branchSHA(ctx, rp.dir, *body.TargetBranch); !ok {
			glError(w, http.StatusBadRequest, map[string]any{"target_branch": []string{"does not exist"}})
			return
		}
	}
	switch body.StateEvent {
	case "", "close", "reopen":
	default:
		glError(w, http.StatusBadRequest, "state_event does not have a valid value")
		return
	}
	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		changed := false
		if body.Title != nil && *body.Title != "" && *body.Title != p.title {
			p.title = *body.Title
			changed = true
		}
		if body.Description != nil && *body.Description != p.body {
			p.body = *body.Description
			changed = true
		}
		if body.Labels != nil {
			var names []string
			for _, l := range glLabelList(body.Labels) {
				lbl := s.ensureLabelLocked(rp, l, "#6699cc")
				if !slices.Contains(names, lbl.name) {
					names = append(names, lbl.name)
				}
			}
			if names == nil {
				names = []string{}
			}
			p.labels = names
			changed = true
		}
		for _, l := range glLabelList(body.AddLabels) {
			lbl := s.ensureLabelLocked(rp, l, "#6699cc")
			if !slices.Contains(p.labels, lbl.name) {
				p.labels = append(p.labels, lbl.name)
				changed = true
			}
		}
		for _, l := range glLabelList(body.RemoveLabels) {
			if i := slices.Index(p.labels, l); i >= 0 {
				p.labels = slices.Delete(p.labels, i, i+1)
				changed = true
			}
		}
		if changed {
			p.updatedAt = s.now()
		}
	}
	s.mu.Unlock()
	if body.TargetBranch != nil && *body.TargetBranch != "" && *body.TargetBranch != snap.target && snap.isOpen() {
		s.retargetPR(ctx, rp, id, *body.TargetBranch)
	}
	switch body.StateEvent {
	case "close":
		if snap.isOpen() {
			_ = s.closePR(ctx, rp, id)
		}
	case "reopen":
		if snap.state == stateClosed {
			_ = s.reopenPR(ctx, rp, id)
		}
	}
	s.glWriteMR(w, r, rp, id, http.StatusOK)
}

// glMergeMR implements B-GL2.
func (s *Server) glMergeMR(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	id, ok := s.glMR(w, r, rp)
	if !ok {
		return
	}
	fields, ok := rawFields(w, r, GitLab)
	if !ok {
		return
	}
	str := func(k string) (string, bool) {
		raw, ok := fields[k]
		if !ok || string(raw) == "null" {
			return "", false
		}
		var v string
		if json.Unmarshal(raw, &v) != nil {
			return string(raw), true
		}
		return v, true
	}
	squash := false
	if raw, ok := fields["squash"]; ok {
		var b bool
		if json.Unmarshal(raw, &b) == nil {
			squash = b
		} else {
			var sv string
			if json.Unmarshal(raw, &sv) == nil {
				squash = sv == "true"
			}
		}
	}

	s.mu.Lock()
	p, ok := s.prs[id]
	if !ok {
		s.mu.Unlock()
		glError(w, http.StatusNotFound, "404 Merge Request Not Found")
		return
	}
	head := p.headSHA
	isOpen := p.isOpen()
	s.mu.Unlock()
	if sha, ok := str("sha"); ok && !strings.EqualFold(sha, head) {
		glError(w, http.StatusConflict, "SHA does not match HEAD of source branch: "+head)
		return
	}
	if !isOpen {
		glError(w, http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	// Mergeability is computed synchronously.
	s.refreshPR(r.Context(), rp, id)
	s.mu.Lock()
	p, ok = s.prs[id]
	blocked := !ok || !p.isOpen() || p.conflicts || len(s.missingRequiredLocked(rp, p)) > 0
	s.mu.Unlock()
	if blocked {
		glError(w, http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	msg, hasMsg := str("merge_commit_message")
	if hasMsg && strings.TrimSpace(msg) == "" {
		glError(w, http.StatusUnprocessableEntity, "Branch cannot be merged")
		return
	}
	squashMsg, _ := str("squash_commit_message")
	sha, _ := str("sha")
	_, err := s.landMerge(r.Context(), rp, id, mergeOptions{
		author: pr.name, message: msg, squashMessage: squashMsg, squash: squash, expectedHead: sha,
	})
	switch {
	case errors.Is(err, errHeadMismatch):
		glError(w, http.StatusConflict, "SHA does not match HEAD of source branch: "+head)
		return
	case err != nil:
		glError(w, http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	s.glWriteMR(w, r, rp, id, http.StatusOK)
}

func (s *Server) glListLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	s.mu.Lock()
	labels := make([]repoLabel, 0, len(rp.labels))
	for _, l := range rp.labels {
		labels = append(labels, *l)
	}
	s.mu.Unlock()
	p := newPager(r, "per_page", 20, 100, len(labels))
	out := []any{}
	for _, l := range pageOf(p, labels) {
		out = append(out, glLabelJSON(l))
	}
	p.setGitLabHeaders(w)
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) glCreateLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeBody(w, r, GitLab, &body) {
		return
	}
	if body.Name == "" {
		glError(w, http.StatusBadRequest, "name is missing")
		return
	}
	if body.Color == "" {
		glError(w, http.StatusBadRequest, "color is missing")
		return
	}
	s.mu.Lock()
	if findLabelLocked(rp, body.Name) != nil {
		s.mu.Unlock()
		glError(w, http.StatusConflict, "Label already exists")
		return
	}
	l := &repoLabel{id: s.newIDLocked(), name: body.Name, color: body.Color, description: body.Description}
	rp.labels = append(rp.labels, l)
	lc := *l
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, glLabelJSON(lc))
}

// glTransitions maps a target state to its event and allowed from-states (B-GL3).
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

func glStatusJSON(cs commitStatus) map[string]any {
	return map[string]any{
		"id":            cs.id,
		"sha":           cs.sha,
		"ref":           nilIfEmpty(cs.ref),
		"status":        cs.state,
		"name":          cs.context,
		"target_url":    nilIfEmpty(cs.targetURL),
		"description":   nilIfEmpty(cs.description),
		"created_at":    timeOrNil(cs.createdAt, layoutGitLab),
		"started_at":    timePtrOrNil(cs.startedAt, layoutGitLab),
		"finished_at":   timePtrOrNil(cs.completedAt, layoutGitLab),
		"allow_failure": false,
		"coverage":      nil,
		"author":        map[string]any{"username": cs.name, "name": cs.name, "id": stableUserID(cs.name)},
	}
}

func (s *Server) glSetStatus(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body struct {
		State       string `json:"state"`
		Ref         string `json:"ref"`
		Name        string `json:"name"`
		Context     string `json:"context"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
	}
	if !decodeBody(w, r, GitLab, &body) {
		return
	}
	shaParam := r.PathValue("sha")
	sha, ok := resolveCommit(r.Context(), rp.dir, shaParam)
	if !ok {
		glError(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	tr, ok := glTransitions[body.State]
	if !ok {
		glError(w, http.StatusBadRequest, "state does not have a valid value")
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
	defer s.mu.Unlock()
	cur := "created"
	latest := s.latestStatusLocked(rp, sha, name)
	inPlace := latest != nil && (latest.state == "pending" || latest.state == "running")
	if inPlace {
		cur = latest.state
	}
	from := cur
	if body.State == "running" && from == "created" {
		from = "pending" // a created status is first auto-enqueued
	}
	if !slices.Contains(tr.from, from) {
		glError(w, http.StatusBadRequest, fmt.Sprintf(
			"Cannot transition status via :%s from :%s (Reason(s): Status cannot transition via \"%s\")",
			tr.event, cur, tr.event))
		return
	}
	now := s.now()
	var cs *commitStatus
	if inPlace {
		cs = latest
		cs.updatedAt = now
	} else {
		cs = s.addStatusLocked(&commitStatus{repoID: rp.id, sha: sha, context: name, name: pr.name})
	}
	cs.state = body.State
	if body.Ref != "" {
		cs.ref = body.Ref
	}
	if body.TargetURL != "" || !inPlace {
		cs.targetURL = body.TargetURL
	}
	if body.Description != "" || !inPlace {
		cs.description = body.Description
	}
	switch body.State {
	case "running":
		if cs.startedAt == nil {
			t := now
			cs.startedAt = &t
		}
	case "success", "failed", "canceled", "skipped":
		t := now
		cs.completedAt = &t
	}
	writeJSON(w, http.StatusCreated, glStatusJSON(*cs))
}

func (s *Server) glListStatuses(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	shaParam := r.PathValue("sha")
	sha, ok := resolveCommit(r.Context(), rp.dir, shaParam)
	if !ok {
		glError(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	q := r.URL.Query()
	s.mu.Lock()
	var list []commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		if q.Get("name") != "" && cs.context != q.Get("name") {
			continue
		}
		if q.Get("ref") != "" && cs.ref != q.Get("ref") {
			continue
		}
		list = append(list, *cs)
	}
	s.mu.Unlock()
	p := newPager(r, "per_page", 20, 100, len(list))
	out := []any{}
	for _, cs := range pageOf(p, list) {
		out = append(out, glStatusJSON(cs))
	}
	p.setGitLabHeaders(w)
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) glGetCommit(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	c, ok := readCommit(r.Context(), rp.dir, r.PathValue("sha"))
	if !ok {
		glError(w, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	title, _, _ := strings.Cut(c.message, "\n")
	writeJSON(w, http.StatusOK, map[string]any{
		"id":              c.sha,
		"short_id":        abbrev(c.sha, 8),
		"title":           title,
		"message":         c.message,
		"author_name":     c.authorName,
		"author_email":    c.authorEmail,
		"authored_date":   timeOrNil(c.authorDate, layoutGitLab),
		"committer_name":  c.committerName,
		"committer_email": c.committerMail,
		"committed_date":  timeOrNil(c.committerDate, layoutGitLab),
		"created_at":      timeOrNil(c.committerDate, layoutGitLab),
		"parent_ids":      c.parents,
		"web_url":         baseURL(r) + "/" + rp.fullName() + "/-/commit/" + c.sha,
	})
}
