package scmserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

const glPrefix = "/api/v4"

// registerGitLab registers the GitLab REST routes (B-GL).
func (s *Server) registerGitLab(mux *http.ServeMux) {
	p := GitLab
	s.handle(mux, p, "GET "+glPrefix+"/user", func(w http.ResponseWriter, _ *http.Request, pr *principal) {
		writeJSON(w, http.StatusOK, glUser(pr.name))
	})
	proj := glPrefix + "/projects/{id}"
	s.handle(mux, p, "GET "+proj, s.glProjectHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
		writeJSON(w, http.StatusOK, gitlabProjectJSON(rp, requestBase(r)))
	}))
	s.handle(mux, p, "GET "+proj+"/merge_requests", s.glProjectHandler(s.glListMRs))
	s.handle(mux, p, "POST "+proj+"/merge_requests", s.glProjectHandler(s.glCreateMR))
	s.handle(mux, p, "GET "+proj+"/merge_requests/{iid}", s.glMRHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, mr *pullRequest) {
		s.glWriteMR(w, r, http.StatusOK, mr)
	}))
	s.handle(mux, p, "PUT "+proj+"/merge_requests/{iid}", s.glMRHandler(s.glUpdateMR))
	s.handle(mux, p, "PUT "+proj+"/merge_requests/{iid}/merge", s.glMRHandler(s.glAcceptMR))
	s.handle(mux, p, "GET "+proj+"/labels", s.glProjectHandler(s.glListLabels))
	s.handle(mux, p, "POST "+proj+"/labels", s.glProjectHandler(s.glCreateLabel))
	s.handle(mux, p, "POST "+proj+"/statuses/{sha}", s.glProjectHandler(s.glSetStatus))
	s.handle(mux, p, "GET "+proj+"/repository/commits/{sha}/statuses", s.glProjectHandler(s.glListStatuses))
}

type glProjectFunc func(http.ResponseWriter, *http.Request, *principal, *repo)

type glMRFunc func(http.ResponseWriter, *http.Request, *principal, *pullRequest)

// glProject resolves a numeric project ID or URL-encoded full path (B-GL1).
func (s *Server) glProject(id string) *repo {
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		if r := s.repoByID(n); r != nil && r.provider == GitLab {
			return r
		}
		return nil
	}
	i := strings.LastIndex(id, "/")
	if i <= 0 {
		return nil
	}
	return s.findRepo(GitLab, id[:i], "", id[i+1:])
}

func (s *Server) glProjectHandler(h glProjectFunc) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, pr *principal) {
		rp := s.glProject(r.PathValue("id"))
		if rp == nil {
			writeProviderError(w, GitLab, http.StatusNotFound, "404 Project Not Found")
			return
		}
		h(w, r, pr, rp)
	}
}

func (s *Server) glMRHandler(h glMRFunc) authedHandler {
	return s.glProjectHandler(func(w http.ResponseWriter, r *http.Request, pr *principal, rp *repo) {
		n, ok := pathInt(r, "iid")
		var mr *pullRequest
		if ok {
			s.mu.Lock()
			mr = s.prByNumberLocked(rp, n)
			s.mu.Unlock()
		}
		if mr == nil {
			writeProviderError(w, GitLab, http.StatusNotFound, "404 Merge Request Not Found")
			return
		}
		h(w, r, pr, mr)
	})
}

// ---- JSON ----

func glUser(name string) obj {
	return obj{"id": stableUserID("user:" + name), "username": name, "name": name, "state": "active"}
}

// gitlabProjectJSON renders a GitLab project.
func gitlabProjectJSON(r *repo, base string) obj {
	full := r.fullName()
	ns := r.owner
	nsName := ns
	if i := strings.LastIndex(ns, "/"); i >= 0 {
		nsName = ns[i+1:]
	}
	return obj{
		"id":                  r.id,
		"name":                r.name,
		"path":                r.name,
		"path_with_namespace": full,
		"name_with_namespace": strings.ReplaceAll(full, "/", " / "),
		"default_branch":      r.defaultBranch,
		"web_url":             base + "/" + full,
		"http_url_to_repo":    base + "/" + full + ".git",
		"visibility":          "private",
		"namespace":           obj{"id": stableUserID("ns:" + ns), "name": nsName, "path": nsName, "full_path": ns, "kind": "group"},
		"created_at":          fmtTime(GitLab, r.createdAt),
	}
}

