package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const glAPI = "/api/v4"

func (s *Server) gitlabRoutes(rt *router) {
	rt.handle(http.MethodGet, glAPI+"/user", func(c *reqCtx) {
		c.json(http.StatusOK, map[string]any{"id": stableUserID("user:" + c.principal.name), "username": c.principal.name, "name": c.principal.name, "state": "active"})
	})
	rt.handle(http.MethodGet, glAPI+"/projects/{id}", s.glGetProject)
	rt.handle(http.MethodGet, glAPI+"/projects/{id}/merge_requests", s.glListMRs)
	rt.handle(http.MethodPost, glAPI+"/projects/{id}/merge_requests", s.glCreateMR)
	rt.handle(http.MethodGet, glAPI+"/projects/{id}/merge_requests/{iid}", s.glGetMR)
	rt.handle(http.MethodPut, glAPI+"/projects/{id}/merge_requests/{iid}", s.glUpdateMR)
	rt.handle(http.MethodPut, glAPI+"/projects/{id}/merge_requests/{iid}/merge", s.glAcceptMR)
	rt.handle(http.MethodGet, glAPI+"/projects/{id}/labels", s.glListLabels)
	rt.handle(http.MethodPost, glAPI+"/projects/{id}/labels", s.glCreateLabel)
	rt.handle(http.MethodPost, glAPI+"/projects/{id}/statuses/{sha}", s.glSetStatus)
	rt.handle(http.MethodGet, glAPI+"/projects/{id}/repository/commits/{sha}/statuses", s.glListStatuses)
}

// ---- JSON ----

func glProjectJSON(base string, r *repo) map[string]any {
	full := r.fullName()
	nsName := r.owner
	if i := strings.LastIndex(nsName, "/"); i >= 0 {
		nsName = nsName[i+1:]
	}
	return map[string]any{
		"id":                  r.id,
		"name":                r.name,
		"path":                r.name,
		"path_with_namespace": full,
		"name_with_namespace": strings.ReplaceAll(full, "/", " / "),
		"default_branch":      r.defaultBranch,
		"web_url":             base + "/" + full,
		"http_url_to_repo":    base + "/" + full + ".git",
		"namespace": map[string]any{
			"id": stableUserID("ns:" + strings.ToLower(r.owner)), "name": nsName, "path": nsName,
			"full_path": r.owner, "kind": "group",
		},
		"archived":   r.archived,
		"visibility": "private",
		"created_at": providerTime(GitLab, r.createdAt),
	}
}

// glMergeStatusLocked returns merge_status and detailed_merge_status (B-GL4).
func (s *Server) glMergeStatusLocked(pr *pullRequest) (string, string) {
	if pr.state != stateOpen {
		return "can_be_merged", "not_open"
	}
	if !pr.mergeabilityKnown(s.now()) {
		return "checking", "checking"
	}
	if pr.conflicts {
		return "cannot_be_merged", "conflict"
	}
	missing := s.missingRequiredLocked(pr)
	if len(missing) > 0 {
		statuses := s.statusesForLocked(pr.repo, pr.headSHA)
		for _, ctx := range missing {
			var latest *commitStatus
			for _, st := range statuses {
				if st.context == ctx {
					latest = st
				}
			}
			if latest != nil && (latest.state == "pending" || latest.state == "running") {
				return "can_be_merged", "ci_still_running"
			}
		}
		return "can_be_merged", "ci_must_pass"
	}
	return "can_be_merged", "mergeable"
}

