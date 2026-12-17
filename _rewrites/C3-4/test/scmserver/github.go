package scmserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const ghAPI = "/api/v3"

// ghRepoHandler is a GitHub REST handler for one repository.
type ghRepoHandler func(w http.ResponseWriter, r *http.Request, pr principal, rp *repo)

func (s *Server) registerGitHub(mux *http.ServeMux) {
	// App (JWT) routes.
	mux.HandleFunc("GET "+ghAPI+"/app", s.ghApp(s.ghGetApp))
	mux.HandleFunc("GET "+ghAPI+"/app/installations", s.ghApp(s.ghListInstallations))
	mux.HandleFunc("POST "+ghAPI+"/app/installations/{id}/access_tokens", s.ghApp(s.ghAccessToken))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/installation", s.ghApp(s.ghFindInstallation("o")))
	mux.HandleFunc("GET "+ghAPI+"/orgs/{o}/installation", s.ghApp(s.ghFindInstallation("o")))
	mux.HandleFunc("GET "+ghAPI+"/users/{o}/installation", s.ghApp(s.ghFindInstallation("o")))

	// Token routes.
	mux.HandleFunc("GET "+ghAPI+"/user", s.rest(GitHub, func(w http.ResponseWriter, r *http.Request, pr principal) {
		writeJSON(w, http.StatusOK, ghUserJSON(pr.name))
	}))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}", s.ghRepo(s.ghGetRepo))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/pulls", s.ghRepo(s.ghListPulls))
	mux.HandleFunc("POST "+ghAPI+"/repos/{o}/{r}/pulls", s.ghRepo(s.ghCreatePull))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/pulls/{n}", s.ghRepo(s.ghGetPull))
	mux.HandleFunc("PATCH "+ghAPI+"/repos/{o}/{r}/pulls/{n}", s.ghRepo(s.ghUpdatePull))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/pulls/{n}/merge", s.ghRepo(s.ghIsMerged))
	mux.HandleFunc("PUT "+ghAPI+"/repos/{o}/{r}/pulls/{n}/merge", s.ghRepo(s.ghMerge))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/labels", s.ghRepo(s.ghListLabels))
	mux.HandleFunc("POST "+ghAPI+"/repos/{o}/{r}/labels", s.ghRepo(s.ghCreateLabel))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/issues/{n}/labels", s.ghRepo(s.ghIssueLabels))
	mux.HandleFunc("POST "+ghAPI+"/repos/{o}/{r}/issues/{n}/labels", s.ghRepo(s.ghAddIssueLabels))
	mux.HandleFunc("DELETE "+ghAPI+"/repos/{o}/{r}/issues/{n}/labels/{name}", s.ghRepo(s.ghRemoveIssueLabel))
	mux.HandleFunc("POST "+ghAPI+"/repos/{o}/{r}/check-runs", s.ghRepo(s.ghCreateCheckRun))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/check-runs/{id}", s.ghRepo(s.ghGetCheckRun))
	mux.HandleFunc("PATCH "+ghAPI+"/repos/{o}/{r}/check-runs/{id}", s.ghRepo(s.ghUpdateCheckRun))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/commits/{ref}/check-runs", s.ghRepo(s.ghListCheckRuns))
	mux.HandleFunc("POST "+ghAPI+"/repos/{o}/{r}/statuses/{sha}", s.ghRepo(s.ghCreateStatus))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/commits/{ref}/status", s.ghRepo(s.ghCombinedStatus))
	mux.HandleFunc("GET "+ghAPI+"/repos/{o}/{r}/commits/{ref}/statuses", s.ghRepo(s.ghListStatuses))
}

// ---- helpers ----

func ghNotFound(w http.ResponseWriter) {
	writeProviderError(w, GitHub, http.StatusNotFound, "Not Found")
}

// ghValidation writes a 422 "Validation Failed" with one error entry.
func ghValidation(w http.ResponseWriter, resource, field, code, msg string) {
	e := map[string]any{"resource": resource, "code": code}
	if field != "" {
		e["field"] = field
	}
	if msg != "" {
		e["message"] = msg
	}
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"message":           "Validation Failed",
		"errors":            []any{e},
		"documentation_url": "https://docs.github.com/enterprise-server@3.14/rest",
		"status":            "422",
	})
}

// ghRepo wraps a repository route: authentication, rate limit, repository lookup and installation scoping (B-GH3).
func (s *Server) ghRepo(h ghRepoHandler) http.HandlerFunc {
	return s.rest(GitHub, func(w http.ResponseWriter, r *http.Request, pr principal) {
		owner, name := r.PathValue("o"), r.PathValue("r")
		rp := s.findRepo(GitHub, owner, "", name)
		if rp == nil {
			ghNotFound(w)
			return
		}
		if account, isInst := s.installationAccount(pr); isInst && !strings.EqualFold(account, rp.owner) {
			ghNotFound(w)
			return
		}
		h(w, r, pr, rp)
	})
}

