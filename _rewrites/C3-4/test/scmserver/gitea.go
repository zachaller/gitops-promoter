package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const gtAPI = "/api/v1"

var (
	gtColorRe      = regexp.MustCompile(`^#?([0-9a-fA-F]{6}|[0-9a-fA-F]{3})$`)
	gtStatusStates = []string{"pending", "success", "error", "failure", "warning"}
)

type gtHandler func(w http.ResponseWriter, r *http.Request, pr principal, rp *repo)

func (s *Server) registerGitea(mux *http.ServeMux, p Provider) {
	mux.HandleFunc("GET "+gtAPI+"/version", func(w http.ResponseWriter, _ *http.Request) {
		version := "1.22.0"
		if p == Forgejo {
			version = "9.0.0+gitea-1.22.0"
		}
		writeJSON(w, http.StatusOK, map[string]any{"version": version})
	})
	mux.HandleFunc("GET "+gtAPI+"/user", s.rest(p, func(w http.ResponseWriter, r *http.Request, pr principal) {
		writeJSON(w, http.StatusOK, giteaUserJSON(pr.name))
	}))
	const repoBase = gtAPI + "/repos/{o}/{r}"
	mux.HandleFunc("GET "+repoBase, s.gtRepo(p, s.gtGetRepo))
	mux.HandleFunc("GET "+repoBase+"/pulls", s.gtRepo(p, s.gtListPulls))
	mux.HandleFunc("POST "+repoBase+"/pulls", s.gtRepo(p, s.gtCreatePull))
	mux.HandleFunc("GET "+repoBase+"/pulls/{index}", s.gtRepo(p, s.gtGetPull))
	mux.HandleFunc("PATCH "+repoBase+"/pulls/{index}", s.gtRepo(p, s.gtEditPull))
	mux.HandleFunc("GET "+repoBase+"/pulls/{index}/merge", s.gtRepo(p, s.gtIsMerged))
	mux.HandleFunc("POST "+repoBase+"/pulls/{index}/merge", s.gtRepo(p, s.gtMerge))
	mux.HandleFunc("GET "+repoBase+"/labels", s.gtRepo(p, s.gtListLabels))
	mux.HandleFunc("POST "+repoBase+"/labels", s.gtRepo(p, s.gtCreateLabel))
	mux.HandleFunc("GET "+repoBase+"/issues/{index}/labels", s.gtRepo(p, s.gtIssueLabels))
	mux.HandleFunc("POST "+repoBase+"/issues/{index}/labels", s.gtRepo(p, s.gtAddIssueLabels))
	mux.HandleFunc("DELETE "+repoBase+"/issues/{index}/labels/{id}", s.gtRepo(p, s.gtDeleteIssueLabel))
	mux.HandleFunc("POST "+repoBase+"/statuses/{sha}", s.gtRepo(p, s.gtCreateStatus))
	mux.HandleFunc("GET "+repoBase+"/statuses/{sha}", s.gtRepo(p, s.gtListStatuses))
	mux.HandleFunc("GET "+repoBase+"/commits/{ref}/statuses", s.gtRepo(p, s.gtListStatuses))
	mux.HandleFunc("GET "+repoBase+"/commits/{ref}/status", s.gtRepo(p, s.gtCombinedStatus))
}

func gtNotFound(w http.ResponseWriter, p Provider) {
	writeProviderError(w, p, http.StatusNotFound, "The target couldn't be found.")
}

func (s *Server) gtRepo(p Provider, h gtHandler) http.HandlerFunc {
	return s.rest(p, func(w http.ResponseWriter, r *http.Request, pr principal) {
		rp := s.findRepo(p, r.PathValue("o"), "", r.PathValue("r"))
		if rp == nil {
			gtNotFound(w, p)
			return
		}
		h(w, r, pr, rp)
	})
}