func (s *Server) glMRJSONLocked(base string, pr *pullRequest) map[string]any {
	r := pr.repo
	state := "opened"
	switch pr.state {
	case stateClosed:
		state = "closed"
	case stateMerged:
		state = "merged"
	}
	ms, dms := s.glMergeStatusLocked(pr)
	var mergeSHA, squashSHA any
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
		if pr.squashed && pr.squashCommitSHA != "" {
			squashSHA = pr.squashCommitSHA
		}
	}
	author := map[string]any{"id": stableUserID("user:" + pr.author), "username": pr.author, "name": pr.author, "state": "active"}
	return map[string]any{
		"id":                           pr.id,
		"iid":                          pr.number,
		"project_id":                   r.id,
		"source_project_id":            r.id,
		"target_project_id":            r.id,
		"title":                        pr.title,
		"description":                  pr.body,
		"state":                        state,
		"source_branch":                pr.source,
		"target_branch":                pr.target,
		"sha":                          pr.headSHA,
		"author":                       author,
		"labels":                       append([]string{}, pr.labels...),
		"created_at":                   providerTime(GitLab, pr.createdAt),
		"updated_at":                   providerTime(GitLab, pr.updatedAt),
		"merged_at":                    providerTimePtr(GitLab, pr.mergedAt),
		"closed_at":                    providerTimePtr(GitLab, closedOnly(pr)),
		"web_url":                      fmt.Sprintf("%s/%s/-/merge_requests/%d", base, r.fullName(), pr.number),
		"has_conflicts":                pr.conflicts,
		"diff_refs":                    map[string]any{"base_sha": pr.baseSHA, "head_sha": pr.headSHA, "start_sha": pr.baseSHA},
		"merge_commit_sha":             mergeSHA,
		"squash_commit_sha":            squashSHA,
		"squash":                       pr.squashed,
		"merge_status":                 ms,
		"detailed_merge_status":        dms,
		"draft":                        false,
		"work_in_progress":             false,
		"merge_when_pipeline_succeeds": false,
		"references": map[string]any{
			"short": fmt.Sprintf("!%d", pr.number), "full": fmt.Sprintf("%s!%d", r.fullName(), pr.number),
		},
	}
}

// closedOnly returns closedAt for closed (not merged) PRs.
func closedOnly(pr *pullRequest) *time.Time {
	if pr.state == stateClosed {
		return pr.closedAt
	}
	return nil
}

// ---- helpers ----

// glProject resolves {id}; for non-GET requests on archived projects it answers per B-ARCH3.
func (s *Server) glProject(c *reqCtx) (*repo, bool) {
	id := c.param("id")
	var r *repo
	s.mu.Lock()
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		if cand, ok := s.repos[n]; ok && cand.provider == GitLab && !cand.deleted {
			r = cand
		}
	} else if i := strings.LastIndex(id, "/"); i > 0 {
		r = s.findRepoLocked(GitLab, id[:i], "", id[i+1:])
	}
	archived := r != nil && r.archived
	s.mu.Unlock()
	if r == nil {
		c.err(http.StatusNotFound, "404 Project Not Found")
		return nil, false
	}
	if archived && c.r.Method != http.MethodGet {
		if strings.HasSuffix(strings.TrimSuffix(c.r.URL.Path, "/"), "/merge") {
			c.err(http.StatusUnauthorized, "401 Unauthorized")
		} else {
			c.err(http.StatusForbidden, "403 Forbidden")
		}
		return nil, false
	}
	return r, true
}

func (s *Server) glMR(c *reqCtx, r *repo) (*pullRequest, bool) {
	n, err := strconv.Atoi(c.param("iid"))
	if err == nil {
		s.mu.Lock()
		pr := r.findPR(n)
		s.mu.Unlock()
		if pr != nil {
			return pr, true
		}
	}
	c.err(http.StatusNotFound, "404 Merge Request Not Found")
	return nil, false
}

func (s *Server) glWriteMR(c *reqCtx, status int, pr *pullRequest) {
	s.mu.Lock()
	body := s.glMRJSONLocked(c.base(), pr)
	s.mu.Unlock()
	c.json(status, body)
}

// glParams decodes a JSON object body and overlays query/form parameters that the body does not set.
func glParams(c *reqCtx) (map[string]any, bool) {
	params := map[string]any{}
	if !c.decode(&params) {
		return nil, false
	}
	if params == nil {
		params = map[string]any{}
	}
	for k, v := range c.r.URL.Query() {
		if _, ok := params[k]; !ok && len(v) > 0 {
			params[k] = v[0]
		}
	}
	return params, true
}

func paramString(params map[string]any, key string) (string, bool) {
	v, ok := params[key]
	if !ok || v == nil {
		return "", ok
	}
	switch x := v.(type) {
	case string:
		return x, true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(x), true
	default:
		b, _ := json.Marshal(x)
		return string(b), true
	}
}

func paramBool(params map[string]any, key string) bool {
	switch x := params[key].(type) {
	case bool:
		return x
	case string:
		b, _ := strconv.ParseBool(x)
		return b
	}
	return false
}