// ghApp wraps a GitHub App (JWT) route (B-GH2).
func (s *Server) ghApp(h func(w http.ResponseWriter, r *http.Request, app *githubApp)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		app, err := s.appFromJWT(r)
		if err != nil {
			writeProviderError(w, GitHub, http.StatusUnauthorized, err.Error())
			return
		}
		setPrincipal(r, "app:"+strconv.FormatInt(app.id, 10))
		if !s.applyRateLimit(GitHub, w, principal{name: "promoter-app", key: "app:" + strconv.FormatInt(app.id, 10)}) {
			return
		}
		h(w, r, app)
	}
}

func (s *Server) ghPR(w http.ResponseWriter, r *http.Request, rp *repo) (int64, bool) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		ghNotFound(w)
		return 0, false
	}
	id, ok := s.prIDByNumber(rp, n)
	if !ok {
		ghNotFound(w)
		return 0, false
	}
	return id, true
}

func ghUserJSON(login string) map[string]any {
	typ := "User"
	if strings.HasSuffix(login, "[bot]") {
		typ = "Bot"
	}
	return map[string]any{"login": login, "id": stableUserID(login), "type": typ, "site_admin": false}
}

func ghAPIBase(base string) string { return base + ghAPI }

func githubRepoJSON(base string, rp *repo) map[string]any {
	return map[string]any{
		"id":             rp.id,
		"node_id":        "R_" + strconv.FormatInt(rp.id, 10),
		"name":           rp.name,
		"full_name":      rp.fullName(),
		"owner":          map[string]any{"login": rp.owner, "id": stableUserID(rp.owner), "type": "Organization"},
		"private":        false,
		"default_branch": rp.defaultBranch,
		"html_url":       base + "/" + rp.fullName(),
		"clone_url":      cloneURL(base, rp),
		"url":            ghAPIBase(base) + "/repos/" + rp.fullName(),
		"created_at":     timeOrNil(rp.createdAt, layoutGitHub),
	}
}

func ghLabelJSON(base string, rp *repo, l repoLabel) map[string]any {
	return map[string]any{
		"id":          l.id,
		"node_id":     "LA_" + strconv.FormatInt(l.id, 10),
		"url":         ghAPIBase(base) + "/repos/" + rp.fullName() + "/labels/" + url.PathEscape(l.name),
		"name":        l.name,
		"color":       l.color,
		"description": l.description,
		"default":     false,
	}
}

// githubPullJSON renders a pull request (B-GH7).
func githubPullJSON(base string, v prView) map[string]any {
	pr, rp := v.pr, v.rp
	state := "closed"
	if pr.isOpen() {
		state = "open"
	}
	var mergeable any
	mergeableState := "unknown"
	if pr.isOpen() && v.known {
		mergeable = !pr.conflicts
		switch {
		case pr.conflicts:
			mergeableState = "dirty"
		case len(v.missing) > 0:
			mergeableState = "blocked"
		default:
			mergeableState = "clean"
		}
	}
	mergeSHA := pr.previewMergeSHA
	if pr.state == stateMerged {
		mergeSHA = pr.mergeCommitSHA
	}
	labels := []any{}
	for _, l := range v.labels {
		labels = append(labels, ghLabelJSON(base, rp, l))
	}
	ref := func(branch, sha string) map[string]any {
		return map[string]any{
			"label": rp.owner + ":" + branch,
			"ref":   branch,
			"sha":   sha,
			"user":  map[string]any{"login": rp.owner},
			"repo":  githubRepoJSON(base, rp),
		}
	}
	apiURL := ghAPIBase(base) + "/repos/" + rp.fullName() + "/pulls/" + strconv.Itoa(pr.number)
	return map[string]any{
		"url":              apiURL,
		"id":               pr.id,
		"node_id":          "PR_" + strconv.FormatInt(pr.id, 10),
		"number":           pr.number,
		"state":            state,
		"locked":           false,
		"title":            pr.title,
		"body":             pr.body,
		"user":             ghUserJSON(pr.author),
		"labels":           labels,
		"created_at":       timeOrNil(pr.createdAt, layoutGitHub),
		"updated_at":       timeOrNil(pr.updatedAt, layoutGitHub),
		"closed_at":        timePtrOrNil(pr.closedAt, layoutGitHub),
		"merged_at":        timePtrOrNil(pr.mergedAt, layoutGitHub),
		"merge_commit_sha": nilIfEmpty(mergeSHA),
		"head":             ref(pr.source, pr.headSHA),
		"base":             ref(pr.target, pr.baseSHA),
		"html_url":         base + "/" + rp.fullName() + "/pull/" + strconv.Itoa(pr.number),
		"diff_url":         base + "/" + rp.fullName() + "/pull/" + strconv.Itoa(pr.number) + ".diff",
		"issue_url":        ghAPIBase(base) + "/repos/" + rp.fullName() + "/issues/" + strconv.Itoa(pr.number),
		"merged":           pr.state == stateMerged,
		"mergeable":        mergeable,
		"mergeable_state":  mergeableState,
		"rebaseable":       mergeable,
		"draft":            false,
		"comments":         0,
		"commits":          1,
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Server) ghWritePull(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	v, ok := s.view(rp, id)
	if !ok {
		ghNotFound(w)
		return
	}
	writeJSON(w, status, githubPullJSON(baseURL(r), v))
}

// ---- app routes ----

func ghInstallationJSON(base string, app *githubApp, inst GitHubInstallation) map[string]any {
	return map[string]any{
		"id":                   inst.ID,
		"account":              map[string]any{"login": inst.Account, "id": stableUserID(inst.Account), "type": "Organization"},
		"app_id":               app.id,
		"app_slug":             "promoter-app",
		"target_type":          "Organization",
		"repository_selection": "all",
		"access_tokens_url":    ghAPIBase(base) + "/app/installations/" + strconv.FormatInt(inst.ID, 10) + "/access_tokens",
		"html_url":             base + "/organizations/" + inst.Account + "/settings/installations/" + strconv.FormatInt(inst.ID, 10),
		"permissions":          ghPermissions(),
		"events":               []string{},
	}
}

func ghPermissions() map[string]string {
	return map[string]string{
		"contents": "write", "pull_requests": "write", "checks": "write", "statuses": "write", "metadata": "read",
		"issues": "write",
	}
}

func (s *Server) appInstallations(app *githubApp) []GitHubInstallation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(app.installations)
}

