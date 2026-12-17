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
)

const gtAPI = "/api/v1"
const gtRepoBase = gtAPI + "/repos/{owner}/{repo}"

// giteaRoutes registers the Gitea/Forgejo API for provider p.
func (s *Server) giteaRoutes(rt *router, p Provider) {
	rt.add(http.MethodGet, gtAPI+"/version", authNone, func(c *reqCtx) {
		version := "1.22.0"
		if p == Forgejo {
			version = "9.0.0+gitea-1.22.0"
		}
		c.json(http.StatusOK, map[string]any{"version": version})
	})
	rt.handle(http.MethodGet, gtAPI+"/user", func(c *reqCtx) { c.json(http.StatusOK, gtUserJSON(c.principal.name)) })
	rt.handle(http.MethodGet, gtRepoBase, s.gtGetRepo)
	rt.handle(http.MethodGet, gtRepoBase+"/pulls", s.gtListPRs)
	rt.handle(http.MethodPost, gtRepoBase+"/pulls", s.gtCreatePR)
	rt.handle(http.MethodGet, gtRepoBase+"/pulls/{index}", s.gtGetPR)
	rt.handle(http.MethodPatch, gtRepoBase+"/pulls/{index}", s.gtEditPR)
	rt.handle(http.MethodGet, gtRepoBase+"/pulls/{index}/merge", s.gtIsMerged)
	rt.handle(http.MethodPost, gtRepoBase+"/pulls/{index}/merge", s.gtMerge)
	rt.handle(http.MethodGet, gtRepoBase+"/labels", s.gtListLabels)
	rt.handle(http.MethodPost, gtRepoBase+"/labels", s.gtCreateLabel)
	rt.handle(http.MethodGet, gtRepoBase+"/issues/{index}/labels", s.gtListIssueLabels)
	rt.handle(http.MethodPost, gtRepoBase+"/issues/{index}/labels", s.gtAddIssueLabels)
	rt.handle(http.MethodDelete, gtRepoBase+"/issues/{index}/labels/{id}", s.gtDeleteIssueLabel)
	rt.handle(http.MethodPost, gtRepoBase+"/statuses/{sha}", s.gtCreateStatus)
	rt.handle(http.MethodGet, gtRepoBase+"/statuses/{sha}", s.gtListStatuses)
	rt.handle(http.MethodGet, gtRepoBase+"/commits/{sha}/statuses", s.gtListStatuses)
	rt.handle(http.MethodGet, gtRepoBase+"/commits/{sha}/status", s.gtCombinedStatus)
}

// ---- JSON ----

func gtUserJSON(login string) map[string]any {
	return map[string]any{
		"id": stableUserID("user:" + login), "login": login, "username": login, "full_name": login,
		"email": login + "@users.noreply.gitea.test",
	}
}

func gtRepoJSON(base string, r *repo) map[string]any {
	full := r.fullName()
	return map[string]any{
		"id":             r.id,
		"owner":          gtUserJSON(r.owner),
		"name":           r.name,
		"full_name":      full,
		"description":    "",
		"empty":          false,
		"private":        false,
		"fork":           false,
		"html_url":       base + "/" + full,
		"clone_url":      base + "/" + full + ".git",
		"ssh_url":        "",
		"default_branch": r.defaultBranch,
		"archived":       r.archived,
		"created_at":     providerTime(Gitea, r.createdAt),
		"updated_at":     providerTime(Gitea, r.createdAt),
		"permissions":    map[string]any{"admin": true, "push": true, "pull": true},
	}
}

func gtLabelJSON(base string, r *repo, l *repoLabel) map[string]any {
	return map[string]any{
		"id":          l.id,
		"name":        l.name,
		"color":       l.color,
		"description": l.description,
		"exclusive":   false,
		"is_archived": false,
		"url":         fmt.Sprintf("%s%s/repos/%s/labels/%d", base, gtAPI, r.fullName(), l.id),
	}
}

// gtLabelByNameLocked returns the first repository label with name.
func gtLabelByNameLocked(r *repo, name string) *repoLabel {
	for _, l := range r.labels {
		if l.name == name {
			return l
		}
	}
	return nil
}