// paramLabels reads a label list given as a comma-separated string or an array.
func paramLabels(params map[string]any, key string) ([]string, bool) {
	v, ok := params[key]
	if !ok || v == nil {
		return nil, ok
	}
	var out []string
	switch x := v.(type) {
	case string:
		for _, l := range strings.Split(x, ",") {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
	case []any:
		for _, item := range x {
			if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
				out = append(out, strings.TrimSpace(str))
			}
		}
	}
	return out, true
}

// glEnsureLabelsLocked creates missing project labels with color #6699cc.
func (s *Server) glEnsureLabelsLocked(r *repo, names []string) {
	for _, name := range names {
		found := false
		for _, l := range r.labels {
			if l.name == name {
				found = true
				break
			}
		}
		if !found {
			r.labels = append(r.labels, &repoLabel{id: s.newIDLocked(), name: name, color: "#6699cc"})
		}
	}
}

// ---- handlers ----

func (s *Server) glGetProject(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	s.mu.Lock()
	body := glProjectJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, body)
}

func (s *Server) glListMRs(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	state := q.Get("state")
	src, tgt := q.Get("source_branch"), q.Get("target_branch")
	var wantLabels []string
	for _, l := range strings.Split(q.Get("labels"), ",") {
		if l = strings.TrimSpace(l); l != "" {
			wantLabels = append(wantLabels, l)
		}
	}
	pg := parsePage(c.r, "per_page", 20, 100)
	s.mu.Lock()
	now := s.now()
	var matched []*pullRequest
	for _, pr := range r.livePRs() {
		if pr.hidden(now) {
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
		if (src != "" && pr.source != src) || (tgt != "" && pr.target != tgt) {
			continue
		}
		all := true
		for _, l := range wantLabels {
			if !containsString(pr.labels, l) {
				all = false
				break
			}
		}
		if !all {
			continue
		}
		matched = append(matched, pr)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].number > matched[j].number })
	out := []any{}
	for _, pr := range pageSlice(matched, pg) {
		out = append(out, s.glMRJSONLocked(c.base(), pr))
	}
	s.mu.Unlock()
	setGitLabPageHeaders(c.w, c.r, pg, len(matched))
	c.json(http.StatusOK, out)
}

func (s *Server) glCreateMR(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	params, ok := glParams(c)
	if !ok {
		return
	}
	title, _ := paramString(params, "title")
	src, _ := paramString(params, "source_branch")
	tgt, _ := paramString(params, "target_branch")
	desc, _ := paramString(params, "description")
	labels, _ := paramLabels(params, "labels")
	var missing []string
	for _, f := range []struct{ name, v string }{{"title", title}, {"source_branch", src}, {"target_branch", tgt}} {
		if f.v == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		verb := " are missing"
		if len(missing) == 1 {
			verb = " is missing"
		}
		c.json(http.StatusBadRequest, map[string]any{"message": strings.Join(missing, ", ") + verb})
		return
	}
	pr, err := s.createPR(c.r.Context(), r, prCreate{
		title: title, body: desc, source: src, target: tgt, author: c.principal.name, labels: labels,
		check: func(chk prCheck) error {
			switch {
			case !chk.headOK:
				c.json(http.StatusBadRequest, map[string]any{"message": map[string]any{"source_branch": []string{"does not exist"}}})
			case !chk.baseOK:
				c.json(http.StatusBadRequest, map[string]any{"message": map[string]any{"target_branch": []string{"does not exist"}}})
			case chk.existing != nil:
				c.json(http.StatusConflict, map[string]any{"message": []string{
					fmt.Sprintf("Another open merge request already exists for this source branch: !%d", chk.existing.number)}})
			default:
				s.glEnsureLabelsLocked(r, labels)
				return nil
			}
			return errAnswered
		},
	})
	if err != nil {
		if !errors.Is(err, errAnswered) {
			c.err(http.StatusNotFound, "404 Project Not Found")
		}
		return
	}
	s.glWriteMR(c, http.StatusCreated, pr)
}

func (s *Server) glGetMR(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	pr, ok := s.glMR(c, r)
	if !ok {
		return
	}
	s.glWriteMR(c, http.StatusOK, pr)
}