func (s *Server) ghGetApp(w http.ResponseWriter, r *http.Request, app *githubApp) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id":          app.id,
		"slug":        "promoter-app",
		"client_id":   app.clientID,
		"name":        "promoter-app",
		"owner":       map[string]any{"login": "scmserver", "type": "Organization"},
		"html_url":    baseURL(r) + "/apps/promoter-app",
		"permissions": ghPermissions(),
		"events":      []string{},
	})
}

func (s *Server) ghListInstallations(w http.ResponseWriter, r *http.Request, app *githubApp) {
	insts := s.appInstallations(app)
	p := newPager(r, "per_page", 30, 100, len(insts))
	out := []any{}
	for _, inst := range pageOf(p, insts) {
		out = append(out, ghInstallationJSON(baseURL(r), app, inst))
	}
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghAccessToken(w http.ResponseWriter, r *http.Request, app *githubApp) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		ghNotFound(w)
		return
	}
	for _, inst := range s.appInstallations(app) {
		if inst.ID == id {
			token, expires := s.issueInstallationToken(app, inst)
			writeJSON(w, http.StatusCreated, map[string]any{
				"token":                token,
				"expires_at":           expires.UTC().Format(layoutGitHub),
				"permissions":          ghPermissions(),
				"repository_selection": "all",
			})
			return
		}
	}
	ghNotFound(w)
}

func (s *Server) ghFindInstallation(param string) func(w http.ResponseWriter, r *http.Request, app *githubApp) {
	return func(w http.ResponseWriter, r *http.Request, app *githubApp) {
		owner := r.PathValue(param)
		for _, inst := range s.appInstallations(app) {
			if strings.EqualFold(inst.Account, owner) {
				writeJSON(w, http.StatusOK, ghInstallationJSON(baseURL(r), app, inst))
				return
			}
		}
		ghNotFound(w)
	}
}

// ---- repositories and pulls ----

func (s *Server) ghGetRepo(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	writeJSON(w, http.StatusOK, githubRepoJSON(baseURL(r), rp))
}

