package scmserver

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Azure DevOps resource area and location IDs (B-AZ1).
const (
	azAreaGit             = "4e080c62-fa21-4fbc-8fef-2a10a2b38049"
	azAreaCore            = "79134c72-4a58-4b42-976c-04e7115f32bf"
	azLocResourceAreas    = "e81700f7-3be2-46de-8624-2eb35882fcaa"
	azLocPullRequests     = "9946fd70-0d40-406e-b686-b4744cbbcc37"
	azLocPullRequestByID  = "01a46dea-7d46-4d40-bc84-319e7c260d99"
	azLocProjectPRs       = "a5d28130-9cd2-40fa-9f08-902e7daa9efb"
	azLocCommitStatuses   = "428dd4fb-fda5-4722-af02-9313b80305da"
	azLocPRLabels         = "f22387e3-984e-4c52-9c6d-fbb8f14c812d"
	azLocRepositories     = "225f7195-f9c7-4d14-ab28-a83f7ff77e1f"
	azLocPRIterations     = "d43911ee-6958-46b0-a42b-8445b8a0d004"
	azLocPRStatuses       = "b5f6bb4f-8d1e-4d79-8d11-4c9172c99c35"
	azRepoPrefix          = "/{org}/{project}/_apis/git/repositories/{repo}"
	azNotFoundPRMessage   = "TF401180: The requested pull request was not found. Pull request ID: %s."
	azIterationNotFound   = "TF401181: The pull request iteration %s was not found."
	azRepoNotFoundMessage = "TF401019: The Git repository with name or identifier %s does not exist or you do not have permissions for the operation you are attempting."
)

// azureRoutes registers the Azure DevOps REST API (B-AZ).
func (s *Server) azureRoutes(rt *router) {
	rt.handle(http.MethodOptions, "/{org}/_apis", authNone, s.azLocations)
	rt.handle(http.MethodGet, "/{org}/_apis/ResourceAreas", authNone, s.azResourceAreas)
	rt.handle(http.MethodGet, "/{org}/_apis/ResourceAreas/{areaId}", authNone, s.azResourceAreas)

	rt.handle(http.MethodGet, "/{org}/{project}/_apis/git/pullRequests", authToken, s.azListProjectPRs)
	rt.handle(http.MethodGet, "/{org}/{project}/_apis/git/pullRequests/{id}", authToken, s.azGetProjectPR)

	rt.handle(http.MethodGet, azRepoPrefix, authToken, s.azGetRepo)
	rt.handle(http.MethodGet, azRepoPrefix+"/pullRequests", authToken, s.azListPRs)
	rt.handle(http.MethodPost, azRepoPrefix+"/pullRequests", authToken, s.azCreatePR)
	rt.handle(http.MethodGet, azRepoPrefix+"/pullRequests/{id}", authToken, s.azGetPR)
	rt.handle(http.MethodPatch, azRepoPrefix+"/pullRequests/{id}", authToken, s.azUpdatePR)
	rt.handle(http.MethodGet, azRepoPrefix+"/pullRequests/{id}/labels", authToken, s.azListLabels)
	rt.handle(http.MethodPost, azRepoPrefix+"/pullRequests/{id}/labels", authToken, s.azAddLabel)
	rt.handle(http.MethodGet, azRepoPrefix+"/pullRequests/{id}/labels/{label}", authToken, s.azGetLabel)
	rt.handle(http.MethodDelete, azRepoPrefix+"/pullRequests/{id}/labels/{label}", authToken, s.azDeleteLabel)
	rt.handle(http.MethodGet, azRepoPrefix+"/pullRequests/{id}/iterations", authToken, s.azListIterations)
	rt.handle(http.MethodGet, azRepoPrefix+"/pullRequests/{id}/iterations/{iteration}", authToken, s.azGetIteration)
	rt.handle(http.MethodGet, azRepoPrefix+"/pullRequests/{id}/statuses", authToken, s.azListPRStatuses)
	rt.handle(http.MethodPost, azRepoPrefix+"/pullRequests/{id}/statuses", authToken, s.azCreatePRStatus)
	rt.handle(http.MethodGet, azRepoPrefix+"/commits/{sha}/statuses", authToken, s.azListCommitStatuses)
	rt.handle(http.MethodPost, azRepoPrefix+"/commits/{sha}/statuses", authToken, s.azCreateCommitStatus)
}