func (s *Server) gtPRJSONLocked(base string, pr *pullRequest) map[string]any {
	r := pr.repo
	repoJSON := gtRepoJSON(base, r)
	labels := []any{}
	for _, name := range pr.labels {
		l := gtLabelByNameLocked(r, name)
		if l == nil {
			l = &repoLabel{id: s.labelNumberLocked(r.fullName() + "\x00" + name), name: name, color: "ededed"}
		}
		labels = append(labels, gtLabelJSON(base, r, l))
	}
	state := "open"
	if pr.state != stateOpen {
		state = "closed"
	}
	var mergeCommit any
	if pr.state == stateMerged {
		mergeCommit = pr.mergeCommitSHA
	}
	headRef, _ := pullRefs(r.provider, pr.number)
	return map[string]any{
		"id":               pr.id,
		"number":           pr.number,
		"title":            pr.title,
		"body":             pr.body,
		"state":            state,
		"user":             gtUserJSON(pr.author),
		"labels":           labels,
		"assignees":        []any{},
		"milestone":        nil,
		"comments":         0,
		"is_locked":        false,
		"merged":           pr.state == stateMerged,
		"merged_at":        providerTimePtr(Gitea, pr.mergedAt),
		"closed_at":        providerTimePtr(Gitea, pr.closedAt),
		"created_at":       providerTime(Gitea, pr.createdAt),
		"updated_at":       providerTime(Gitea, pr.updatedAt),
		"mergeable":        pr.state == stateOpen && pr.mergeabilityKnown(s.now()) && !pr.conflicts,
		"merge_commit_sha": mergeCommit,
		"merge_base":       pr.baseSHA,
		"html_url":         fmt.Sprintf("%s/%s/pulls/%d", base, r.fullName(), pr.number),
		"url":              fmt.Sprintf("%s/%s/pulls/%d", base, r.fullName(), pr.number),
		"diff_url":         fmt.Sprintf("%s/%s/pulls/%d.diff", base, r.fullName(), pr.number),
		"patch_url":        fmt.Sprintf("%s/%s/pulls/%d.patch", base, r.fullName(), pr.number),
		"head": map[string]any{
			"label": pr.source, "ref": headRef, "sha": pr.headSHA, "repo_id": r.id, "repo": repoJSON,
		},
		"base": map[string]any{
			"label": pr.target, "ref": pr.target, "sha": pr.baseSHA, "repo_id": r.id, "repo": repoJSON,
		},
	}
}

// ---- helpers ----

const gtNotFound = "The target couldn't be found."

func (s *Server) gtRepo(c *reqCtx) (*repo, bool) {
	r := s.findRepo(c.p, c.param("owner"), "", c.param("repo"))
	if r == nil {
		c.err(http.StatusNotFound, gtNotFound)
		return nil, false
	}
	return r, true
}

func (s *Server) gtPR(c *reqCtx, r *repo) (*pullRequest, bool) {
	n, err := strconv.Atoi(c.param("index"))
	if err == nil {
		s.mu.Lock()
		pr := r.findPR(n)
		s.mu.Unlock()
		if pr != nil {
			return pr, true
		}
	}
	c.err(http.StatusNotFound, gtNotFound)
	return nil, false
}

func (s *Server) gtWritePR(c *reqCtx, status int, pr *pullRequest) {
	s.mu.Lock()
	body := s.gtPRJSONLocked(c.base(), pr)
	s.mu.Unlock()
	c.json(status, body)
}

// gtArchived answers 423 for an archived repository (B-ARCH4).
func (s *Server) gtArchived(c *reqCtx, r *repo) bool {
	s.mu.Lock()
	archived := r.archived
	id, full := r.id, r.fullName()
	s.mu.Unlock()
	if archived {
		c.err(http.StatusLocked, fmt.Sprintf("<Repository %d:%s> is archived", id, full))
		return true
	}
	return false
}

// ---- pull requests ----

func (s *Server) gtGetRepo(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	s.mu.Lock()
	body := gtRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, body)
}

func (s *Server) gtListPRs(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	state := c.query("state")
	pg := parsePage(c.r, "limit", 30, 50)
	s.mu.Lock()
	now := s.now()
	var matched []*pullRequest
	for _, pr := range r.livePRs() {
		if pr.hidden(now) {
			continue
		}
		if state == "open" && pr.state != stateOpen {
			continue
		}
		if state == "closed" && pr.state == stateOpen {
			continue
		}
		matched = append(matched, pr)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].number > matched[j].number })
	out := []any{}
	for _, pr := range pageSlice(matched, pg) {
		out = append(out, s.gtPRJSONLocked(c.base(), pr))
	}
	s.mu.Unlock()
	c.w.Header().Set("X-Total-Count", strconv.Itoa(len(matched)))
	setLinkHeader(c.w, c.r, "limit", pg, len(matched))
	c.json(http.StatusOK, out)
}