func (s *Server) ghListPulls(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	headOwner, headBranch := "", q.Get("head")
	if o, b, ok := strings.Cut(headBranch, ":"); ok {
		headOwner, headBranch = o, b
	}
	baseBranch := q.Get("base")
	base := baseURL(r)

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
		default:
		}
		if headOwner != "" && !strings.EqualFold(headOwner, rp.owner) {
			continue
		}
		if headBranch != "" && pr.source != headBranch {
			continue
		}
		if baseBranch != "" && pr.target != baseBranch {
			continue
		}
		views = append(views, s.viewLocked(rp, pr))
	}
	s.mu.Unlock()

	p := newPager(r, "per_page", 30, 100, len(views))
	out := []any{}
	for _, v := range pageOf(p, views) {
		out = append(out, githubPullJSON(base, v))
	}
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCreatePull(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var body struct {
		Title *string `json:"title"`
		Head  string  `json:"head"`
		Base  string  `json:"base"`
		Body  *string `json:"body"`
	}
	if !decodeBody(w, r, GitHub, &body) {
		return
	}
	switch {
	case body.Title == nil || *body.Title == "":
		ghValidation(w, "PullRequest", "title", "missing_field", "")
		return
	case body.Head == "":
		ghValidation(w, "PullRequest", "head", "missing_field", "")
		return
	case body.Base == "":
		ghValidation(w, "PullRequest", "base", "missing_field", "")
		return
	}
	head := body.Head
	if o, b, ok := strings.Cut(head, ":"); ok {
		if !strings.EqualFold(o, rp.owner) {
			ghValidation(w, "PullRequest", "head", "invalid", "")
			return
		}
		head = b
	}
	ctx := r.Context()
	headSHA, ok := branchSHA(ctx, rp.dir, head)
	if !ok {
		ghValidation(w, "PullRequest", "head", "invalid", "")
		return
	}
	baseSHA, ok := branchSHA(ctx, rp.dir, body.Base)
	if !ok {
		ghValidation(w, "PullRequest", "base", "invalid", "")
		return
	}
	if isAncestor(ctx, rp.dir, headSHA, baseSHA) {
		ghValidation(w, "PullRequest", "", "custom", fmt.Sprintf("No commits between %s and %s", body.Base, head))
		return
	}
	s.mu.Lock()
	existing := s.openPRForLocked(rp, head, body.Base)
	s.mu.Unlock()
	if existing != nil {
		ghValidation(w, "PullRequest", "", "custom", fmt.Sprintf("A pull request already exists for %s:%s.", rp.owner, head))
		return
	}
	text := ""
	if body.Body != nil {
		text = *body.Body
	}
	id := s.createPR(ctx, rp, createPROptions{title: *body.Title, body: text, source: head, target: body.Base, author: pr.name})
	v, _ := s.view(rp, id)
	w.Header().Set("Location", ghAPIBase(baseURL(r))+"/repos/"+rp.fullName()+"/pulls/"+strconv.Itoa(v.pr.number))
	writeJSON(w, http.StatusCreated, githubPullJSON(baseURL(r), v))
}

func (s *Server) ghGetPull(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.ghPR(w, r, rp)
	if !ok {
		return
	}
	s.ghWritePull(w, r, rp, id, http.StatusOK)
}

func (s *Server) ghUpdatePull(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.ghPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Base  *string `json:"base"`
		State *string `json:"state"`
	}
	if !decodeBody(w, r, GitHub, &body) {
		return
	}
	ctx := r.Context()
	snap := s.prSnapshot(id)
	if snap == nil {
		ghNotFound(w)
		return
	}
	if body.State != nil {
		switch *body.State {
		case "open", "closed":
		default:
			ghValidation(w, "PullRequest", "state", "invalid", "")
			return
		}
		if *body.State == "open" && snap.state == stateMerged {
			writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "state cannot be changed. The pull request has been merged.")
			return
		}
	}
	if body.Base != nil && *body.Base != "" && *body.Base != snap.target {
		if _, ok := branchSHA(ctx, rp.dir, *body.Base); !ok {
			ghValidation(w, "PullRequest", "base", "invalid", "")
			return
		}
	}
	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		changed := false
		if body.Title != nil && *body.Title != p.title {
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
	if body.Base != nil && *body.Base != "" && *body.Base != snap.target && snap.isOpen() {
		s.retargetPR(ctx, rp, id, *body.Base)
	}
	if body.State != nil {
		switch {
		case *body.State == "closed" && snap.isOpen():
			_ = s.closePR(ctx, rp, id)
		case *body.State == "open" && snap.state == stateClosed:
			_ = s.reopenPR(ctx, rp, id)
			if body.Base != nil && *body.Base != "" && *body.Base != snap.target {
				s.retargetPR(ctx, rp, id, *body.Base)
			}
		}
	}
	s.ghWritePull(w, r, rp, id, http.StatusOK)
}

func (s *Server) ghIsMerged(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.ghPR(w, r, rp)
	if !ok {
		return
	}
	if snap := s.prSnapshot(id); snap != nil && snap.state == stateMerged {
		writeEmpty(w, http.StatusNoContent)
		return
	}
	ghNotFound(w)
}