func azError(w http.ResponseWriter, status int, msg string) {
	writeProviderError(w, AzureDevOps, status, msg)
}

func azCollection(w http.ResponseWriter, status int, items []any) {
	writeJSON(w, status, map[string]any{"count": len(items), "value": items})
}

// ---- discovery ----

func (s *Server) azLocations(w http.ResponseWriter, _ *http.Request, _ *routeCtx) {
	loc := func(id, resource, template string, resourceVersion int) map[string]any {
		return map[string]any{
			"id":              id,
			"area":            "git",
			"resourceName":    resource,
			"routeTemplate":   template,
			"resourceVersion": resourceVersion,
			"minVersion":      "1.0",
			"maxVersion":      "7.1",
			"releasedVersion": "7.1",
		}
	}
	const repoT = "{project}/_apis/git/repositories/{repositoryId}"
	items := []any{
		loc(azLocResourceAreas, "ResourceAreas", "_apis/{resource}/{areaId}", 1),
		loc(azLocPullRequests, "pullRequests", repoT+"/pullRequests/{pullRequestId}", 1),
		loc(azLocPullRequestByID, "pullRequests", "{project}/_apis/git/pullRequests/{pullRequestId}", 1),
		loc(azLocProjectPRs, "pullRequests", "{project}/_apis/git/pullrequests", 1),
		loc(azLocCommitStatuses, "statuses", repoT+"/commits/{commitId}/statuses", 1),
		loc(azLocPRLabels, "pullRequestLabels", repoT+"/pullRequests/{pullRequestId}/labels/{labelIdOrName}", 1),
		loc(azLocRepositories, "repositories", repoT, 1),
		loc(azLocPRIterations, "pullRequestIterations", repoT+"/pullRequests/{pullRequestId}/iterations/{iterationId}", 2),
		loc(azLocPRStatuses, "pullRequestStatuses", repoT+"/pullRequests/{pullRequestId}/statuses/{statusId}", 1),
	}
	azCollection(w, http.StatusOK, items)
}

func (s *Server) azResourceAreas(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	locationURL := baseURLFromRequest(r) + "/" + rc.param("org") + "/"
	areas := []map[string]any{
		{"id": azAreaGit, "name": "git", "locationUrl": locationURL},
		{"id": azAreaCore, "name": "core", "locationUrl": locationURL},
	}
	if id := rc.param("areaId"); id != "" {
		for _, a := range areas {
			if strings.EqualFold(a["id"].(string), id) || strings.EqualFold(a["name"].(string), id) {
				writeJSON(w, http.StatusOK, a)
				return
			}
		}
		azError(w, http.StatusNotFound, "Resource area "+id+" was not found.")
		return
	}
	items := make([]any, 0, len(areas))
	for _, a := range areas {
		items = append(items, a)
	}
	azCollection(w, http.StatusOK, items)
}

// ---- lookups ----

// azRepoLocked finds a repository by org, project and name or UUID. Caller holds s.mu.
func (s *Server) azRepoLocked(org, project, nameOrID string) *repo {
	for _, r := range s.sortedReposLocked() {
		if r.provider != AzureDevOps || !strings.EqualFold(r.owner, org) {
			continue
		}
		if !strings.EqualFold(r.project, project) && !strings.EqualFold(r.projectUUID, project) {
			continue
		}
		if strings.EqualFold(r.name, nameOrID) || strings.EqualFold(r.uuid, nameOrID) {
			return r
		}
	}
	return nil
}

func (s *Server) azRepo(w http.ResponseWriter, rc *routeCtx) (*repo, bool) {
	s.mu.Lock()
	rp := s.azRepoLocked(rc.param("org"), rc.param("project"), rc.param("repo"))
	s.mu.Unlock()
	if rp == nil {
		azError(w, http.StatusNotFound, fmt.Sprintf(azRepoNotFoundMessage, rc.param("repo")))
		return nil, false
	}
	return rp, true
}

