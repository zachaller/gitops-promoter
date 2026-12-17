package scmserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const gtPrefix = "/api/v1"

var giteaColorRe = regexp.MustCompile(`^#?([0-9a-fA-F]{6}|[0-9a-fA-F]{3})$`)

const giteaNotFound = "The target couldn't be found."

// gitea serves the Gitea and Forgejo APIs for one provider.
type gitea struct {
	s *Server
	p Provider
}

// registerGitea registers the Gitea/Forgejo REST routes (B-GT).
func (s *Server) registerGitea(mux *http.ServeMux, p Provider) {
	g := &gitea{s: s, p: p}
	mux.HandleFunc("GET "+gtPrefix+"/version", func(w http.ResponseWriter, _ *http.Request) {
		version := "1.22.0"
		if p == Forgejo {
			version = "9.0.0+gitea-1.22.0"
		}
		writeJSON(w, http.StatusOK, obj{"version": version})
	})
	s.handle(mux, p, "GET "+gtPrefix+"/user", func(w http.ResponseWriter, _ *http.Request, pr *principal) {
		writeJSON(w, http.StatusOK, giteaUser(pr.name))
	})
	repoBase := gtPrefix + "/repos/{owner}/{repo}"
	s.handle(mux, p, "GET "+repoBase, g.repoHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
		writeJSON(w, http.StatusOK, giteaRepoJSON(rp, requestBase(r)))
	}))
	s.handle(mux, p, "GET "+repoBase+"/pulls", g.repoHandler(g.listPulls))
	s.handle(mux, p, "POST "+repoBase+"/pulls", g.repoHandler(g.createPull))
	s.handle(mux, p, "GET "+repoBase+"/pulls/{index}", g.pullHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
		g.writePull(w, r, http.StatusOK, pr)
	}))
	s.handle(mux, p, "PATCH "+repoBase+"/pulls/{index}", g.pullHandler(g.editPull))
	s.handle(mux, p, "GET "+repoBase+"/pulls/{index}/merge", g.pullHandler(func(w http.ResponseWriter, _ *http.Request, _ *principal, pr *pullRequest) {
		s.mu.Lock()
		merged := pr.state == stateMerged
		s.mu.Unlock()
		if merged {
			writeEmpty(w, http.StatusNoContent)
			return
		}
		writeEmpty(w, http.StatusNotFound)
	}))
	s.handle(mux, p, "POST "+repoBase+"/pulls/{index}/merge", g.pullHandler(g.mergePull))
	s.handle(mux, p, "GET "+repoBase+"/labels", g.repoHandler(g.listLabels))
	s.handle(mux, p, "POST "+repoBase+"/labels", g.repoHandler(g.createLabel))
	s.handle(mux, p, "GET "+repoBase+"/issues/{index}/labels", g.pullHandler(func(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
		s.mu.Lock()
		out := g.prLabelsLocked(pr, requestBase(r))
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, out)
	}))
	s.handle(mux, p, "POST "+repoBase+"/issues/{index}/labels", g.pullHandler(g.addLabels))
	s.handle(mux, p, "PUT "+repoBase+"/issues/{index}/labels", g.pullHandler(g.addLabels))
	s.handle(mux, p, "DELETE "+repoBase+"/issues/{index}/labels/{id}", g.pullHandler(g.removeLabel))
	s.handle(mux, p, "POST "+repoBase+"/statuses/{sha}", g.repoHandler(g.createStatus))
	s.handle(mux, p, "GET "+repoBase+"/statuses/{sha}", g.repoHandler(g.listStatuses("sha")))
	s.handle(mux, p, "GET "+repoBase+"/commits/{ref}/statuses", g.repoHandler(g.listStatuses("ref")))
	s.handle(mux, p, "GET "+repoBase+"/commits/{ref}/status", g.repoHandler(g.combinedStatus))
}