func (s *Server) gtCreatePR(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	if s.gtArchived(c, r) {
		return
	}
	var body struct {
		Title  string  `json:"title"`
		Head   string  `json:"head"`
		Base   string  `json:"base"`
		Body   string  `json:"body"`
		Labels []int64 `json:"labels"`
	}
	if !c.decode(&body) {
		return
	}
	head := body.Head
	if _, branch, found := strings.Cut(head, ":"); found {
		head = branch
	}
	if head == body.Base {
		c.err(http.StatusUnprocessableEntity, "Invalid PullRequest: There are no changes between the head and the base")
		return
	}
	pr, err := s.createPR(c.r.Context(), r, prCreate{
		title: body.Title, body: body.Body, source: head, target: body.Base, author: c.principal.name,
		check: func(chk prCheck) error {
			switch {
			case !chk.headOK || !chk.baseOK:
				c.err(http.StatusNotFound, gtNotFound)
			case chk.existing != nil:
				c.err(http.StatusConflict, fmt.Sprintf("pull request already exists for these targets [id: %d, issue_id: %d, head_repo_id: %d, base_repo_id: %d, head_branch: %s, base_branch: %s]",
					chk.existing.id, chk.existing.id, r.id, r.id, head, body.Base))
			default:
				return nil
			}
			return errAnswered
		},
	})
	if err != nil {
		if !errors.Is(err, errAnswered) {
			c.err(http.StatusNotFound, gtNotFound)
		}
		return
	}
	if len(body.Labels) > 0 {
		s.mu.Lock()
		for _, id := range body.Labels {
			for _, l := range r.labels {
				if l.id == id && !containsString(pr.labels, l.name) {
					pr.labels = append(pr.labels, l.name)
				}
			}
		}
		s.mu.Unlock()
	}
	s.gtWritePR(c, http.StatusCreated, pr)
}

func (s *Server) gtGetPR(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	pr, ok := s.gtPR(c, r)
	if !ok {
		return
	}
	s.gtWritePR(c, http.StatusOK, pr)
}

func (s *Server) gtEditPR(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	pr, ok := s.gtPR(c, r)
	if !ok {
		return
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if !c.decode(&body) {
		return
	}
	ctx := c.r.Context()
	if body.Base != nil && *body.Base != "" {
		if _, exists := s.branchSHA(ctx, r.dir, *body.Base); !exists {
			c.err(http.StatusNotFound, gtNotFound)
			return
		}
	}
	s.mu.Lock()
	state := pr.state
	if body.State != nil && *body.State != "" && state == stateMerged {
		s.mu.Unlock()
		c.err(http.StatusPreconditionFailed, "cannot change state of this pull request, it was already merged")
		return
	}
	now := s.now()
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
	}
	if body.Body != nil {
		pr.body = *body.Body
	}
	retarget := false
	if body.Base != nil && *body.Base != "" && *body.Base != pr.target && pr.state == stateOpen {
		pr.target = *body.Base
		retarget = true
	}
	pr.updatedAt = now
	s.mu.Unlock()
	if body.State != nil {
		switch {
		case *body.State == "closed" && state == stateOpen:
			_ = s.closePR(pr)
		case *body.State == "open" && state == stateClosed:
			_ = s.reopenPR(ctx, pr)
		}
	}
	if retarget {
		s.refresh(ctx, pr)
	}
	s.gtWritePR(c, http.StatusCreated, pr)
}

func (s *Server) gtIsMerged(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	pr, ok := s.gtPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	merged := pr.state == stateMerged
	s.mu.Unlock()
	if merged {
		c.empty(http.StatusNoContent)
		return
	}
	c.empty(http.StatusNotFound)
}