// requiredMessageGitHub renders the 405 message of missing required statuses.
func requiredMessageGitHub(missing, required []string) string {
	if len(missing) == 1 {
		return fmt.Sprintf("Required status check %q is expected.", missing[0])
	}
	return fmt.Sprintf("%d of %d required status checks are expected.", len(missing), len(required))
}

// ghMerge implements B-GH5.
func (s *Server) ghMerge(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	id, ok := s.ghPR(w, r, rp)
	if !ok {
		return
	}
	var body struct {
		CommitTitle   string `json:"commit_title"`
		CommitMessage string `json:"commit_message"`
		SHA           string `json:"sha"`
		MergeMethod   string `json:"merge_method"`
	}
	if !decodeBody(w, r, GitHub, &body) {
		return
	}
	squash := false
	switch body.MergeMethod {
	case "", "merge":
	case "squash":
		squash = true
	case "rebase":
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Rebase merges are not allowed on this repository.")
		return
	default:
		ghValidation(w, "PullRequest", "merge_method", "invalid", "")
		return
	}
	s.mu.Lock()
	p, ok := s.prs[id]
	if !ok || !p.isOpen() {
		s.mu.Unlock()
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	missing := s.missingRequiredLocked(rp, p)
	required := s.requiredContextsLocked(rp, p)
	title := p.title
	s.mu.Unlock()
	if len(missing) > 0 {
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, requiredMessageGitHub(missing, required))
		return
	}
	opts := mergeOptions{author: pr.name, message: body.CommitMessage, expectedHead: body.SHA, squash: squash}
	if body.CommitTitle != "" {
		msg := body.CommitMessage
		if msg == "" {
			msg = title
		}
		opts.message = body.CommitTitle + "\n\n" + msg
		opts.messageFinal = true
	}
	res, err := s.landMerge(r.Context(), rp, id, opts)
	switch {
	case errors.Is(err, errHeadMismatch):
		writeProviderError(w, GitHub, http.StatusConflict, "Head branch was modified. Review and try the merge again.")
		return
	case err != nil:
		writeProviderError(w, GitHub, http.StatusMethodNotAllowed, "Pull Request is not mergeable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sha": res.mergeSHA, "merged": true, "message": "Pull Request successfully merged",
	})
}

// ---- labels ----

var ghColorRe = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

func (s *Server) ghListLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	s.mu.Lock()
	labels := make([]repoLabel, 0, len(rp.labels))
	for _, l := range rp.labels {
		labels = append(labels, *l)
	}
	s.mu.Unlock()
	p := newPager(r, "per_page", 30, 100, len(labels))
	out := []any{}
	for _, l := range pageOf(p, labels) {
		out = append(out, ghLabelJSON(baseURL(r), rp, l))
	}
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ghCreateLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	var body struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
	}
	if !decodeBody(w, r, GitHub, &body) {
		return
	}
	if body.Name == "" {
		ghValidation(w, "Label", "name", "missing_field", "")
		return
	}
	color := strings.TrimPrefix(body.Color, "#")
	if color == "" {
		color = "ededed"
	}
	if !ghColorRe.MatchString(color) {
		ghValidation(w, "Label", "color", "invalid", "")
		return
	}
	s.mu.Lock()
	if findLabelLocked(rp, body.Name) != nil {
		s.mu.Unlock()
		ghValidation(w, "Label", "name", "already_exists", "")
		return
	}
	l := &repoLabel{id: s.newIDLocked(), name: body.Name, color: strings.ToLower(color), description: body.Description}
	rp.labels = append(rp.labels, l)
	lc := *l
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, ghLabelJSON(baseURL(r), rp, lc))
}

func (s *Server) ghWriteIssueLabels(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	v, ok := s.view(rp, id)
	if !ok {
		ghNotFound(w)
		return
	}
	out := []any{}
	for _, l := range v.labels {
		out = append(out, ghLabelJSON(baseURL(r), rp, l))
	}
	writeJSON(w, status, out)
}

func (s *Server) ghIssueLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.ghPR(w, r, rp)
	if !ok {
		return
	}
	s.ghWriteIssueLabels(w, r, rp, id, http.StatusOK)
}

func (s *Server) ghAddIssueLabels(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.ghPR(w, r, rp)
	if !ok {
		return
	}
	var raw json.RawMessage
	if !decodeBody(w, r, GitHub, &raw) {
		return
	}
	var names []string
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &names); err != nil {
			var obj struct {
				Labels []string `json:"labels"`
			}
			if err := json.Unmarshal(raw, &obj); err != nil {
				writeProviderError(w, GitHub, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
				return
			}
			names = obj.Labels
		}
	}
	s.mu.Lock()
	if p, ok := s.prs[id]; ok {
		for _, n := range names {
			if n == "" {
				continue
			}
			l := s.ensureLabelLocked(rp, n, "ededed")
			if !slices.Contains(p.labels, l.name) {
				p.labels = append(p.labels, l.name)
				p.updatedAt = s.now()
			}
		}
	}
	s.mu.Unlock()
	s.ghWriteIssueLabels(w, r, rp, id, http.StatusOK)
}