func (g *gitea) repoHandler(h func(http.ResponseWriter, *http.Request, *principal, *repo)) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, pr *principal) {
		rp := g.s.findRepo(g.p, r.PathValue("owner"), "", r.PathValue("repo"))
		if rp == nil {
			writeProviderError(w, g.p, http.StatusNotFound, giteaNotFound)
			return
		}
		h(w, r, pr, rp)
	}
}

func (g *gitea) pullHandler(h func(http.ResponseWriter, *http.Request, *principal, *pullRequest)) authedHandler {
	return g.repoHandler(func(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
		n, ok := pathInt(r, "index")
		var pr *pullRequest
		if ok {
			g.s.mu.Lock()
			pr = g.s.prByNumberLocked(rp, n)
			g.s.mu.Unlock()
		}
		if pr == nil {
			writeProviderError(w, g.p, http.StatusNotFound, giteaNotFound)
			return
		}
		h(w, r, p, pr)
	})
}

// ---- JSON ----

func giteaUser(name string) obj {
	return obj{
		"id": stableUserID("user:" + name), "login": name, "username": name, "full_name": name,
		"email": name + "@noreply.example.com",
	}
}

// giteaRepoJSON renders a Gitea/Forgejo repository.
func giteaRepoJSON(r *repo, base string) obj {
	full := r.fullName()
	return obj{
		"id":             r.id,
		"owner":          giteaUser(r.owner),
		"name":           r.name,
		"full_name":      full,
		"private":        false,
		"html_url":       base + "/" + full,
		"clone_url":      base + "/" + full + ".git",
		"url":            base + gtPrefix + "/repos/" + full,
		"default_branch": r.defaultBranch,
		"created_at":     fmtTime(r.provider, r.createdAt),
	}
}

func giteaLabelJSON(l *repoLabel, rp *repo, base string) obj {
	return obj{
		"id":          l.id,
		"name":        l.name,
		"color":       strings.TrimPrefix(l.color, "#"),
		"description": l.description,
		"exclusive":   false,
		"url":         base + gtPrefix + "/repos/" + rp.fullName() + "/labels/" + strconv.FormatInt(l.id, 10),
	}
}

func (g *gitea) prLabelsLocked(pr *pullRequest, base string) []obj {
	out := make([]obj, 0, len(pr.labels))
	for _, name := range pr.labels {
		if l := pr.repo.labelByName(name); l != nil {
			out = append(out, giteaLabelJSON(l, pr.repo, base))
		} else {
			out = append(out, obj{"id": 0, "name": name, "color": "ededed", "description": ""})
		}
	}
	return out
}

// giteaPullLocked renders a Gitea/Forgejo pull request (B-GT4). Callers hold s.mu.
func (s *Server) giteaPullLocked(pr *pullRequest, base string) obj {
	r := pr.repo
	p := r.provider
	full := r.fullName()
	state := "open"
	if pr.state != stateOpen {
		state = "closed"
	}
	var mergeSHA any
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
	}
	repoJSON := giteaRepoJSON(r, base)
	g := &gitea{s: s, p: p}
	return obj{
		"id":               pr.id,
		"number":           pr.number,
		"title":            pr.title,
		"body":             pr.body,
		"state":            state,
		"user":             giteaUser(pr.author),
		"labels":           g.prLabelsLocked(pr, base),
		"merged":           pr.state == stateMerged,
		"merged_at":        fmtTimePtr(p, pr.mergedAt),
		"closed_at":        fmtTimePtr(p, pr.closedAt),
		"created_at":       fmtTime(p, pr.createdAt),
		"updated_at":       fmtTime(p, pr.updatedAt),
		"mergeable":        pr.state == stateOpen && pr.mergeabilityKnown(s.now()) && !pr.conflicts,
		"merge_commit_sha": mergeSHA,
		"html_url":         base + "/" + full + "/pulls/" + strconv.Itoa(pr.number),
		"url":              base + gtPrefix + "/repos/" + full + "/pulls/" + strconv.Itoa(pr.number),
		"draft":            false,
		"is_locked":        false,
		"merge_base":       pr.baseSHA,
		"head": obj{
			"label": pr.source, "ref": "refs/pull/" + strconv.Itoa(pr.number) + "/head", "sha": pr.headSHA,
			"repo_id": r.id, "repo": repoJSON,
		},
		"base": obj{
			"label": pr.target, "ref": pr.target, "sha": pr.baseSHA, "repo_id": r.id, "repo": repoJSON,
		},
	}
}