func (s *Server) gtPR(w http.ResponseWriter, r *http.Request, rp *repo) (int64, bool) {
	n, err := strconv.Atoi(r.PathValue("index"))
	if err == nil {
		if id, ok := s.prIDByNumber(rp, n); ok {
			return id, true
		}
	}
	gtNotFound(w, rp.provider)
	return 0, false
}

func giteaUserJSON(name string) map[string]any {
	return map[string]any{
		"id":        stableUserID(name),
		"login":     name,
		"username":  name,
		"full_name": name,
		"email":     name + "@users.noreply.example.com",
	}
}

func giteaRepoJSON(base string, rp *repo) map[string]any {
	return map[string]any{
		"id":             rp.id,
		"owner":          giteaUserJSON(rp.owner),
		"name":           rp.name,
		"full_name":      rp.fullName(),
		"html_url":       base + "/" + rp.fullName(),
		"clone_url":      cloneURL(base, rp),
		"url":            base + gtAPI + "/repos/" + rp.fullName(),
		"default_branch": rp.defaultBranch,
		"private":        false,
		"empty":          false,
		"created_at":     timeOrNil(rp.createdAt, layoutGitHub),
		"updated_at":     timeOrNil(rp.createdAt, layoutGitHub),
	}
}

func gtLabelJSON(base string, rp *repo, l repoLabel) map[string]any {
	return map[string]any{
		"id":          l.id,
		"name":        l.name,
		"color":       strings.TrimPrefix(l.color, "#"),
		"description": l.description,
		"exclusive":   false,
		"is_archived": false,
		"url":         base + gtAPI + "/repos/" + rp.fullName() + "/labels/" + strconv.FormatInt(l.id, 10),
	}
}

// giteaPullJSON renders a pull request (B-GT4).
func giteaPullJSON(base string, v prView) map[string]any {
	pr, rp := v.pr, v.rp
	state := "open"
	if !pr.isOpen() {
		state = "closed"
	}
	labels := []any{}
	for _, l := range v.labels {
		labels = append(labels, gtLabelJSON(base, rp, l))
	}
	var mergeSHA any
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
	}
	repoJSON := giteaRepoJSON(base, rp)
	return map[string]any{
		"id":               pr.id,
		"number":           pr.number,
		"title":            pr.title,
		"body":             pr.body,
		"state":            state,
		"user":             giteaUserJSON(pr.author),
		"labels":           labels,
		"merged":           pr.state == stateMerged,
		"merged_at":        timePtrOrNil(pr.mergedAt, layoutGitHub),
		"closed_at":        timePtrOrNil(pr.closedAt, layoutGitHub),
		"created_at":       timeOrNil(pr.createdAt, layoutGitHub),
		"updated_at":       timeOrNil(pr.updatedAt, layoutGitHub),
		"mergeable":        pr.isOpen() && v.known && !pr.conflicts,
		"merge_commit_sha": mergeSHA,
		"html_url":         base + "/" + rp.fullName() + "/pulls/" + strconv.Itoa(pr.number),
		"url":              base + "/" + rp.fullName() + "/pulls/" + strconv.Itoa(pr.number),
		"diff_url":         base + "/" + rp.fullName() + "/pulls/" + strconv.Itoa(pr.number) + ".diff",
		"is_locked":        false,
		"comments":         0,
		"head": map[string]any{
			"label": pr.source, "ref": fmt.Sprintf("refs/pull/%d/head", pr.number), "sha": pr.headSHA,
			"repo_id": rp.id, "repo": repoJSON,
		},
		"base": map[string]any{
			"label": pr.target, "ref": pr.target, "sha": pr.baseSHA, "repo_id": rp.id, "repo": repoJSON,
		},
	}
}

func (s *Server) gtWritePull(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	v, ok := s.view(rp, id)
	if !ok {
		gtNotFound(w, rp.provider)
		return
	}
	writeJSON(w, status, giteaPullJSON(baseURL(r), v))
}

func (s *Server) gtGetRepo(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	writeJSON(w, http.StatusOK, giteaRepoJSON(baseURL(r), rp))
}