func (s *Server) gtMerge(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	if s.gtArchived(c, r) {
		return
	}
	pr, ok := s.gtPR(c, r)
	if !ok {
		return
	}
	var body struct {
		Do                string `json:"Do"`
		MergeTitleField   string `json:"MergeTitleField"`
		MergeMessageField string `json:"MergeMessageField"`
		HeadCommitID      string `json:"head_commit_id"`
		ForceMerge        bool   `json:"force_merge"`
		DeleteBranch      bool   `json:"delete_branch_after_merge"`
	}
	if !c.decode(&body) {
		return
	}
	squash := false
	switch body.Do {
	case "", "merge":
	case "squash":
		squash = true
	default:
		c.err(http.StatusMethodNotAllowed, fmt.Sprintf("merge style %q is not allowed", body.Do))
		return
	}
	s.mu.Lock()
	state := pr.state
	known := pr.mergeabilityKnown(s.now())
	conflicts := pr.conflicts
	missing := s.missingRequiredLocked(pr)
	head := pr.headSHA
	owner := r.owner
	sn := snapshotLocked(pr)
	s.mu.Unlock()
	switch state {
	case stateMerged:
		c.err(http.StatusMethodNotAllowed, "Pull request has already been merged")
		return
	case stateClosed:
		c.err(http.StatusNotFound, gtNotFound)
		return
	}
	if !known || conflicts {
		c.err(http.StatusMethodNotAllowed, "Please try again later")
		return
	}
	if len(missing) > 0 && !(body.ForceMerge && strings.EqualFold(c.principal.name, owner)) {
		c.err(http.StatusMethodNotAllowed, "Not all required status checks successful")
		return
	}
	if body.HeadCommitID != "" && !strings.EqualFold(body.HeadCommitID, head) {
		c.err(http.StatusConflict, "head out of date")
		return
	}
	mergeMsg, squashMsg := defaultMessages(sn, body.MergeMessageField)
	if body.MergeTitleField != "" {
		mergeMsg = body.MergeTitleField
		if body.MergeMessageField != "" {
			mergeMsg += "\n\n" + body.MergeMessageField
		}
		squashMsg = mergeMsg
	}
	ctx := c.r.Context()
	_, err := s.landMerge(ctx, pr, landOpts{
		author: c.principal.name, squash: squash, mergeMessage: mergeMsg, squashMessage: squashMsg, expectedHead: body.HeadCommitID,
	})
	if err != nil {
		switch {
		case errors.Is(err, errHeadMismatch):
			c.err(http.StatusConflict, "head out of date")
		case errors.Is(err, errMergeConflict):
			c.err(http.StatusConflict, "Merge conflicts")
		case errors.Is(err, errPRNotOpen):
			c.err(http.StatusMethodNotAllowed, "Pull request has already been merged")
		default:
			c.err(http.StatusMethodNotAllowed, err.Error())
		}
		return
	}
	if body.DeleteBranch {
		r.gitMu.Lock()
		s.deleteBranchLocked(ctx, r, sn.source, c.principal.name)
		r.gitMu.Unlock()
	}
	c.empty(http.StatusOK)
}

// ---- labels ----

var gtColorRe = regexp.MustCompile(`^#?([0-9a-fA-F]{6}|[0-9a-fA-F]{3})$`)

func (s *Server) gtListLabels(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	pg := parsePage(c.r, "limit", 30, 50)
	s.mu.Lock()
	all := append([]*repoLabel(nil), r.labels...)
	out := []any{}
	for _, l := range pageSlice(all, pg) {
		out = append(out, gtLabelJSON(c.base(), r, l))
	}
	s.mu.Unlock()
	c.w.Header().Set("X-Total-Count", strconv.Itoa(len(all)))
	c.json(http.StatusOK, out)
}