func (g *gitea) writePull(w http.ResponseWriter, r *http.Request, status int, pr *pullRequest) {
	g.s.mu.Lock()
	out := g.s.giteaPullLocked(pr, requestBase(r))
	g.s.mu.Unlock()
	writeJSON(w, status, out)
}

// ---- pulls ----

func (g *gitea) listPulls(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	s := g.s
	state := r.URL.Query().Get("state")
	pg := parsePage(r, "limit", 30, 50)
	base := requestBase(r)
	s.mu.Lock()
	var matched []*pullRequest
	for _, pr := range reverse(s.listablePRsLocked(rp)) {
		switch state {
		case "open":
			if pr.state != stateOpen {
				continue
			}
		case "closed":
			if pr.state == stateOpen {
				continue
			}
		}
		matched = append(matched, pr)
	}
	out := make([]obj, 0, len(matched))
	for _, pr := range pageSlice(matched, pg) {
		out = append(out, s.giteaPullLocked(pr, base))
	}
	s.mu.Unlock()
	w.Header().Set("X-Total-Count", strconv.Itoa(len(matched)))
	setLinkHeader(w, r, pg, len(matched))
	writeJSON(w, http.StatusOK, out)
}

func (g *gitea) createPull(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	s := g.s
	var body struct {
		Title  string  `json:"title"`
		Head   string  `json:"head"`
		Base   string  `json:"base"`
		Body   string  `json:"body"`
		Labels []int64 `json:"labels"`
	}
	if !decodeProviderBody(w, r, g.p, &body) {
		return
	}
	head := body.Head
	if _, branch, found := strings.Cut(head, ":"); found {
		head = branch
	}
	if body.Title == "" {
		writeProviderError(w, g.p, http.StatusUnprocessableEntity, "[Title]: Required")
		return
	}
	if head == "" || body.Base == "" || s.branchSHA(rp.dir, head) == "" || s.branchSHA(rp.dir, body.Base) == "" {
		writeProviderError(w, g.p, http.StatusNotFound, giteaNotFound)
		return
	}
	if head == body.Base {
		writeProviderError(w, g.p, http.StatusUnprocessableEntity, "Invalid PullRequest: There are no changes between the head and the base")
		return
	}
	s.mu.Lock()
	var labels []string
	for _, id := range body.Labels {
		if l := rp.labelByID(id); l != nil && !containsString(labels, l.name) {
			labels = append(labels, l.name)
		}
	}
	s.mu.Unlock()
	pr, err := s.createPR(rp, p.name, body.Title, body.Body, head, body.Base, labels)
	if err != nil {
		var dup *duplicatePRError
		if errors.As(err, &dup) {
			s.mu.Lock()
			n := dup.existing.number
			s.mu.Unlock()
			writeProviderError(w, g.p, http.StatusConflict,
				"pull request already exists for these targets [id: "+strconv.Itoa(n)+", issue_id: "+strconv.Itoa(n)+
					", head_repo_id: "+strconv.FormatInt(rp.id, 10)+", base_repo_id: "+strconv.FormatInt(rp.id, 10)+
					", head_branch: "+head+", base_branch: "+body.Base+"]")
			return
		}
		writeProviderError(w, g.p, http.StatusInternalServerError, err.Error())
		return
	}
	g.writePull(w, r, http.StatusCreated, pr)
}