func (s *Server) azPR(w http.ResponseWriter, rp *repo, rc *routeCtx) (int64, bool) {
	n, err := strconv.Atoi(rc.param("id"))
	if err == nil {
		s.mu.Lock()
		pr := s.prByNumberLocked(rp.id, n)
		s.mu.Unlock()
		if pr != nil {
			return pr.id, true
		}
	}
	azError(w, http.StatusNotFound, fmt.Sprintf(azNotFoundPRMessage, rc.param("id")))
	return 0, false
}

// ---- JSON ----

func azRepoJSON(r *repo, base string) map[string]any {
	return map[string]any{
		"id":            r.uuid,
		"name":          r.name,
		"url":           base + "/" + r.owner + "/" + r.project + "/_apis/git/repositories/" + r.uuid,
		"project":       map[string]any{"id": r.projectUUID, "name": r.project, "state": "wellFormed", "visibility": "private"},
		"defaultBranch": "refs/heads/" + r.defaultBranch,
		"remoteUrl":     cloneURL(r, base),
		"webUrl":        base + "/" + r.owner + "/" + r.project + "/_git/" + r.name,
		"isDisabled":    false,
		"size":          0,
	}
}

func azIdentity(name string) map[string]any {
	return map[string]any{
		"displayName": name,
		"uniqueName":  name,
		"id":          uuid.NewSHA1(uuid.NameSpaceURL, []byte("azure-user:"+name)).String(),
	}
}

// azLabelIDLocked returns a label's stable GUID. Caller holds s.mu.
func (s *Server) azLabelIDLocked(name string) string {
	key := strings.ToLower(name)
	id, ok := s.azureLabelIDs[key]
	if !ok {
		id = s.nextIDLocked()
		s.azureLabelIDs[key] = id
	}
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", id)
}

func (s *Server) azLabelJSONLocked(name string) map[string]any {
	return map[string]any{"id": s.azLabelIDLocked(name), "name": name, "active": true}
}

// azMergeStatusLocked implements B-AZ3's mergeStatus. Caller holds s.mu.
func (s *Server) azMergeStatusLocked(pr *pullRequest) string {
	if pr.completionFailure != "" {
		switch {
		case strings.HasPrefix(pr.completionFailure, "rejectedByPolicy"):
			return "rejectedByPolicy"
		case pr.conflicts:
			return "conflicts"
		default:
			return "failure"
		}
	}
	switch {
	case pr.state == stateMerged:
		return "succeeded"
	case pr.completion != nil || !s.mergeabilityKnownLocked(pr):
		return "queued"
	case pr.conflicts:
		return "conflicts"
	default:
		return "succeeded"
	}
}

// azPRJSONLocked renders an Azure DevOps pull request (B-AZ3). Caller holds s.mu.
func (s *Server) azPRJSONLocked(r *repo, pr *pullRequest, base string, withLabels bool) map[string]any {
	status := "active"
	switch pr.state {
	case stateClosed:
		status = "abandoned"
	case stateMerged:
		status = "completed"
	default:
	}
	out := map[string]any{
		"pullRequestId":         pr.number,
		"codeReviewId":          pr.number,
		"status":                status,
		"title":                 pr.title,
		"description":           pr.body,
		"sourceRefName":         "refs/heads/" + pr.source,
		"targetRefName":         "refs/heads/" + pr.target,
		"createdBy":             azIdentity(pr.author),
		"creationDate":          ts(AzureDevOps, pr.createdAt),
		"repository":            azRepoJSON(r, base),
		"url":                   base + "/" + r.owner + "/" + r.project + "/_apis/git/repositories/" + r.uuid + "/pullRequests/" + strconv.Itoa(pr.number),
		"lastMergeSourceCommit": map[string]any{"commitId": pr.headSHA},
		"lastMergeTargetCommit": map[string]any{"commitId": pr.baseSHA},
		"mergeStatus":           s.azMergeStatusLocked(pr),
		"isDraft":               false,
		"supportsIterations":    true,
		"mergeId":               uuid.NewSHA1(uuid.NameSpaceURL, []byte("azure-merge:"+strconv.FormatInt(pr.id, 10))).String(),
	}
	if pr.closedAt != nil {
		out["closedDate"] = ts(AzureDevOps, *pr.closedAt)
	}
	switch {
	case pr.state == stateMerged:
		out["lastMergeCommit"] = map[string]any{"commitId": pr.mergeCommitSHA}
	case s.mergeabilityKnownLocked(pr) && pr.previewMergeSHA != "":
		out["lastMergeCommit"] = map[string]any{"commitId": pr.previewMergeSHA}
	default:
	}
	if pr.completionFailure != "" {
		out["mergeFailureMessage"] = pr.completionFailure
	}
	if pr.completion != nil {
		out["completionQueueTime"] = ts(AzureDevOps, pr.completion.requestedAt)
		opts := map[string]any{}
		for k, v := range pr.completion.options {
			opts[k] = v
		}
		out["completionOptions"] = opts
		out["autoCompleteSetBy"] = azIdentity(pr.completion.author)
	}
	if withLabels {
		labels := make([]any, 0, len(pr.labels))
		for _, l := range pr.labels {
			labels = append(labels, s.azLabelJSONLocked(l))
		}
		out["labels"] = labels
	}
	return out
}