func (s *Server) gtCreateLabel(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !c.decode(&body) {
		return
	}
	if body.Name == "" {
		c.err(http.StatusUnprocessableEntity, "Name: Required")
		return
	}
	if !gtColorRe.MatchString(body.Color) {
		c.err(http.StatusUnprocessableEntity, "bad color code")
		return
	}
	s.mu.Lock()
	l := &repoLabel{id: s.newIDLocked(), name: body.Name, color: strings.TrimPrefix(body.Color, "#"), description: body.Description}
	r.labels = append(r.labels, l)
	out := gtLabelJSON(c.base(), r, l)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

func (s *Server) gtPRLabelsJSONLocked(base string, r *repo, pr *pullRequest) []any {
	out := []any{}
	for _, name := range pr.labels {
		if l := gtLabelByNameLocked(r, name); l != nil {
			out = append(out, gtLabelJSON(base, r, l))
		}
	}
	return out
}

func (s *Server) gtListIssueLabels(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	pr, ok := s.gtPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	out := s.gtPRLabelsJSONLocked(c.base(), r, pr)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

func (s *Server) gtAddIssueLabels(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	pr, ok := s.gtPR(c, r)
	if !ok {
		return
	}
	var body struct {
		Labels []json.RawMessage `json:"labels"`
	}
	if !c.decode(&body) {
		return
	}
	s.mu.Lock()
	for _, raw := range body.Labels {
		var l *repoLabel
		var id int64
		var name string
		if json.Unmarshal(raw, &id) == nil {
			for _, cand := range r.labels {
				if cand.id == id {
					l = cand
					break
				}
			}
		} else if json.Unmarshal(raw, &name) == nil {
			if n, err := strconv.ParseInt(name, 10, 64); err == nil {
				for _, cand := range r.labels {
					if cand.id == n {
						l = cand
						break
					}
				}
			}
			if l == nil {
				l = gtLabelByNameLocked(r, name)
			}
		}
		if l != nil && !containsString(pr.labels, l.name) {
			pr.labels = append(pr.labels, l.name)
		}
	}
	pr.updatedAt = s.now()
	out := s.gtPRLabelsJSONLocked(c.base(), r, pr)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

func (s *Server) gtDeleteIssueLabel(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	pr, ok := s.gtPR(c, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(c.param("id"), 10, 64)
	s.mu.Lock()
	var label *repoLabel
	for _, l := range r.labels {
		if l.id == id {
			label = l
			break
		}
	}
	if label == nil {
		s.mu.Unlock()
		c.err(http.StatusUnprocessableEntity, fmt.Sprintf("label does not exist [id: %s]", c.param("id")))
		return
	}
	kept := []string{}
	for _, name := range pr.labels {
		if name != label.name {
			kept = append(kept, name)
		}
	}
	pr.labels = kept
	pr.updatedAt = s.now()
	s.mu.Unlock()
	c.empty(http.StatusNoContent)
}

// ---- statuses (B-GT3) ----

var gtStatusPriority = map[string]int{"error": 0, "failure": 1, "warning": 2, "pending": 3, "success": 4}

func (s *Server) gtStatusJSONLocked(base string, st *commitStatus) map[string]any {
	return map[string]any{
		"id":          st.id,
		"status":      st.state,
		"target_url":  st.targetURL,
		"description": st.description,
		"context":     st.context,
		"creator":     gtUserJSON(st.creator),
		"created_at":  providerTime(Gitea, st.createdAt),
		"updated_at":  providerTime(Gitea, st.updatedAt),
		"url":         fmt.Sprintf("%s%s/repos/%s/statuses/%s", base, gtAPI, st.repo.fullName(), st.sha),
	}
}

func (s *Server) gtCreateStatus(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	var body struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !c.decode(&body) {
		return
	}
	if _, valid := gtStatusPriority[body.State]; !valid {
		c.err(http.StatusUnprocessableEntity, "State: invalid status state")
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		if c.p == Forgejo {
			c.err(http.StatusNotFound, gtNotFound)
		} else {
			c.err(http.StatusInternalServerError, fmt.Sprintf("CreateCommitStatus: GetCommit: object does not exist [id: %s, rel_path: ]", c.param("sha")))
		}
		return
	}
	s.mu.Lock()
	now := s.now()
	st := &commitStatus{repo: r, sha: sha, context: body.Context, state: body.State, description: body.Description,
		targetURL: body.TargetURL, createdAt: now, updatedAt: now, creator: c.principal.name}
	s.addStatusLocked(st)
	out := s.gtStatusJSONLocked(c.base(), st)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

func (s *Server) gtListStatuses(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		c.json(http.StatusOK, []any{})
		return
	}
	pg := parsePage(c.r, "limit", 30, 50)
	s.mu.Lock()
	all := s.statusesForLocked(r, sha)
	if sortBy := c.query("sort"); sortBy == "recentupdate" || sortBy == "highestindex" {
		for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
			all[i], all[j] = all[j], all[i]
		}
	}
	out := []any{}
	for _, st := range pageSlice(all, pg) {
		out = append(out, s.gtStatusJSONLocked(c.base(), st))
	}
	s.mu.Unlock()
	c.w.Header().Set("X-Total-Count", strconv.Itoa(len(all)))
	setLinkHeader(c.w, c.r, "limit", pg, len(all))
	c.json(http.StatusOK, out)
}

func (s *Server) gtCombinedStatus(c *reqCtx) {
	r, ok := s.gtRepo(c)
	if !ok {
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		c.err(http.StatusNotFound, gtNotFound)
		return
	}
	s.mu.Lock()
	latest := map[string]*commitStatus{}
	var order []string
	for _, st := range s.statusesForLocked(r, sha) {
		if _, ok := latest[st.context]; !ok {
			order = append(order, st.context)
		}
		latest[st.context] = st
	}
	if len(order) == 0 {
		s.mu.Unlock()
		writeEmpty(c.w, http.StatusOK)
		return
	}
	state := "success"
	statuses := []any{}
	for _, ctx := range order {
		st := latest[ctx]
		if gtStatusPriority[st.state] < gtStatusPriority[state] {
			state = st.state
		}
		statuses = append(statuses, s.gtStatusJSONLocked(c.base(), st))
	}
	repoJSON := gtRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{
		"state": state, "sha": sha, "total_count": len(statuses), "statuses": statuses, "repository": repoJSON,
		"commit_url": fmt.Sprintf("%s%s/repos/%s/commits/%s", c.base(), gtAPI, r.fullName(), sha),
		"url":        fmt.Sprintf("%s%s/repos/%s/commits/%s/status", c.base(), gtAPI, r.fullName(), sha),
	})
}