// glStatusDetailLocked returns merge_status and detailed_merge_status (B-GL4). Callers hold s.mu.
func (s *Server) glStatusDetailLocked(pr *pullRequest) (string, string) {
	switch {
	case pr.state != stateOpen:
		return "can_be_merged", "not_open"
	case !pr.mergeabilityKnown(s.now()):
		return "checking", "checking"
	case pr.conflicts:
		return "cannot_be_merged", "conflict"
	}
	missing, running := s.requiredReportLocked(pr)
	switch {
	case len(missing) > 0 && running:
		return "can_be_merged", "ci_still_running"
	case len(missing) > 0:
		return "can_be_merged", "ci_must_pass"
	}
	return "can_be_merged", "mergeable"
}

// gitlabMRLocked renders a GitLab merge request (B-GL4). Callers hold s.mu.
func (s *Server) gitlabMRLocked(pr *pullRequest, base string) obj {
	r := pr.repo
	state := "opened"
	switch pr.state {
	case stateClosed:
		state = "closed"
	case stateMerged:
		state = "merged"
	}
	mergeStatus, detailed := s.glStatusDetailLocked(pr)
	var mergeSHA, squashSHA any
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
		if pr.squashed && pr.squashCommitSHA != "" {
			squashSHA = pr.squashCommitSHA
		}
	}
	var closedAt any
	if pr.state == stateClosed {
		closedAt = fmtTimePtr(GitLab, pr.closedAt)
	}
	labels := append([]string{}, pr.labels...)
	return obj{
		"id":                          pr.id,
		"iid":                         pr.number,
		"project_id":                  r.id,
		"title":                       pr.title,
		"description":                 pr.body,
		"state":                       state,
		"source_branch":               pr.source,
		"target_branch":               pr.target,
		"source_project_id":           r.id,
		"target_project_id":           r.id,
		"sha":                         pr.headSHA,
		"author":                      glUser(pr.author),
		"labels":                      labels,
		"created_at":                  fmtTime(GitLab, pr.createdAt),
		"updated_at":                  fmtTime(GitLab, pr.updatedAt),
		"merged_at":                   fmtTimePtr(GitLab, pr.mergedAt),
		"closed_at":                   closedAt,
		"web_url":                     base + "/" + r.fullName() + "/-/merge_requests/" + strconv.Itoa(pr.number),
		"has_conflicts":               pr.conflicts,
		"merge_status":                mergeStatus,
		"detailed_merge_status":       detailed,
		"merge_commit_sha":            mergeSHA,
		"squash_commit_sha":           squashSHA,
		"squash":                      pr.squashed,
		"draft":                       false,
		"work_in_progress":            false,
		"should_remove_source_branch": false,
		"force_remove_source_branch":  false,
		"references":                  obj{"short": "!" + strconv.Itoa(pr.number), "full": r.fullName() + "!" + strconv.Itoa(pr.number)},
		"diff_refs":                   obj{"base_sha": pr.baseSHA, "head_sha": pr.headSHA, "start_sha": pr.baseSHA},
		"user_notes_count":            0,
	}
}