func (s *Server) azWritePR(w http.ResponseWriter, r *http.Request, rp *repo, id int64, status int) {
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, fmt.Sprintf(azNotFoundPRMessage, "?"))
		return
	}
	out := s.azPRJSONLocked(rp, pr, baseURLFromRequest(r), true)
	s.mu.Unlock()
	writeJSON(w, status, out)
}

// ---- repositories and pull requests ----

func (s *Server) azGetRepo(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	out := azRepoJSON(rp, baseURLFromRequest(r))
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// azFilterPRsLocked applies searchCriteria, $skip and $top. Caller holds s.mu.
func (s *Server) azFilterPRsLocked(r *http.Request, prs []*pullRequest) []*pullRequest {
	q := r.URL.Query()
	status := strings.ToLower(q.Get("searchCriteria.status"))
	if status == "" || status == "notset" {
		status = "active"
	}
	source := q.Get("searchCriteria.sourceRefName")
	target := q.Get("searchCriteria.targetRefName")
	var list []*pullRequest
	for _, pr := range prs {
		if s.hiddenLocked(pr) {
			continue
		}
		switch status {
		case "active":
			if pr.state != stateOpen {
				continue
			}
		case "abandoned":
			if pr.state != stateClosed {
				continue
			}
		case "completed":
			if pr.state != stateMerged {
				continue
			}
		case "all":
		default:
			continue
		}
		if source != "" && !strings.EqualFold("refs/heads/"+pr.source, source) {
			continue
		}
		if target != "" && !strings.EqualFold("refs/heads/"+pr.target, target) {
			continue
		}
		list = append(list, pr)
	}
	slices.Reverse(list)
	skip, _ := strconv.Atoi(q.Get("$skip"))
	top, err := strconv.Atoi(q.Get("$top"))
	if err != nil || top <= 0 {
		top = 101
	}
	if skip < 0 {
		skip = 0
	}
	if skip > len(list) {
		skip = len(list)
	}
	end := skip + top
	if end > len(list) {
		end = len(list)
	}
	return list[skip:end]
}

func (s *Server) azListPRs(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	items := []any{}
	base := baseURLFromRequest(r)
	for _, pr := range s.azFilterPRsLocked(r, s.prsOfRepoLocked(rp.id)) {
		items = append(items, s.azPRJSONLocked(rp, pr, base, false))
	}
	s.mu.Unlock()
	azCollection(w, http.StatusOK, items)
}

// azProjectPRsLocked returns every pull request of an org/project, oldest first. Caller holds s.mu.
func (s *Server) azProjectPRsLocked(org, project string) []*pullRequest {
	var out []*pullRequest
	for _, rp := range s.sortedReposLocked() {
		if rp.provider != AzureDevOps || !strings.EqualFold(rp.owner, org) {
			continue
		}
		if !strings.EqualFold(rp.project, project) && !strings.EqualFold(rp.projectUUID, project) {
			continue
		}
		out = append(out, s.prsOfRepoLocked(rp.id)...)
	}
	slices.SortFunc(out, func(a, b *pullRequest) int { return compareInt64(a.id, b.id) })
	return out
}

func (s *Server) azListProjectPRs(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	s.mu.Lock()
	items := []any{}
	base := baseURLFromRequest(r)
	for _, pr := range s.azFilterPRsLocked(r, s.azProjectPRsLocked(rc.param("org"), rc.param("project"))) {
		items = append(items, s.azPRJSONLocked(s.repos[pr.repoID], pr, base, false))
	}
	s.mu.Unlock()
	azCollection(w, http.StatusOK, items)
}

func (s *Server) azGetProjectPR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	n, err := strconv.Atoi(rc.param("id"))
	s.mu.Lock()
	var found *pullRequest
	if err == nil {
		for _, pr := range s.azProjectPRsLocked(rc.param("org"), rc.param("project")) {
			if pr.number == n {
				found = pr
				break
			}
		}
	}
	if found == nil {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, fmt.Sprintf(azNotFoundPRMessage, rc.param("id")))
		return
	}
	out := s.azPRJSONLocked(s.repos[found.repoID], found, baseURLFromRequest(r), true)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) azGetPR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	s.azWritePR(w, r, rp, id, http.StatusOK)
}