func (s *Server) ghRemoveIssueLabel(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.ghPR(w, r, rp)
	if !ok {
		return
	}
	name := r.PathValue("name")
	s.mu.Lock()
	p, ok := s.prs[id]
	idx := -1
	if ok {
		idx = slices.IndexFunc(p.labels, func(l string) bool { return strings.EqualFold(l, name) })
		if idx >= 0 {
			p.labels = slices.Delete(p.labels, idx, idx+1)
			p.updatedAt = s.now()
		}
	}
	s.mu.Unlock()
	if idx < 0 {
		writeProviderError(w, GitHub, http.StatusNotFound, "Label does not exist")
		return
	}
	s.ghWriteIssueLabels(w, r, rp, id, http.StatusOK)
}

// ---- check runs (B-GH6) ----

var (
	ghCheckStatuses    = []string{"queued", "in_progress", "completed", "waiting", "requested", "pending"}
	ghCheckConclusions = []string{"action_required", "cancelled", "failure", "neutral", "success", "skipped", "stale", "timed_out"}
)

type ghCheckBody struct {
	Name        *string `json:"name"`
	HeadSHA     *string `json:"head_sha"`
	DetailsURL  *string `json:"details_url"`
	ExternalID  *string `json:"external_id"`
	Status      *string `json:"status"`
	Conclusion  *string `json:"conclusion"`
	StartedAt   *string `json:"started_at"`
	CompletedAt *string `json:"completed_at"`
	Output      *struct {
		Title   *string `json:"title"`
		Summary *string `json:"summary"`
		Text    *string `json:"text"`
	} `json:"output"`
}

func validDetailsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// validateCheck validates a check-run body; existingConclusion is the stored conclusion on update.
func validateCheck(b *ghCheckBody, existingConclusion string) (field, msg string) {
	if b.DetailsURL != nil && *b.DetailsURL != "" && !validDetailsURL(*b.DetailsURL) {
		return "details_url", "details_url must be a valid http or https URL"
	}
	if b.Output != nil && (b.Output.Title == nil || b.Output.Summary == nil || *b.Output.Title == "" || *b.Output.Summary == "") {
		return "output", "output requires a title and a summary"
	}
	if b.Status != nil && !slices.Contains(ghCheckStatuses, *b.Status) {
		return "status", "status is not included in the list"
	}
	if b.Conclusion != nil && *b.Conclusion != "" {
		if !slices.Contains(ghCheckConclusions, *b.Conclusion) {
			return "conclusion", "conclusion is not included in the list"
		}
		completed := "completed"
		b.Status = &completed
	}
	if b.Status != nil && *b.Status == "completed" && (b.Conclusion == nil || *b.Conclusion == "") && existingConclusion == "" {
		return "conclusion", "conclusion is required when status is completed"
	}
	return "", ""
}

func parseGHTime(v *string) *time.Time {
	if v == nil || *v == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, *v)
	if err != nil {
		return nil
	}
	return &t
}

func applyCheck(cs *commitStatus, b *ghCheckBody) {
	if b.Name != nil && *b.Name != "" {
		cs.name = *b.Name
		cs.context = *b.Name
	}
	if b.DetailsURL != nil {
		cs.targetURL = *b.DetailsURL
	}
	if b.ExternalID != nil {
		cs.externalID = *b.ExternalID
	}
	if b.Status != nil {
		cs.status = *b.Status
	}
	if b.Conclusion != nil && *b.Conclusion != "" {
		cs.conclusion = *b.Conclusion
	}
	if cs.status == "" {
		cs.status = "queued"
	}
	cs.state = cs.status
	if t := parseGHTime(b.StartedAt); t != nil {
		cs.startedAt = t
	}
	if t := parseGHTime(b.CompletedAt); t != nil {
		cs.completedAt = t
	}
	if b.Output != nil {
		cs.hasOutput = true
		if b.Output.Title != nil {
			cs.outTitle = *b.Output.Title
		}
		if b.Output.Summary != nil {
			cs.outSummary = *b.Output.Summary
			cs.description = *b.Output.Summary
		}
		if b.Output.Text != nil {
			cs.outText = *b.Output.Text
		}
	}
}