func gtPage[T any](w http.ResponseWriter, r *http.Request, items []T, link bool) []T {
	p := newPager(r, "limit", 30, 50, len(items))
	w.Header().Set("X-Total-Count", strconv.Itoa(len(items)))
	if link {
		p.setLink(w, r, "limit")
	}
	return pageOf(p, items)
}

func (s *Server) gtListPulls(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	state := r.URL.Query().Get("state")
	s.mu.Lock()
	var views []prView
	prs := s.listVisibleLocked(rp)
	for i := len(prs) - 1; i >= 0; i-- {
		pr := prs[i]
		switch state {
		case "open":
			if !pr.isOpen() {
				continue
			}
		case "closed":
			if pr.isOpen() {
				continue
			}
		}
		views = append(views, s.viewLocked(rp, pr))
	}
	s.mu.Unlock()
	out := []any{}
	for _, v := range gtPage(w, r, views, true) {
		out = append(out, giteaPullJSON(baseURL(r), v))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gtCreatePull(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body struct {
		Title  string  `json:"title"`
		Head   string  `json:"head"`
		Base   string  `json:"base"`
		Body   string  `json:"body"`
		Labels []int64 `json:"labels"`
	}
	if !decodeBody(w, r, rp.provider, &body) {
		return
	}
	head := body.Head
	if _, b, ok := strings.Cut(head, ":"); ok {
		head = b
	}
	ctx := r.Context()
	_, ok1 := branchSHA(ctx, rp.dir, head)
	_, ok2 := branchSHA(ctx, rp.dir, body.Base)
	if head == "" || body.Base == "" || !ok1 || !ok2 {
		gtNotFound(w, rp.provider)
		return
	}
	if head == body.Base {
		writeProviderError(w, rp.provider, http.StatusUnprocessableEntity,
			"Invalid PullRequest: There are no changes between the head and the base")
		return
	}
	if body.Title == "" {
		writeProviderError(w, rp.provider, http.StatusUnprocessableEntity, "[Title]: Required")
		return
	}
	s.mu.Lock()
	if existing := s.openPRForLocked(rp, head, body.Base); existing != nil {
		msg := fmt.Sprintf("pull request already exists for these targets [id: %d, issue_id: %d, head_repo_id: %d, base_repo_id: %d, head_branch: %s, base_branch: %s]",
			existing.id, existing.id, rp.id, rp.id, head, body.Base)
		s.mu.Unlock()
		writeProviderError(w, rp.provider, http.StatusConflict, msg)
		return
	}
	var labels []string
	for _, id := range body.Labels {
		for _, l := range rp.labels {
			if l.id == id && !slices.Contains(labels, l.name) {
				labels = append(labels, l.name)
			}
		}
	}
	s.mu.Unlock()
	id := s.createPR(ctx, rp, createPROptions{title: body.Title, body: body.Body, source: head, target: body.Base, author: pr.name, labels: labels})
	s.gtWritePull(w, r, rp, id, http.StatusCreated)
}

func (s *Server) gtGetPull(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.gtPR(w, r, rp)
	if !ok {
		return
	}
	s.gtWritePull(w, r, rp, id, http.StatusOK)
}

func (s *Server) gtEditPull(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.gtPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if !decodeBody(w, r, rp.provider, &body) {
		return
	}
	ctx := r.Context()
	snap := s.prSnapshot(id)
	if snap == nil {
		gtNotFound(w, rp.provider)
		return
	}
	if body.State != nil && *body.State != "" {
		switch *body.State {
		case "open", "closed":
		default:
			writeProviderError(w, rp.provider, http.StatusUnprocessableEntity, "[State]: invalid state")
			return
		}
		if snap.state == stateMerged {
			writeProviderError(w, rp.provider, http.StatusPreconditionFailed, "cannot change state of this pull request, it was already merged")
			return
		}
	}
	newBase := ""
	if body.Base != nil && *body.Base != "" && *body.Base != snap.target {
		if _, ok := branchSHA(ctx, rp.dir, *body.Base); !ok {
			gtNotFound(w, rp.provider)
			return
		}
		newBase = *body.Base
	}
	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		changed := false
		if body.Title != nil && *body.Title != "" && *body.Title != p.title {
			p.title = *body.Title
			changed = true
		}
		if body.Body != nil && *body.Body != p.body {
			p.body = *body.Body
			changed = true
		}
		if changed {
			p.updatedAt = s.now()
		}
	}
	s.mu.Unlock()
	if newBase != "" && snap.isOpen() {
		s.retargetPR(ctx, rp, id, newBase)
	}
	if body.State != nil {
		switch {
		case *body.State == "closed" && snap.isOpen():
			_ = s.closePR(ctx, rp, id)
		case *body.State == "open" && snap.state == stateClosed:
			_ = s.reopenPR(ctx, rp, id)
			if newBase != "" {
				s.retargetPR(ctx, rp, id, newBase)
			}
		}
	}
	s.gtWritePull(w, r, rp, id, http.StatusCreated)
}

func (s *Server) gtIsMerged(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.gtPR(w, r, rp)
	if !ok {
		return
	}
	if snap := s.prSnapshot(id); snap != nil && snap.state == stateMerged {
		writeEmpty(w, http.StatusNoContent)
		return
	}
	writeEmpty(w, http.StatusNotFound)
}

// gtMerge implements B-GT2.
func (s *Server) gtMerge(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	id, ok := s.gtPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		Do                string `json:"Do"`
		MergeTitleField   string `json:"MergeTitleField"`
		MergeMessageField string `json:"MergeMessageField"`
		HeadCommitID      string `json:"head_commit_id"`
		ForceMerge        bool   `json:"force_merge"`
	}
	if !decodeBody(w, r, rp.provider, &body) {
		return
	}
	p := rp.provider
	squash := false
	switch body.Do {
	case "", "merge":
	case "squash":
		squash = true
	case "rebase", "rebase-merge", "fast-forward-only", "manually-merged":
		writeProviderError(w, p, http.StatusMethodNotAllowed, "merge style "+body.Do+" is not allowed")
		return
	default:
		writeProviderError(w, p, http.StatusUnprocessableEntity, "[Do]: invalid merge style")
		return
	}
	s.mu.Lock()
	cur, ok := s.prs[id]
	if !ok {
		s.mu.Unlock()
		gtNotFound(w, p)
		return
	}
	switch cur.state {
	case stateMerged:
		s.mu.Unlock()
		writeProviderError(w, p, http.StatusMethodNotAllowed, "Pull request has already been merged")
		return
	case stateClosed:
		s.mu.Unlock()
		gtNotFound(w, p)
		return
	}
	if !cur.mergeabilityKnown(s.now()) || cur.conflicts {
		s.mu.Unlock()
		writeProviderError(w, p, http.StatusMethodNotAllowed, "Please try again later")
		return
	}
	forced := body.ForceMerge && strings.EqualFold(pr.name, rp.owner)
	if missing := s.missingRequiredLocked(rp, cur); len(missing) > 0 && !forced {
		s.mu.Unlock()
		writeProviderError(w, p, http.StatusMethodNotAllowed, "Not all required status checks successful")
		return
	}
	head := cur.headSHA
	s.mu.Unlock()
	if body.HeadCommitID != "" && !strings.EqualFold(body.HeadCommitID, head) {
		writeProviderError(w, p, http.StatusConflict, "head out of date")
		return
	}
	opts := mergeOptions{author: pr.name, message: body.MergeMessageField, expectedHead: body.HeadCommitID, squash: squash}
	if body.MergeTitleField != "" {
		opts.message = body.MergeTitleField
		if body.MergeMessageField != "" {
			opts.message += "\n\n" + body.MergeMessageField
		}
		opts.messageFinal = true
	}
	_, err := s.landMerge(r.Context(), rp, id, opts)
	switch {
	case errors.Is(err, errHeadMismatch):
		writeProviderError(w, p, http.StatusConflict, "head out of date")
		return
	case errors.Is(err, errMergeConflict):
		writeProviderError(w, p, http.StatusConflict, "Merge conflicts")
		return
	case errors.Is(err, errNotOpen):
		writeProviderError(w, p, http.StatusMethodNotAllowed, "Pull request has already been merged")
		return
	case err != nil:
		writeProviderError(w, p, http.StatusInternalServerError, err.Error())
		return
	}
	writeEmpty(w, http.StatusOK)
}