func (g *gitea) editPull(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	s := g.s
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if !decodeProviderBody(w, r, g.p, &body) {
		return
	}
	if body.Base != nil && *body.Base != "" && s.branchSHA(pr.repo.dir, *body.Base) == "" {
		writeProviderError(w, g.p, http.StatusNotFound, giteaNotFound)
		return
	}
	s.mu.Lock()
	state := pr.state
	if body.State != nil && (*body.State == "open" || *body.State == "closed") && state == stateMerged {
		s.mu.Unlock()
		writeProviderError(w, g.p, http.StatusPreconditionFailed, "cannot change state of this pull request, it was already merged")
		return
	}
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
	}
	if body.Body != nil {
		pr.body = *body.Body
	}
	pr.updatedAt = s.now()
	s.mu.Unlock()
	if body.Base != nil && *body.Base != "" && state == stateOpen {
		s.retarget(pr, *body.Base)
	}
	if body.State != nil {
		switch {
		case *body.State == "closed" && state == stateOpen:
			_ = s.closePR(pr, p.name)
		case *body.State == "open" && state == stateClosed:
			if err := s.reopenPR(pr, p.name); err != nil {
				writeProviderError(w, g.p, http.StatusConflict, err.Error())
				return
			}
		}
	}
	g.writePull(w, r, http.StatusCreated, pr)
}

func (g *gitea) mergePull(w http.ResponseWriter, r *http.Request, p *principal, pr *pullRequest) {
	s := g.s
	var body struct {
		Do                string `json:"Do"`
		MergeTitleField   string `json:"MergeTitleField"`
		MergeMessageField string `json:"MergeMessageField"`
		HeadCommitID      string `json:"head_commit_id"`
		ForceMerge        bool   `json:"force_merge"`
	}
	if !decodeProviderBody(w, r, g.p, &body) {
		return
	}
	squash := false
	switch strings.ToLower(body.Do) {
	case "merge", "":
	case "squash":
		squash = true
	case "rebase", "rebase-merge", "fast-forward-only", "manually-merged":
		writeProviderError(w, g.p, http.StatusMethodNotAllowed, "The merge style "+body.Do+" is not allowed on this repository")
		return
	default:
		writeProviderError(w, g.p, http.StatusUnprocessableEntity, "[Do]: Invalid merge style")
		return
	}
	s.mu.Lock()
	state := pr.state
	known := pr.mergeabilityKnown(s.now())
	conflicts := pr.conflicts
	missing, _ := s.requiredReportLocked(pr)
	mergeMsg, squashMsg := defaultMergeMessages(pr, body.MergeMessageField)
	head := pr.headSHA
	owner := pr.repo.owner
	s.mu.Unlock()
	switch state {
	case stateMerged:
		writeProviderError(w, g.p, http.StatusMethodNotAllowed, "Pull request has already been merged")
		return
	case stateClosed:
		writeProviderError(w, g.p, http.StatusNotFound, giteaNotFound)
		return
	}
	if !known || conflicts {
		writeProviderError(w, g.p, http.StatusMethodNotAllowed, "Please try again later")
		return
	}
	if len(missing) > 0 && !(body.ForceMerge && strings.EqualFold(p.name, owner)) {
		writeProviderError(w, g.p, http.StatusMethodNotAllowed, "Not all required status checks successful")
		return
	}
	if body.HeadCommitID != "" && !strings.EqualFold(body.HeadCommitID, head) {
		writeProviderError(w, g.p, http.StatusConflict, "head out of date")
		return
	}
	if body.MergeTitleField != "" {
		msg := body.MergeTitleField
		if body.MergeMessageField != "" {
			msg += "\n\n" + body.MergeMessageField
		}
		mergeMsg, squashMsg = msg, msg
	}
	err := s.landMerge(pr, mergeOptions{author: p.name, mergeMsg: mergeMsg, squashMsg: squashMsg, expectedHead: body.HeadCommitID, squash: squash})
	if err != nil {
		var hm *headMismatchError
		switch {
		case errors.As(err, &hm):
			writeProviderError(w, g.p, http.StatusConflict, "head out of date")
		case errors.Is(err, errMergeConflict):
			writeProviderError(w, g.p, http.StatusConflict, "Merge conflicts")
		case errors.Is(err, errNotOpen):
			writeProviderError(w, g.p, http.StatusMethodNotAllowed, "Pull request has already been merged")
		default:
			writeProviderError(w, g.p, http.StatusMethodNotAllowed, err.Error())
		}
		return
	}
	writeEmpty(w, http.StatusOK)
}