func (s *Server) glWriteMR(w http.ResponseWriter, r *http.Request, status int, pr *pullRequest) {
	s.mu.Lock()
	out := s.gitlabMRLocked(pr, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// glLabels decodes GitLab labels given as a comma-separated string or an array.
type glLabels []string

func (l *glLabels) UnmarshalJSON(b []byte) error {
	var list []string
	if err := json.Unmarshal(b, &list); err == nil {
		*l = cleanLabels(list)
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err //nolint:wrapcheck // reported verbatim
	}
	*l = cleanLabels(strings.Split(str, ","))
	return nil
}

func cleanLabels(in []string) []string {
	out := []string{}
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" && !containsString(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// ---- merge requests ----

func (s *Server) glListMRs(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	q := r.URL.Query()
	state := q.Get("state")
	source, target := q.Get("source_branch"), q.Get("target_branch")
	var labels []string
	if v := q.Get("labels"); v != "" {
		labels = cleanLabels(strings.Split(v, ","))
	}
	pg := parsePage(r, "per_page", 20, 100)
	base := requestBase(r)
	s.mu.Lock()
	var matched []*pullRequest
	for _, pr := range reverse(s.listablePRsLocked(rp)) {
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
		}
		if source != "" && pr.source != source {
			continue
		}
		if target != "" && pr.target != target {
			continue
		}
		ok := true
		for _, l := range labels {
			if !containsString(pr.labels, l) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		matched = append(matched, pr)
	}
	out := make([]obj, 0, len(matched))
	for _, pr := range pageSlice(matched, pg) {
		out = append(out, s.gitlabMRLocked(pr, base))
	}
	s.mu.Unlock()
	setGitLabPageHeaders(w, r, pg, len(matched))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) glCreateMR(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body struct {
		Title        string   `json:"title"`
		SourceBranch string   `json:"source_branch"`
		TargetBranch string   `json:"target_branch"`
		Description  string   `json:"description"`
		Labels       glLabels `json:"labels"`
	}
	if !decodeProviderBody(w, r, GitLab, &body) {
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
		writeJSON(w, http.StatusBadRequest, obj{"message": strings.Join(missing, ", ") + " are missing"})
		return
	}
	if s.branchSHA(rp.dir, body.SourceBranch) == "" {
		writeJSON(w, http.StatusBadRequest, obj{"message": obj{"source_branch": []string{"does not exist"}}})
		return
	}
	if s.branchSHA(rp.dir, body.TargetBranch) == "" {
		writeJSON(w, http.StatusBadRequest, obj{"message": obj{"target_branch": []string{"does not exist"}}})
		return
	}
	s.mu.Lock()
	for _, l := range body.Labels {
		s.ensureLabelLocked(rp, l, "#6699cc")
	}
	s.mu.Unlock()
	mr, err := s.createPR(rp, p.name, body.Title, body.Description, body.SourceBranch, body.TargetBranch, body.Labels)
	if err != nil {
		var dup *duplicatePRError
		if errors.As(err, &dup) {
			s.mu.Lock()
			n := dup.existing.number
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, obj{"message": []string{
				"Another open merge request already exists for this source branch: !" + strconv.Itoa(n),
			}})
			return
		}
		writeProviderError(w, GitLab, http.StatusInternalServerError, err.Error())
		return
	}
	s.glWriteMR(w, r, http.StatusCreated, mr)
}

func (s *Server) glUpdateMR(w http.ResponseWriter, r *http.Request, p *principal, mr *pullRequest) {
	var body struct {
		Title        *string   `json:"title"`
		Description  *string   `json:"description"`
		TargetBranch *string   `json:"target_branch"`
		Labels       *glLabels `json:"labels"`
		AddLabels    *glLabels `json:"add_labels"`
		RemoveLabels *glLabels `json:"remove_labels"`
		StateEvent   *string   `json:"state_event"`
	}
	if !decodeProviderBody(w, r, GitLab, &body) {
		return
	}
	if body.TargetBranch != nil && *body.TargetBranch != "" && s.branchSHA(mr.repo.dir, *body.TargetBranch) == "" {
		writeJSON(w, http.StatusBadRequest, obj{"message": obj{"target_branch": []string{"does not exist"}}})
		return
	}
	if body.StateEvent != nil && *body.StateEvent != "close" && *body.StateEvent != "reopen" {
		writeProviderError(w, GitLab, http.StatusBadRequest, "state_event does not have a valid value")
		return
	}
	s.mu.Lock()
	if body.Title != nil {
		mr.title = *body.Title
	}
	if body.Description != nil {
		mr.body = *body.Description
	}
	if body.Labels != nil {
		mr.labels = append([]string{}, (*body.Labels)...)
		for _, l := range mr.labels {
			s.ensureLabelLocked(mr.repo, l, "#6699cc")
		}
	}
	if body.AddLabels != nil {
		for _, l := range *body.AddLabels {
			s.ensureLabelLocked(mr.repo, l, "#6699cc")
			if !containsString(mr.labels, l) {
				mr.labels = append(mr.labels, l)
			}
		}
	}
	if body.RemoveLabels != nil {
		kept := []string{}
		for _, l := range mr.labels {
			if !containsString(*body.RemoveLabels, l) {
				kept = append(kept, l)
			}
		}
		mr.labels = kept
	}
	mr.updatedAt = s.now()
	state := mr.state
	s.mu.Unlock()

	if body.TargetBranch != nil && *body.TargetBranch != "" && state == stateOpen {
		s.retarget(mr, *body.TargetBranch)
	}
	if body.StateEvent != nil {
		switch {
		case *body.StateEvent == "close" && state == stateOpen:
			_ = s.closePR(mr, p.name)
		case *body.StateEvent == "reopen" && state == stateClosed:
			_ = s.reopenPR(mr, p.name)
		}
	}
	s.glWriteMR(w, r, http.StatusOK, mr)
}

func (s *Server) glAcceptMR(w http.ResponseWriter, r *http.Request, p *principal, mr *pullRequest) {
	data, err := readBody(r)
	if err != nil {
		writeProviderError(w, GitLab, http.StatusBadRequest, err.Error())
		return
	}
	var body struct {
		SHA                 *string `json:"sha"`
		MergeCommitMessage  *string `json:"merge_commit_message"`
		SquashCommitMessage *string `json:"squash_commit_message"`
		Squash              *bool   `json:"squash"`
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &body); err != nil {
			writeProviderError(w, GitLab, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
			return
		}
	}
	notAllowed := func() { writeProviderError(w, GitLab, http.StatusMethodNotAllowed, "405 Method Not Allowed") }

	head := s.branchSHA(mr.repo.dir, mr.source)
	if head == "" {
		s.mu.Lock()
		head = mr.headSHA
		s.mu.Unlock()
	}
	if body.SHA != nil && !strings.EqualFold(*body.SHA, head) {
		writeProviderError(w, GitLab, http.StatusConflict, "SHA does not match HEAD of source branch: "+head)
		return
	}
	// Mergeability is computed synchronously here, ignoring MergeabilityDelay.
	s.refresh(mr)
	s.mu.Lock()
	open, conflicts := mr.state == stateOpen, mr.conflicts
	missing, _ := s.requiredReportLocked(mr)
	s.mu.Unlock()
	if !open || conflicts || len(missing) > 0 {
		notAllowed()
		return
	}
	if body.MergeCommitMessage != nil && strings.TrimSpace(*body.MergeCommitMessage) == "" {
		writeProviderError(w, GitLab, http.StatusUnprocessableEntity, "Branch cannot be merged")
		return
	}
	mergeReq, squashReq := "", ""
	if body.MergeCommitMessage != nil {
		mergeReq = *body.MergeCommitMessage
	}
	if body.SquashCommitMessage != nil {
		squashReq = *body.SquashCommitMessage
	}
	s.mu.Lock()
	mergeMsg, _ := defaultMergeMessages(mr, mergeReq)
	_, squashMsg := defaultMergeMessages(mr, squashReq)
	s.mu.Unlock()
	expected := ""
	if body.SHA != nil {
		expected = *body.SHA
	}
	squash := body.Squash != nil && *body.Squash
	if err := s.landMerge(mr, mergeOptions{author: p.name, mergeMsg: mergeMsg, squashMsg: squashMsg, expectedHead: expected, squash: squash}); err != nil {
		var hm *headMismatchError
		if errors.As(err, &hm) {
			writeProviderError(w, GitLab, http.StatusConflict, "SHA does not match HEAD of source branch: "+hm.actual)
			return
		}
		notAllowed()
		return
	}
	s.glWriteMR(w, r, http.StatusOK, mr)
}

// ---- labels ----

func glLabelJSON(l *repoLabel) obj {
	return obj{
		"id":               l.id,
		"name":             l.name,
		"color":            l.color,
		"text_color":       "#FFFFFF",
		"description":      l.description,
		"priority":         nil,
		"is_project_label": true,
	}
}

func (s *Server) glListLabels(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	pg := parsePage(r, "per_page", 20, 100)
	s.mu.Lock()
	labels := append([]*repoLabel{}, rp.labels...)
	out := make([]obj, 0, len(labels))
	for _, l := range pageSlice(labels, pg) {
		out = append(out, glLabelJSON(l))
	}
	s.mu.Unlock()
	setGitLabPageHeaders(w, r, pg, len(labels))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) glCreateLabel(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeProviderBody(w, r, GitLab, &body) {
		return
	}
	if body.Name == "" || body.Color == "" {
		writeProviderError(w, GitLab, http.StatusBadRequest, "name, color are missing")
		return
	}
	s.mu.Lock()
	if rp.labelByName(body.Name) != nil {
		s.mu.Unlock()
		writeProviderError(w, GitLab, http.StatusConflict, "Label already exists")
		return
	}
	l := &repoLabel{createdAt: s.now(), name: body.Name, color: body.Color, description: body.Description, id: s.newID()}
	rp.labels = append(rp.labels, l)
	out := glLabelJSON(l)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

// ---- commit statuses (B-GL3) ----

// glTransitions maps a target state to its event and the states it may be reached from.
var glTransitions = map[string]struct {
	event string
	from  []string
}{
	"pending":  {"enqueue", []string{"created", "skipped", "manual", "scheduled"}},
	"running":  {"run", []string{"pending", "created"}},
	"success":  {"success", []string{"created", "waiting_for_resource", "preparing", "pending", "running"}},
	"failed":   {"drop", []string{"created", "waiting_for_resource", "preparing", "pending", "running", "manual", "scheduled"}},
	"canceled": {"cancel", []string{"created", "waiting_for_resource", "preparing", "pending", "running", "manual", "scheduled"}},
	"skipped":  {"skip", []string{"created", "waiting_for_resource", "preparing"}},
}

func glStatusJSON(cs *commitStatus) obj {
	var target any
	if cs.targetURL != "" {
		target = cs.targetURL
	}
	var desc any
	if cs.description != "" {
		desc = cs.description
	}
	return obj{
		"id":            cs.id,
		"sha":           cs.sha,
		"ref":           cs.ref,
		"status":        cs.state,
		"name":          cs.context,
		"target_url":    target,
		"description":   desc,
		"created_at":    fmtTime(GitLab, cs.createdAt),
		"started_at":    fmtTimePtr(GitLab, cs.startedAt),
		"finished_at":   fmtTimePtr(GitLab, cs.completedAt),
		"allow_failure": false,
		"author":        glUser(cs.author),
	}
}

func (s *Server) glSetStatus(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	var body struct {
		State       string `json:"state"`
		Ref         string `json:"ref"`
		Name        string `json:"name"`
		Context     string `json:"context"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
	}
	if !decodeProviderBody(w, r, GitLab, &body) {
		return
	}
	q := r.URL.Query()
	if body.State == "" {
		body.State = q.Get("state")
	}
	if body.Name == "" {
		body.Name = q.Get("name")
	}
	if body.Name == "" {
		body.Name = body.Context
	}
	if body.Name == "" {
		body.Name = q.Get("context")
	}
	if body.Name == "" {
		body.Name = "default"
	}
	tr, ok := glTransitions[body.State]
	if !ok {
		writeProviderError(w, GitLab, http.StatusBadRequest, "state does not have a valid value")
		return
	}
	shaParam := r.PathValue("sha")
	sha := s.resolveCommit(rp.dir, shaParam)
	if sha == "" {
		writeProviderError(w, GitLab, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	latest := s.latestStatusLocked(rp.id, sha, body.Name, nil)
	var cs *commitStatus
	from := "created"
	if latest != nil && (latest.state == "pending" || latest.state == "running") {
		cs, from = latest, latest.state
	}
	if !containsString(tr.from, from) {
		writeProviderError(w, GitLab, http.StatusBadRequest,
			"Cannot transition status via :"+tr.event+" from :"+from+` (Reason(s): Status cannot transition via "`+tr.event+`")`)
		return
	}
	if cs == nil {
		cs = &commitStatus{repoID: rp.id, sha: sha, context: body.Name, name: body.Name, author: p.name, ref: body.Ref}
		if cs.ref == "" {
			cs.ref = rp.defaultBranch
		}
		s.addStatusLocked(cs)
	}
	cs.state = body.State
	cs.status = body.State
	if body.TargetURL != "" {
		cs.targetURL = body.TargetURL
	}
	if body.Description != "" {
		cs.description = body.Description
	}
	if body.Ref != "" {
		cs.ref = body.Ref
	}
	if body.State == "running" && cs.startedAt == nil {
		cs.startedAt = timePtr(now)
	}
	switch body.State {
	case "success", "failed", "canceled", "skipped":
		cs.completedAt = timePtr(now)
	}
	cs.updatedAt = now
	writeJSON(w, http.StatusCreated, glStatusJSON(cs))
}

func (s *Server) glListStatuses(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	sha := s.resolveCommit(rp.dir, r.PathValue("sha"))
	if sha == "" {
		writeProviderError(w, GitLab, http.StatusNotFound, "404 Commit Not Found")
		return
	}
	q := r.URL.Query()
	pg := parsePage(r, "per_page", 20, 100)
	s.mu.Lock()
	var list []*commitStatus
	for _, cs := range s.statusesLocked(rp.id, sha) {
		if q.Get("name") != "" && cs.context != q.Get("name") {
			continue
		}
		if q.Get("ref") != "" && cs.ref != q.Get("ref") {
			continue
		}
		list = append(list, cs)
	}
	out := make([]obj, 0, len(list))
	for _, cs := range pageSlice(list, pg) {
		out = append(out, glStatusJSON(cs))
	}
	s.mu.Unlock()
	setGitLabPageHeaders(w, r, pg, len(list))
	writeJSON(w, http.StatusOK, out)
}