// ---- labels ----

func (s *Server) gtListLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	s.mu.Lock()
	labels := make([]repoLabel, 0, len(rp.labels))
	for _, l := range rp.labels {
		labels = append(labels, *l)
	}
	s.mu.Unlock()
	out := []any{}
	for _, l := range gtPage(w, r, labels, false) {
		out = append(out, gtLabelJSON(baseURL(r), rp, l))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gtCreateLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeBody(w, r, rp.provider, &body) {
		return
	}
	if body.Name == "" {
		writeProviderError(w, rp.provider, http.StatusUnprocessableEntity, "[Name]: Required")
		return
	}
	if !gtColorRe.MatchString(body.Color) {
		writeProviderError(w, rp.provider, http.StatusUnprocessableEntity, "bad color code")
		return
	}
	color := strings.TrimPrefix(body.Color, "#")
	s.mu.Lock()
	l := &repoLabel{id: s.newIDLocked(), name: body.Name, color: color, description: body.Description}
	rp.labels = append(rp.labels, l)
	lc := *l
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, gtLabelJSON(baseURL(r), rp, lc))
}

func (s *Server) gtWriteIssueLabels(w http.ResponseWriter, r *http.Request, rp *repo, id int64) {
	v, ok := s.view(rp, id)
	if !ok {
		gtNotFound(w, rp.provider)
		return
	}
	out := []any{}
	for _, l := range v.labels {
		out = append(out, gtLabelJSON(baseURL(r), rp, l))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gtIssueLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.gtPR(w, r, rp)
	if !ok {
		return
	}
	s.gtWriteIssueLabels(w, r, rp, id)
}

func (s *Server) gtAddIssueLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.gtPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		Labels []json.RawMessage `json:"labels"`
	}
	if !decodeBody(w, r, rp.provider, &body) {
		return
	}
	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		for _, raw := range body.Labels {
			var l *repoLabel
			var n int64
			var name string
			switch {
			case json.Unmarshal(raw, &n) == nil:
				for _, cand := range rp.labels {
					if cand.id == n {
						l = cand
						break
					}
				}
			case json.Unmarshal(raw, &name) == nil:
				l = findLabelLocked(rp, name)
			}
			if l != nil && !slices.Contains(p.labels, l.name) {
				p.labels = append(p.labels, l.name)
				p.updatedAt = s.now()
			}
		}
	}
	s.mu.Unlock()
	s.gtWriteIssueLabels(w, r, rp, id)
}