func ghCheckRunJSON(base string, rp *repo, cs commitStatus) map[string]any {
	output := map[string]any{"title": nil, "summary": nil, "text": nil, "annotations_count": 0}
	if cs.hasOutput {
		output["title"] = cs.outTitle
		output["summary"] = cs.outSummary
		output["text"] = nilIfEmpty(cs.outText)
	}
	appID, _ := strconv.ParseInt(cs.parent, 10, 64)
	return map[string]any{
		"id":           cs.id,
		"node_id":      "CR_" + strconv.FormatInt(cs.id, 10),
		"head_sha":     cs.sha,
		"name":         cs.name,
		"status":       cs.status,
		"conclusion":   nilIfEmpty(cs.conclusion),
		"details_url":  nilIfEmpty(cs.targetURL),
		"external_id":  cs.externalID,
		"started_at":   timePtrOrNil(cs.startedAt, layoutGitHub),
		"completed_at": timePtrOrNil(cs.completedAt, layoutGitHub),
		"output":       output,
		"url":          ghAPIBase(base) + "/repos/" + rp.fullName() + "/check-runs/" + strconv.FormatInt(cs.id, 10),
		"html_url":     base + "/" + rp.fullName() + "/runs/" + strconv.FormatInt(cs.id, 10),
		"app":          map[string]any{"id": appID, "slug": "promoter-app"},
	}
}

func requireInstallation(w http.ResponseWriter, pr principal) bool {
	if pr.installationID == 0 {
		writeProviderError(w, GitHub, http.StatusForbidden, "You must authenticate via a GitHub App.")
		return false
	}
	return true
}

func (s *Server) ghCreateCheckRun(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	if !requireInstallation(w, pr) {
		return
	}
	var b ghCheckBody
	if !decodeBody(w, r, GitHub, &b) {
		return
	}
	if b.Name == nil || *b.Name == "" {
		ghValidation(w, "CheckRun", "name", "missing_field", "")
		return
	}
	if b.HeadSHA == nil || *b.HeadSHA == "" {
		ghValidation(w, "CheckRun", "head_sha", "missing_field", "")
		return
	}
	sha, ok := resolveCommit(r.Context(), rp.dir, *b.HeadSHA)
	if !ok || !strings.EqualFold(sha, *b.HeadSHA) {
		writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "No commit found for SHA: "+*b.HeadSHA)
		return
	}
	if field, msg := validateCheck(&b, ""); field != "" {
		ghValidation(w, "CheckRun", field, "invalid", msg)
		return
	}
	cs := &commitStatus{repoID: rp.id, sha: sha, checkRun: true, parent: strconv.FormatInt(pr.appID, 10)}
	applyCheck(cs, &b)
	s.mu.Lock()
	s.addStatusLocked(cs)
	c := *cs
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, ghCheckRunJSON(baseURL(r), rp, c))
}

func (s *Server) ghCheckByID(w http.ResponseWriter, r *http.Request, rp *repo) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		ghNotFound(w)
		return 0, false
	}
	s.mu.Lock()
	cs := s.statusByIDLocked(rp, id)
	s.mu.Unlock()
	if cs == nil || !cs.checkRun {
		ghNotFound(w)
		return 0, false
	}
	return id, true
}

func (s *Server) ghGetCheckRun(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	id, ok := s.ghCheckByID(w, r, rp)
	if !ok {
		return
	}
	s.mu.Lock()
	c := *s.statusByIDLocked(rp, id)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, ghCheckRunJSON(baseURL(r), rp, c))
}

func (s *Server) ghUpdateCheckRun(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	if !requireInstallation(w, pr) {
		return
	}
	id, ok := s.ghCheckByID(w, r, rp)
	if !ok {
		return
	}
	var b ghCheckBody
	if !decodeBody(w, r, GitHub, &b) {
		return
	}
	s.mu.Lock()
	cs := s.statusByIDLocked(rp, id)
	existing := cs.conclusion
	s.mu.Unlock()
	if field, msg := validateCheck(&b, existing); field != "" {
		ghValidation(w, "CheckRun", field, "invalid", msg)
		return
	}
	s.mu.Lock()
	cs = s.statusByIDLocked(rp, id)
	if cs == nil {
		s.mu.Unlock()
		ghNotFound(w)
		return
	}
	if b.Status != nil && *b.Status != "completed" && (b.Conclusion == nil || *b.Conclusion == "") {
		cs.conclusion = ""
		cs.completedAt = nil
	}
	applyCheck(cs, &b)
	cs.updatedAt = s.now()
	c := *cs
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, ghCheckRunJSON(baseURL(r), rp, c))
}