func branchOfRef(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }

func (s *Server) azCreatePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	var body struct {
		SourceRefName string `json:"sourceRefName"`
		TargetRefName string `json:"targetRefName"`
		Title         string `json:"title"`
		Description   string `json:"description"`
		Labels        []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if !decodeJSONBody(w, r, AzureDevOps, &body) {
		return
	}
	source, target := branchOfRef(body.SourceRefName), branchOfRef(body.TargetRefName)
	_, okSrc := s.branchSHA(rp.dir, source)
	_, okTgt := s.branchSHA(rp.dir, target)
	if source == "" || target == "" || !okSrc || !okTgt {
		azError(w, http.StatusBadRequest, "TF401398: The pull request cannot be activated because the source and/or the target branch no longer exists, or the requested refs are not branches")
		return
	}
	if source == target {
		azError(w, http.StatusBadRequest, "TF401196: The source and target refs are the same.")
		return
	}
	var labels []string
	for _, l := range body.Labels {
		if l.Name != "" && !slices.Contains(labels, l.Name) {
			labels = append(labels, l.Name)
		}
	}
	created, existing, _ := s.createPR(rp, body.Title, body.Description, source, target, rc.pr.name, labels, nil)
	if existing != nil {
		s.mu.Lock()
		n := existing.number
		s.mu.Unlock()
		writeProviderErrorExtra(w, AzureDevOps, http.StatusConflict,
			fmt.Sprintf("TF401179: An active pull request for the source and target branch already exists. Pull request ID: %d.", n),
			map[string]any{"typeKey": "GitPullRequestExistsException"})
		return
	}
	s.azWritePR(w, r, rp, created.id, http.StatusCreated)
}

func (s *Server) azUpdatePR(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Status                *string `json:"status"`
		Title                 *string `json:"title"`
		Description           *string `json:"description"`
		LastMergeSourceCommit *struct {
			CommitID string `json:"commitId"`
		} `json:"lastMergeSourceCommit"`
		CompletionOptions map[string]any `json:"completionOptions"`
	}
	if !decodeJSONBody(w, r, AzureDevOps, &body) {
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, fmt.Sprintf(azNotFoundPRMessage, rc.param("id")))
		return
	}
	now := s.now()
	if body.Title != nil && *body.Title != "" {
		pr.title = *body.Title
		pr.updatedAt = now
	}
	if body.Description != nil {
		pr.body = *body.Description
		pr.updatedAt = now
	}
	state := pr.state
	s.mu.Unlock()

	if body.Status == nil || *body.Status == "" {
		s.azWritePR(w, r, rp, id, http.StatusOK)
		return
	}
	switch *body.Status {
	case "abandoned":
		if state == stateMerged {
			azError(w, http.StatusBadRequest, "TF401181: The pull request cannot be abandoned because it has already been completed.")
			return
		}
		if state == stateOpen {
			_ = s.closePR(rp, id, rc.pr.name)
		}
	case "active":
		if state == stateClosed {
			_ = s.reopenPR(rp, id, rc.pr.name)
		} else if state == stateMerged {
			azError(w, http.StatusBadRequest, "The pull request has already been completed.")
			return
		}
	case "completed":
		if !s.azQueueCompletion(w, rp, id, rc, body.LastMergeSourceCommit != nil, func() string {
			if body.LastMergeSourceCommit == nil {
				return ""
			}
			return body.LastMergeSourceCommit.CommitID
		}(), body.CompletionOptions) {
			return
		}
	default:
		azError(w, http.StatusBadRequest, "Invalid pull request status: "+*body.Status)
		return
	}
	s.azWritePR(w, r, rp, id, http.StatusOK)
}