func (s *Server) glUpdateMR(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	pr, ok := s.glMR(c, r)
	if !ok {
		return
	}
	params, ok := glParams(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	if tgt, ok := paramString(params, "target_branch"); ok && tgt != "" {
		if _, exists := s.branchSHA(ctx, r.dir, tgt); !exists {
			c.json(http.StatusBadRequest, map[string]any{"message": map[string]any{"target_branch": []string{"does not exist"}}})
			return
		}
	}
	stateEvent, _ := paramString(params, "state_event")
	if stateEvent != "" && stateEvent != "close" && stateEvent != "reopen" {
		c.json(http.StatusBadRequest, map[string]any{"error": "state_event does not have a valid value"})
		return
	}
	s.mu.Lock()
	now := s.now()
	retarget := false
	if v, ok := paramString(params, "title"); ok && v != "" {
		pr.title = v
	}
	if v, ok := paramString(params, "description"); ok {
		pr.body = v
	}
	if v, ok := paramString(params, "target_branch"); ok && v != "" && v != pr.target && pr.state == stateOpen {
		pr.target = v
		retarget = true
	}
	if labels, ok := paramLabels(params, "labels"); ok {
		s.glEnsureLabelsLocked(r, labels)
		pr.labels = dedupe(labels)
	}
	if add, ok := paramLabels(params, "add_labels"); ok {
		s.glEnsureLabelsLocked(r, add)
		for _, l := range add {
			if !containsString(pr.labels, l) {
				pr.labels = append(pr.labels, l)
			}
		}
	}
	if remove, ok := paramLabels(params, "remove_labels"); ok {
		kept := []string{}
		for _, l := range pr.labels {
			if !containsString(remove, l) {
				kept = append(kept, l)
			}
		}
		pr.labels = kept
	}
	pr.updatedAt = now
	s.mu.Unlock()
	switch stateEvent {
	case "close":
		_ = s.closePR(pr)
	case "reopen":
		_ = s.reopenPR(ctx, pr)
	}
	if retarget {
		s.refresh(ctx, pr)
	}
	s.glWriteMR(c, http.StatusOK, pr)
}

func (s *Server) glAcceptMR(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	pr, ok := s.glMR(c, r)
	if !ok {
		return
	}
	params, ok := glParams(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	// Mergeability is computed synchronously.
	s.refresh(ctx, pr)
	s.mu.Lock()
	src := pr.source
	head := pr.headSHA
	s.mu.Unlock()
	if tip, ok := s.branchSHA(ctx, r.dir, src); ok {
		head = tip
	}
	expected, hasSHA := paramString(params, "sha")
	if hasSHA && !strings.EqualFold(expected, head) {
		c.err(http.StatusConflict, "SHA does not match HEAD of source branch: "+head)
		return
	}
	s.mu.Lock()
	blocked := pr.state != stateOpen || pr.conflicts || len(s.missingRequiredLocked(pr)) > 0
	sn := snapshotLocked(pr)
	s.mu.Unlock()
	if blocked {
		c.err(http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	mergeMsg, hasMsg := paramString(params, "merge_commit_message")
	if hasMsg && strings.TrimSpace(mergeMsg) == "" {
		c.err(http.StatusUnprocessableEntity, "Branch cannot be merged")
		return
	}
	squashMsg, _ := paramString(params, "squash_commit_message")
	defMerge, _ := defaultMessages(sn, mergeMsg)
	if squashMsg == "" {
		squashMsg = sn.title
	}
	_, err := s.landMerge(ctx, pr, landOpts{
		author: c.principal.name, squash: paramBool(params, "squash"), mergeMessage: defMerge, squashMessage: squashMsg,
		expectedHead: expected,
	})
	if err != nil {
		if errors.Is(err, errHeadMismatch) {
			s.mu.Lock()
			h := pr.headSHA
			s.mu.Unlock()
			if tip, ok := s.branchSHA(ctx, r.dir, src); ok {
				h = tip
			}
			c.err(http.StatusConflict, "SHA does not match HEAD of source branch: "+h)
			return
		}
		c.err(http.StatusMethodNotAllowed, "405 Method Not Allowed")
		return
	}
	s.glWriteMR(c, http.StatusOK, pr)
}

// ---- labels ----

func glLabelJSON(l *repoLabel) map[string]any {
	return map[string]any{"id": l.id, "name": l.name, "color": l.color, "description": l.description, "text_color": "#FFFFFF"}
}

func (s *Server) glListLabels(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	pg := parsePage(c.r, "per_page", 20, 100)
	s.mu.Lock()
	all := append([]*repoLabel(nil), r.labels...)
	out := []any{}
	for _, l := range pageSlice(all, pg) {
		out = append(out, glLabelJSON(l))
	}
	s.mu.Unlock()
	setGitLabPageHeaders(c.w, c.r, pg, len(all))
	c.json(http.StatusOK, out)
}

func (s *Server) glCreateLabel(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	params, ok := glParams(c)
	if !ok {
		return
	}
	name, _ := paramString(params, "name")
	color, _ := paramString(params, "color")
	desc, _ := paramString(params, "description")
	if name == "" {
		c.json(http.StatusBadRequest, map[string]any{"message": "name is missing"})
		return
	}
	if color == "" {
		c.json(http.StatusBadRequest, map[string]any{"message": "color is missing"})
		return
	}
	s.mu.Lock()
	for _, l := range r.labels {
		if strings.EqualFold(l.name, name) {
			s.mu.Unlock()
			c.err(http.StatusConflict, "Label already exists")
			return
		}
	}
	l := &repoLabel{id: s.newIDLocked(), name: name, color: color, description: desc}
	r.labels = append(r.labels, l)
	out := glLabelJSON(l)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

// ---- commit statuses (B-GL3) ----

var glEvents = map[string]struct {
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

func (s *Server) glStatusJSONLocked(st *commitStatus) map[string]any {
	var ref any
	if st.ref != "" {
		ref = st.ref
	}
	return map[string]any{
		"id":            st.id,
		"sha":           st.sha,
		"ref":           ref,
		"status":        st.state,
		"name":          st.context,
		"target_url":    st.targetURL,
		"description":   st.description,
		"created_at":    providerTime(GitLab, st.createdAt),
		"started_at":    nil,
		"finished_at":   nil,
		"allow_failure": false,
		"coverage":      nil,
		"author":        map[string]any{"username": st.creator, "name": st.creator, "id": stableUserID("user:" + st.creator)},
	}
}

func (s *Server) glSetStatus(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	params, ok := glParams(c)
	if !ok {
		return
	}
	state, _ := paramString(params, "state")
	tr, known := glEvents[state]
	if !known {
		c.json(http.StatusBadRequest, map[string]any{"error": "state does not have a valid value", "message": "state does not have a valid value"})
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		c.err(http.StatusNotFound, "404 Commit Not Found")
		return
	}
	name, _ := paramString(params, "name")
	if name == "" {
		name, _ = paramString(params, "context")
	}
	if name == "" {
		name = "default"
	}
	ref, _ := paramString(params, "ref")
	targetURL, hasURL := paramString(params, "target_url")
	desc, hasDesc := paramString(params, "description")

	s.mu.Lock()
	defer s.mu.Unlock()
	var latest *commitStatus
	for _, st := range s.statusesForLocked(r, sha) {
		if st.context == name {
			latest = st
		}
	}
	current := "created"
	inPlace := latest != nil && (latest.state == "pending" || latest.state == "running")
	if inPlace {
		current = latest.state
	}
	if state == "running" && current == "created" {
		current = "pending"
	}
	if !containsString(tr.from, current) {
		msg := fmt.Sprintf(`Cannot transition status via :%s from :%s (Reason(s): Status cannot transition via "%s")`, tr.event, current, tr.event)
		c.err(http.StatusBadRequest, msg)
		return
	}
	now := s.now()
	st := latest
	if !inPlace {
		st = &commitStatus{repo: r, sha: sha, context: name, createdAt: now, creator: c.principal.name}
		s.addStatusLocked(st)
	}
	st.state = state
	st.updatedAt = now
	if ref != "" {
		st.ref = ref
	}
	if hasURL {
		st.targetURL = targetURL
	}
	if hasDesc {
		st.description = desc
	}
	c.json(http.StatusCreated, s.glStatusJSONLocked(st))
}

func (s *Server) glListStatuses(c *reqCtx) {
	r, ok := s.glProject(c)
	if !ok {
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		c.err(http.StatusNotFound, "404 Commit Not Found")
		return
	}
	pg := parsePage(c.r, "per_page", 20, 100)
	s.mu.Lock()
	all := s.statusesForLocked(r, sha)
	out := []any{}
	for _, st := range pageSlice(all, pg) {
		out = append(out, s.glStatusJSONLocked(st))
	}
	s.mu.Unlock()
	setGitLabPageHeaders(c.w, c.r, pg, len(all))
	c.json(http.StatusOK, out)
}