func (s *Server) ghListCheckRuns(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	sha, ok := resolveCommit(r.Context(), rp.dir, r.PathValue("ref"))
	if !ok {
		writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "No commit found for SHA: "+r.PathValue("ref"))
		return
	}
	name := r.URL.Query().Get("check_name")
	s.mu.Lock()
	var runs []commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		if cs.checkRun && (name == "" || cs.name == name) {
			runs = append(runs, *cs)
		}
	}
	s.mu.Unlock()
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].id > runs[j].id })
	p := newPager(r, "per_page", 30, 100, len(runs))
	out := []any{}
	for _, cs := range pageOf(p, runs) {
		out = append(out, ghCheckRunJSON(baseURL(r), rp, cs))
	}
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(runs), "check_runs": out})
}

// ---- commit statuses ----

var ghStatusStates = []string{"error", "failure", "pending", "success"}

func ghStatusJSON(base string, rp *repo, cs commitStatus) map[string]any {
	return map[string]any{
		"id":          cs.id,
		"node_id":     "SC_" + strconv.FormatInt(cs.id, 10),
		"url":         ghAPIBase(base) + "/repos/" + rp.fullName() + "/statuses/" + cs.sha,
		"state":       cs.state,
		"description": cs.description,
		"target_url":  nilIfEmpty(cs.targetURL),
		"context":     cs.context,
		"created_at":  timeOrNil(cs.createdAt, layoutGitHub),
		"updated_at":  timeOrNil(cs.updatedAt, layoutGitHub),
		"creator":     ghUserJSON(cs.name),
	}
}

func (s *Server) ghCreateStatus(w http.ResponseWriter, r *http.Request, pr principal, rp *repo) {
	var b struct {
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
	}
	if !decodeBody(w, r, GitHub, &b) {
		return
	}
	if !slices.Contains(ghStatusStates, b.State) {
		ghValidation(w, "Status", "state", "custom", "state is not included in the list")
		return
	}
	shaParam := r.PathValue("sha")
	sha, ok := resolveCommit(r.Context(), rp.dir, shaParam)
	if !ok {
		writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "No commit found for SHA: "+shaParam)
		return
	}
	if b.Context == "" {
		b.Context = "default"
	}
	cs := &commitStatus{
		repoID: rp.id, sha: sha, context: b.Context, state: b.State, description: b.Description,
		targetURL: b.TargetURL, name: pr.name, legacy: false,
	}
	s.mu.Lock()
	s.addStatusLocked(cs)
	c := *cs
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, ghStatusJSON(baseURL(r), rp, c))
}

// ghLatestStatuses returns the latest non-check-run status per context of sha, ordered by context.
func (s *Server) ghLatestStatuses(rp *repo, sha string) []commitStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	latest := map[string]commitStatus{}
	for _, cs := range s.statusesForLocked(rp, sha) {
		if cs.checkRun {
			continue
		}
		if cur, ok := latest[cs.context]; !ok || !cs.updatedAt.Before(cur.updatedAt) {
			latest[cs.context] = *cs
		}
	}
	out := make([]commitStatus, 0, len(latest))
	for _, cs := range latest {
		out = append(out, cs)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].context < out[j].context })
	return out
}

func (s *Server) ghCombinedStatus(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	ref := r.PathValue("ref")
	sha, ok := resolveCommit(r.Context(), rp.dir, ref)
	if !ok {
		writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "No commit found for SHA: "+ref)
		return
	}
	statuses := s.ghLatestStatuses(rp, sha)
	state := "success"
	if len(statuses) == 0 {
		state = "pending"
	}
	for _, cs := range statuses {
		if cs.state == "error" || cs.state == "failure" {
			state = "failure"
			break
		}
		if cs.state == "pending" {
			state = "pending"
		}
	}
	out := []any{}
	for _, cs := range statuses {
		out = append(out, ghStatusJSON(baseURL(r), rp, cs))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state":       state,
		"statuses":    out,
		"sha":         sha,
		"total_count": len(statuses),
		"repository":  githubRepoJSON(baseURL(r), rp),
	})
}

func (s *Server) ghListStatuses(w http.ResponseWriter, r *http.Request, _ principal, rp *repo) {
	ref := r.PathValue("ref")
	sha, ok := resolveCommit(r.Context(), rp.dir, ref)
	if !ok {
		writeProviderError(w, GitHub, http.StatusUnprocessableEntity, "No commit found for SHA: "+ref)
		return
	}
	s.mu.Lock()
	var list []commitStatus
	for _, cs := range s.statusesForLocked(rp, sha) {
		if !cs.checkRun {
			list = append(list, *cs)
		}
	}
	s.mu.Unlock()
	slices.Reverse(list)
	p := newPager(r, "per_page", 30, 100, len(list))
	out := []any{}
	for _, cs := range pageOf(p, list) {
		out = append(out, ghStatusJSON(baseURL(r), rp, cs))
	}
	p.setLink(w, r, "per_page")
	writeJSON(w, http.StatusOK, out)
}