// azQueueCompletion validates and queues a completion request (B-AZ5). It writes the error response and returns
// false on failure.
func (s *Server) azQueueCompletion(w http.ResponseWriter, rp *repo, id int64, rc *routeCtx, hasSource bool, sourceCommit string, opts map[string]any) bool {
	strategy := "noFastForward"
	message := ""
	if opts != nil {
		if v, ok := opts["mergeStrategy"].(string); ok && v != "" {
			strategy = v
		}
		if v, ok := opts["mergeCommitMessage"].(string); ok {
			message = v
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pr := s.prs[id]
	if pr == nil || pr.state != stateOpen {
		azError(w, http.StatusBadRequest, "The pull request is not active and cannot be completed.")
		return false
	}
	if !hasSource || sourceCommit == "" {
		azError(w, http.StatusBadRequest, "The lastMergeSourceCommit must be specified to complete a pull request.")
		return false
	}
	if !strings.EqualFold(sourceCommit, pr.headSHA) {
		azError(w, http.StatusConflict, "The pull request could not be completed because the source branch has been updated. The last merge source commit is "+pr.headSHA+".")
		return false
	}
	switch strings.ToLower(strategy) {
	case "nofastforward":
		strategy = "noFastForward"
	case "squash":
		strategy = "squash"
	case "rebase", "rebasemerge":
		azError(w, http.StatusBadRequest, "The merge strategy "+strategy+" is not supported by this server.")
		return false
	default:
		azError(w, http.StatusBadRequest, "Invalid merge strategy: "+strategy)
		return false
	}
	if !s.behavior[AzureDevOps].AzureAsyncCompletionFailures {
		if s.mergeabilityKnownLocked(pr) && pr.conflicts {
			azError(w, http.StatusBadRequest, "The pull request cannot be completed because it has merge conflicts.")
			return false
		}
		if missing := s.missingRequiredLocked(rp, pr); len(missing) > 0 {
			azError(w, http.StatusBadRequest, "The pull request cannot be completed because the following required policies are not met: status "+strings.Join(missing, ", ")+".")
			return false
		}
	}
	now := s.now()
	stored := map[string]any{"mergeStrategy": strategy}
	for k, v := range opts {
		if k != "mergeStrategy" {
			stored[k] = v
		}
	}
	pr.completion = &completion{
		requestedAt:  now,
		dueAt:        now.Add(s.behavior[AzureDevOps].CompletionDelay.Duration),
		author:       rc.pr.name,
		strategy:     strategy,
		message:      message,
		expectedHead: pr.headSHA,
		options:      stored,
	}
	t := now
	pr.completionRequestedAt = &t
	pr.completionFailure = ""
	pr.updatedAt = now
	return true
}

// ---- labels (B-AZ7) ----

func (s *Server) azListLabels(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	items := []any{}
	if pr := s.prs[id]; pr != nil {
		for _, l := range pr.labels {
			items = append(items, s.azLabelJSONLocked(l))
		}
	}
	s.mu.Unlock()
	azCollection(w, http.StatusOK, items)
}

func (s *Server) azAddLabel(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if !decodeJSONBody(w, r, AzureDevOps, &body) {
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		azError(w, http.StatusBadRequest, "The label name must be specified.")
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	name := body.Name
	if pr != nil {
		idx := slices.IndexFunc(pr.labels, func(x string) bool { return strings.EqualFold(x, body.Name) })
		if idx >= 0 {
			name = pr.labels[idx]
		} else {
			pr.labels = append(pr.labels, body.Name)
			pr.updatedAt = s.now()
		}
	}
	out := s.azLabelJSONLocked(name)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// azFindLabelLocked finds a PR label by name or id. Caller holds s.mu.
func (s *Server) azFindLabelLocked(pr *pullRequest, nameOrID string) int {
	return slices.IndexFunc(pr.labels, func(x string) bool {
		return strings.EqualFold(x, nameOrID) || strings.EqualFold(s.azLabelIDLocked(x), nameOrID)
	})
}

func (s *Server) azGetLabel(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	label := rc.param("label")
	s.mu.Lock()
	pr := s.prs[id]
	idx := -1
	if pr != nil {
		idx = s.azFindLabelLocked(pr, label)
	}
	if idx < 0 {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, "The label "+label+" was not found on the pull request.")
		return
	}
	out := s.azLabelJSONLocked(pr.labels[idx])
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) azDeleteLabel(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	label := rc.param("label")
	s.mu.Lock()
	pr := s.prs[id]
	idx := -1
	if pr != nil {
		idx = s.azFindLabelLocked(pr, label)
	}
	if idx < 0 {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, "The label "+label+" was not found on the pull request.")
		return
	}
	pr.labels = slices.Delete(pr.labels, idx, idx+1)
	pr.updatedAt = s.now()
	s.mu.Unlock()
	writeEmpty(w, http.StatusNoContent)
}

// ---- iterations ----

func azIterationJSON(it iteration) map[string]any {
	return map[string]any{
		"id":              it.id,
		"sourceRefCommit": map[string]any{"commitId": it.head},
		"targetRefCommit": map[string]any{"commitId": it.base},
		"commonRefCommit": map[string]any{"commitId": it.base},
		"reason":          it.reason,
		"createdDate":     ts(AzureDevOps, it.created),
		"updatedDate":     ts(AzureDevOps, it.created),
		"hasMoreCommits":  false,
	}
}

func (s *Server) azListIterations(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	items := []any{}
	if pr := s.prs[id]; pr != nil {
		for _, it := range pr.iterations {
			items = append(items, azIterationJSON(it))
		}
	}
	s.mu.Unlock()
	azCollection(w, http.StatusOK, items)
}

func (s *Server) azGetIteration(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	n, err := strconv.Atoi(rc.param("iteration"))
	s.mu.Lock()
	pr := s.prs[id]
	if err != nil || pr == nil || n < 1 || n > len(pr.iterations) {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, fmt.Sprintf(azIterationNotFound, rc.param("iteration")))
		return
	}
	out := azIterationJSON(pr.iterations[n-1])
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// ---- pull request statuses (B-AZ8) ----

var azStatusStates = []string{"notSet", "pending", "succeeded", "failed", "error", "notApplicable"}

// azNormalizeState returns the canonical spelling of an Azure status state.
func azNormalizeState(st string) (string, bool) {
	for _, v := range azStatusStates {
		if strings.EqualFold(v, st) {
			return v, true
		}
	}
	return "", false
}

type azStatusBody struct {
	Context *struct {
		Name  string `json:"name"`
		Genre string `json:"genre"`
	} `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"targetUrl"`
	IterationID int    `json:"iterationId"`
}

func azPRStatusJSON(st prStatus) map[string]any {
	out := map[string]any{
		"id":           st.id,
		"state":        st.state,
		"description":  st.description,
		"targetUrl":    st.targetURL,
		"context":      map[string]any{"name": st.name, "genre": st.genre},
		"creationDate": ts(AzureDevOps, st.created),
		"updatedDate":  ts(AzureDevOps, st.created),
	}
	if st.iterationID > 0 {
		out["iterationId"] = st.iterationID
	}
	return out
}

func (s *Server) azCreatePRStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	var body azStatusBody
	if !decodeJSONBody(w, r, AzureDevOps, &body) {
		return
	}
	state, valid := azNormalizeState(body.State)
	if !valid {
		azError(w, http.StatusBadRequest, "Invalid status state: "+body.State)
		return
	}
	if body.Context == nil || body.Context.Name == "" {
		azError(w, http.StatusBadRequest, "The status context name must be specified.")
		return
	}
	s.mu.Lock()
	pr := s.prs[id]
	if pr == nil {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, fmt.Sprintf(azNotFoundPRMessage, rc.param("id")))
		return
	}
	if body.IterationID != 0 && (body.IterationID < 1 || body.IterationID > len(pr.iterations)) {
		s.mu.Unlock()
		azError(w, http.StatusNotFound, fmt.Sprintf(azIterationNotFound, strconv.Itoa(body.IterationID)))
		return
	}
	now := s.now()
	st := prStatus{
		id:          len(pr.prStatuses) + 1,
		state:       state,
		description: body.Description,
		targetURL:   body.TargetURL,
		name:        body.Context.Name,
		genre:       body.Context.Genre,
		iterationID: body.IterationID,
		created:     now,
	}
	pr.prStatuses = append(pr.prStatuses, st)
	pr.updatedAt = now
	out := azPRStatusJSON(st)
	out["createdBy"] = azIdentity(rc.pr.name)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) azListPRStatuses(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	id, ok := s.azPR(w, rp, rc)
	if !ok {
		return
	}
	s.mu.Lock()
	items := []any{}
	if pr := s.prs[id]; pr != nil {
		for _, st := range pr.prStatuses {
			items = append(items, azPRStatusJSON(st))
		}
	}
	s.mu.Unlock()
	azCollection(w, http.StatusOK, items)
}