func (s *Server) gtDeleteIssueLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.gtPR(w, r, rp)
	if !ok {
		return
	}
	labelParam := r.PathValue("id")
	labelID, err := strconv.ParseInt(labelParam, 10, 64)
	s.mu.Lock()
	var l *repoLabel
	if err == nil {
		for _, cand := range rp.labels {
			if cand.id == labelID {
				l = cand
				break
			}
		}
	}
	if l != nil {
		if p, ok := s.prs[id]; ok {
			if i := slices.Index(p.labels, l.name); i >= 0 {
				p.labels = slices.Delete(p.labels, i, i+1)
				p.updatedAt = s.now()
			}
		}
	}
	s.mu.Unlock()
	if l == nil {
		writeProviderError(w, rp.provider, http.StatusUnprocessableEntity, fmt.Sprintf("label does not exist [id: %s]", labelParam))
		return
	}
	writeEmpty(w, http.StatusNoContent)
}

// ---- statuses (B-GT3) ----

func gtStatusJSON(base string, rp *repo, cs commitStatus) map[string]any {
	return map[string]any{
		"id":          cs.id,
		"status":      cs.state,
		"target_url":  cs.targetURL,
		"description": cs.description,
		"context":     cs.context,
		"url":         base + gtAPI + "/repos/" + rp.fullName() + "/statuses/" + cs.sha,
		"creator":     giteaUserJSON(cs.name),
		"created_at":  timeOrNil(cs.createdAt, layoutGitHub),
		"updated_at":  timeOrNil(cs.updatedAt, layoutGitHub),
	}
}