// ---- labels ----

func (g *gitea) listLabels(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	s := g.s
	pg := parsePage(r, "limit", 30, 50)
	base := requestBase(r)
	s.mu.Lock()
	labels := append([]*repoLabel{}, rp.labels...)
	out := make([]obj, 0, len(labels))
	for _, l := range pageSlice(labels, pg) {
		out = append(out, giteaLabelJSON(l, rp, base))
	}
	s.mu.Unlock()
	w.Header().Set("X-Total-Count", strconv.Itoa(len(labels)))
	writeJSON(w, http.StatusOK, out)
}

func (g *gitea) createLabel(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	s := g.s
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeProviderBody(w, r, g.p, &body) {
		return
	}
	if body.Name == "" {
		writeProviderError(w, g.p, http.StatusUnprocessableEntity, "[Name]: Required")
		return
	}
	if !giteaColorRe.MatchString(body.Color) {
		writeProviderError(w, g.p, http.StatusUnprocessableEntity, "bad color code")
		return
	}
	s.mu.Lock()
	l := &repoLabel{
		createdAt: s.now(), name: body.Name, color: strings.ToLower(strings.TrimPrefix(body.Color, "#")),
		description: body.Description, id: s.newID(),
	}
	rp.labels = append(rp.labels, l)
	out := giteaLabelJSON(l, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (g *gitea) addLabels(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	s := g.s
	var body struct {
		Labels []json.RawMessage `json:"labels"`
	}
	if !decodeProviderBody(w, r, g.p, &body) {
		return
	}
	s.mu.Lock()
	if r.Method == http.MethodPut {
		pr.labels = []string{}
	}
	for _, raw := range body.Labels {
		var l *repoLabel
		var id int64
		var name string
		if err := json.Unmarshal(raw, &id); err == nil {
			l = pr.repo.labelByID(id)
		} else if err := json.Unmarshal(raw, &name); err == nil {
			if n, err := strconv.ParseInt(name, 10, 64); err == nil {
				l = pr.repo.labelByID(n)
			}
			if l == nil {
				l = pr.repo.labelByName(name)
			}
		}
		if l != nil && !containsString(pr.labels, l.name) {
			pr.labels = append(pr.labels, l.name)
		}
	}
	pr.updatedAt = s.now()
	out := g.prLabelsLocked(pr, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (g *gitea) removeLabel(w http.ResponseWriter, r *http.Request, _ *principal, pr *pullRequest) {
	s := g.s
	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	s.mu.Lock()
	var l *repoLabel
	if err == nil {
		l = pr.repo.labelByID(id)
	}
	if l == nil {
		s.mu.Unlock()
		writeProviderError(w, g.p, http.StatusUnprocessableEntity, "label does not exist [id: "+idStr+"]")
		return
	}
	kept := []string{}
	for _, name := range pr.labels {
		if name != l.name {
			kept = append(kept, name)
		}
	}
	pr.labels = kept
	pr.updatedAt = s.now()
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

// ---- statuses (B-GT3) ----

func giteaStatusJSON(cs *commitStatus, rp *repo, base string) obj {
	return obj{
		"id":          cs.id,
		"status":      cs.state,
		"target_url":  cs.targetURL,
		"description": cs.description,
		"context":     cs.context,
		"url":         base + gtPrefix + "/repos/" + rp.fullName() + "/statuses/" + cs.sha,
		"creator":     giteaUser(cs.author),
		"created_at":  fmtTime(rp.provider, cs.createdAt),
		"updated_at":  fmtTime(rp.provider, cs.updatedAt),
	}
}

func (g *gitea) createStatus(w http.ResponseWriter, r *http.Request, p *principal, rp *repo) {
	s := g.s
	var body struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !decodeProviderBody(w, r, g.p, &body) {
		return
	}
	switch body.State {
	case "pending", "success", "error", "failure", "warning":
	default:
		writeProviderError(w, g.p, http.StatusUnprocessableEntity, "[State]: Invalid commit status state")
		return
	}
	shaParam := r.PathValue("sha")
	sha := s.resolveCommit(rp.dir, shaParam)
	if sha == "" {
		if g.p == Forgejo {
			writeProviderError(w, g.p, http.StatusNotFound, giteaNotFound)
		} else {
			writeProviderError(w, g.p, http.StatusInternalServerError,
				"CreateCommitStatus: GetCommit: object does not exist [id: "+shaParam+", rel_path: ]")
		}
		return
	}
	cs := &commitStatus{
		repoID: rp.id, sha: sha, context: body.Context, state: body.State, description: body.Description,
		targetURL: body.TargetURL, author: p.name,
	}
	s.mu.Lock()
	s.addStatusLocked(cs)
	out := giteaStatusJSON(cs, rp, requestBase(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (g *gitea) resolveRef(rp *repo, ref string) string {
	if sha := g.s.resolveCommit(rp.dir, ref); sha != "" {
		return sha
	}
	return g.s.branchSHA(rp.dir, ref)
}

func (g *gitea) listStatuses(param string) func(http.ResponseWriter, *http.Request, *principal, *repo) {
	return func(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
		s := g.s
		sha := g.resolveRef(rp, r.PathValue(param))
		pg := parsePage(r, "limit", 30, 50)
		base := requestBase(r)
		s.mu.Lock()
		var list []*commitStatus
		if sha != "" {
			list = s.statusesLocked(rp.id, sha)
		}
		switch r.URL.Query().Get("sort") {
		case "recentupdate", "highestindex":
			list = reverse(list)
		}
		out := make([]obj, 0, len(list))
		for _, cs := range pageSlice(list, pg) {
			out = append(out, giteaStatusJSON(cs, rp, base))
		}
		s.mu.Unlock()
		w.Header().Set("X-Total-Count", strconv.Itoa(len(list)))
		setLinkHeader(w, r, pg, len(list))
		writeJSON(w, http.StatusOK, out)
	}
}

// giteaStateRank orders Gitea states from best to worst.
var giteaStateRank = map[string]int{"success": 0, "warning": 1, "pending": 2, "failure": 3, "error": 4}

func (g *gitea) combinedStatus(w http.ResponseWriter, r *http.Request, _ *principal, rp *repo) {
	s := g.s
	sha := g.resolveRef(rp, r.PathValue("ref"))
	if sha == "" {
		writeProviderError(w, g.p, http.StatusNotFound, giteaNotFound)
		return
	}
	base := requestBase(r)
	s.mu.Lock()
	latest := map[string]*commitStatus{}
	var order []string
	for _, cs := range s.statusesLocked(rp.id, sha) {
		if _, ok := latest[cs.context]; !ok {
			order = append(order, cs.context)
		}
		latest[cs.context] = cs
	}
	if len(order) == 0 {
		s.mu.Unlock()
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	worst := "success"
	statuses := make([]obj, 0, len(order))
	for _, ctx := range order {
		cs := latest[ctx]
		statuses = append(statuses, giteaStatusJSON(cs, rp, base))
		if giteaStateRank[cs.state] > giteaStateRank[worst] {
			worst = cs.state
		}
	}
	out := obj{
		"state":       worst,
		"sha":         sha,
		"total_count": len(statuses),
		"statuses":    statuses,
		"repository":  giteaRepoJSON(rp, base),
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}