// ---- commit statuses (B-AZ6) ----

func azCommitStatusJSON(cs *commitStatus) map[string]any {
	return map[string]any{
		"id":           cs.id,
		"state":        cs.state,
		"description":  cs.description,
		"targetUrl":    cs.targetURL,
		"context":      map[string]any{"name": cs.context, "genre": cs.genre},
		"creationDate": ts(AzureDevOps, cs.createdAt),
		"updatedDate":  ts(AzureDevOps, cs.updatedAt),
		"createdBy":    azIdentity(cs.name),
	}
}

func (s *Server) azCreateCommitStatus(w http.ResponseWriter, r *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	var body azStatusBody
	if !decodeJSONBody(w, r, AzureDevOps, &body) {
		return
	}
	state, valid := azNormalizeState(body.State)
	if !valid {
		azError(w, http.StatusBadRequest, "Invalid status state: "+body.State)
		return
	}
	if body.Context == nil || body.Context.Name == "" {
		azError(w, http.StatusBadRequest, "The status context name must be specified.")
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("sha"))
	if !ok || !strings.EqualFold(sha, rc.param("sha")) {
		azError(w, http.StatusNotFound, "TF401175: The commit "+rc.param("sha")+" does not exist.")
		return
	}
	s.mu.Lock()
	now := s.now()
	cs := &commitStatus{
		id: s.nextIDLocked(), repoID: rp.id, kind: statusKindStatus, sha: sha,
		context: body.Context.Name, genre: body.Context.Genre, state: state,
		description: body.Description, targetURL: body.TargetURL, name: rc.pr.name,
		createdAt: now, updatedAt: now,
	}
	s.statuses = append(s.statuses, cs)
	out := azCommitStatusJSON(cs)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) azListCommitStatuses(w http.ResponseWriter, _ *http.Request, rc *routeCtx) {
	rp, ok := s.azRepo(w, rc)
	if !ok {
		return
	}
	sha, ok := s.resolveCommit(rp.dir, rc.param("sha"))
	if !ok {
		azError(w, http.StatusNotFound, "TF401175: The commit "+rc.param("sha")+" does not exist.")
		return
	}
	s.mu.Lock()
	items := []any{}
	for i := len(s.statuses) - 1; i >= 0; i-- {
		cs := s.statuses[i]
		if cs.repoID == rp.id && cs.kind == statusKindStatus && cs.sha == sha {
			items = append(items, azCommitStatusJSON(cs))
		}
	}
	s.mu.Unlock()
	azCollection(w, http.StatusOK, items)
}