func (s *Server) gtCreateStatus(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !decodeBody(w, r, rp.provider, &body) {
		return
	}
	if !slices.Contains(gtStatusStates, body.State) {
		writeProviderError(w, rp.provider, http.StatusUnprocessableEntity, "[State]: invalid commit status state")
		return
	}
	shaParam := r.PathValue("sha")
	sha, ok := resolveCommit(r.Context(), rp.dir, shaParam)
	if !ok {
		if rp.provider == Forgejo {
			gtNotFound(w, rp.provider)
			return
		}
		writeProviderError(w, rp.provider, http.StatusInternalServerError,
			fmt.Sprintf("CreateCommitStatus: GetCommit: object does not exist [id: %s, rel_path: ]", shaParam))
		return
	}
	cs := &commitStatus{
		repoID: rp.id, sha: sha, context: body.Context, state: body.State, description: body.Description,
		targetURL: body.TargetURL, name: pr.name,
	}
	s.mu.Lock()
	s.addStatusLocked(cs)
	c := *cs
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, gtStatusJSON(baseURL(r), rp, c))
}

func (s *Server) gtStatusesOf(r *http.Request, rp *repo) ([]commitStatus, string, bool) {
	ref := r.PathValue("sha")
	if ref == "" {
		ref = r.PathValue("ref")
	}
	sha, ok := resolveCommit(r.Context(), rp.dir, ref)
	if !ok {
		return nil, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		list = append(list, *cs)
	}
	return list, sha, true
}

func (s *Server) gtListStatuses(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	list, _, ok := s.gtStatusesOf(r, rp)
	if !ok {
		gtNotFound(w, rp.provider)
		return
	}
	switch r.URL.Query().Get("sort") {
	case "recentupdate", "highestindex":
		slices.Reverse(list)
	}
	out := []any{}
	for _, cs := range gtPage(w, r, list, true) {
		out = append(out, gtStatusJSON(baseURL(r), rp, cs))
	}
	writeJSON(w, http.StatusOK, out)
}

var gtStateRank = map[string]int{"success": 0, "pending": 1, "warning": 2, "failure": 3, "error": 4}

func (s *Server) gtCombinedStatus(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	list, sha, ok := s.gtStatusesOf(r, rp)
	if !ok {
		gtNotFound(w, rp.provider)
		return
	}
	if len(list) == 0 {
		writeEmpty(w, http.StatusOK)
		return
	}
	latest := map[string]commitStatus{}
	var order []string
	for _, cs := range list {
		if _, seen := latest[cs.context]; !seen {
			order = append(order, cs.context)
		}
		latest[cs.context] = cs
	}
	state := "success"
	out := []any{}
	for _, ctx := range order {
		cs := latest[ctx]
		if gtStateRank[cs.state] > gtStateRank[state] {
			state = cs.state
		}
		out = append(out, gtStatusJSON(baseURL(r), rp, cs))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state":       state,
		"sha":         sha,
		"total_count": len(out),
		"statuses":    out,
		"repository":  giteaRepoJSON(baseURL(r), rp),
		"commit_url":  baseURL(r) + gtAPI + "/repos/" + rp.fullName() + "/git/commits/" + sha,
		"url":         baseURL(r) + gtAPI + "/repos/" + rp.fullName() + "/commits/" + sha + "/status",
	})
}
