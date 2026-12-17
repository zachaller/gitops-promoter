package scmserver

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Azure DevOps location and area IDs (B-AZ1).
const (
	azLocPullRequests        = "9946fd70-0d40-406e-b686-b4744cbbcc37"
	azLocPullRequestByID     = "01a46dea-7d46-4d40-bc84-319e7c260d99"
	azLocPullRequestsProject = "a5d28130-9cd2-40fa-9f08-902e7daa9efb"
	azLocCommitStatuses      = "428dd4fb-fda5-4722-af02-9313b80305da"
	azLocPRLabels            = "f22387e3-984e-4c52-9c6d-fbb8f14c812d"
	azLocRepositories        = "225f7195-f9c7-4d14-ab28-a83f7ff77e1f"
	azLocPRIterations        = "d43911ee-6958-46b0-a42b-8445b8a0d004"
	azLocPRStatuses          = "b5f6bb4f-8d1e-4d79-8d11-4c9172c99c35"
	azLocResourceAreas       = "e81700f7-3be2-46de-8624-2eb35882fcaa"
	azAreaGit                = "4e080c62-fa21-4fbc-8fef-2a10a2b38049"
	azAreaCore               = "79134c72-4a58-4b42-976c-04e7115f32bf"
)

const azRepoBase = "/{org}/{project}/_apis/git/repositories/{repo}"

func (s *Server) azureRoutes(rt *router) {
	rt.add(http.MethodOptions, "/{org}/_apis", authNone, s.azOptions)
	rt.add(http.MethodGet, "/{org}/_apis/ResourceAreas", authNone, s.azResourceAreas)
	rt.add(http.MethodGet, "/{org}/_apis/ResourceAreas/{areaId}", authNone, s.azResourceAreas)

	rt.handle(http.MethodGet, azRepoBase, s.azGetRepo)
	rt.handle(http.MethodGet, azRepoBase+"/pullRequests", s.azListPRs)
	rt.handle(http.MethodPost, azRepoBase+"/pullRequests", s.azCreatePR)
	rt.handle(http.MethodGet, azRepoBase+"/pullRequests/{id}", s.azGetPR)
	rt.handle(http.MethodPatch, azRepoBase+"/pullRequests/{id}", s.azUpdatePR)
	rt.handle(http.MethodGet, "/{org}/{project}/_apis/git/pullRequests/{id}", s.azGetPRByProject)
	rt.handle(http.MethodGet, azRepoBase+"/pullRequests/{id}/labels", s.azListLabels)
	rt.handle(http.MethodPost, azRepoBase+"/pullRequests/{id}/labels", s.azAddLabel)
	rt.handle(http.MethodGet, azRepoBase+"/pullRequests/{id}/labels/{label}", s.azGetLabel)
	rt.handle(http.MethodDelete, azRepoBase+"/pullRequests/{id}/labels/{label}", s.azDeleteLabel)
	rt.handle(http.MethodGet, azRepoBase+"/pullRequests/{id}/iterations", s.azListIterations)
	rt.handle(http.MethodGet, azRepoBase+"/pullRequests/{id}/iterations/{iteration}", s.azGetIteration)
	rt.handle(http.MethodPost, azRepoBase+"/pullRequests/{id}/statuses", s.azCreatePRStatus)
	rt.handle(http.MethodGet, azRepoBase+"/pullRequests/{id}/statuses", s.azListPRStatuses)
	rt.handle(http.MethodPost, azRepoBase+"/commits/{sha}/statuses", s.azCreateCommitStatus)
	rt.handle(http.MethodGet, azRepoBase+"/commits/{sha}/statuses", s.azListCommitStatuses)
}

// ---- discovery ----

func azLocation(id, resource, template string, resourceVersion int) map[string]any {
	return map[string]any{
		"id":              id,
		"area":            "git",
		"resourceName":    resource,
		"routeTemplate":   template,
		"minVersion":      "1.0",
		"maxVersion":      "7.1",
		"releasedVersion": "7.1",
		"resourceVersion": resourceVersion,
	}
}

func (s *Server) azOptions(c *reqCtx) {
	locs := []any{
		azLocation(azLocPullRequests, "pullRequests", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}", 1),
		azLocation(azLocPullRequestByID, "pullRequests", "{project}/_apis/git/pullRequests/{pullRequestId}", 1),
		azLocation(azLocPullRequestsProject, "pullRequests", "{project}/_apis/git/pullRequests", 1),
		azLocation(azLocCommitStatuses, "statuses", "{project}/_apis/git/repositories/{repositoryId}/commits/{commitId}/statuses", 1),
		azLocation(azLocPRLabels, "pullRequestLabels", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}/labels/{labelIdOrName}", 1),
		azLocation(azLocRepositories, "repositories", "{project}/_apis/git/repositories/{repositoryId}", 1),
		azLocation(azLocPRIterations, "pullRequestIterations", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}/iterations/{iterationId}", 2),
		azLocation(azLocPRStatuses, "pullRequestStatuses", "{project}/_apis/git/repositories/{repositoryId}/pullRequests/{pullRequestId}/statuses/{statusId}", 1),
		azLocation(azLocResourceAreas, "ResourceAreas", "_apis/{resource}/{areaId}", 1),
	}
	c.json(http.StatusOK, map[string]any{"count": len(locs), "value": locs})
}

func (s *Server) azResourceAreas(c *reqCtx) {
	locationURL := c.base() + "/" + c.param("org") + "/"
	areas := []map[string]any{
		{"id": azAreaGit, "name": "git", "locationUrl": locationURL},
		{"id": azAreaCore, "name": "core", "locationUrl": locationURL},
	}
	if id := c.param("areaId"); id != "" {
		for _, a := range areas {
			if strings.EqualFold(a["id"].(string), id) || strings.EqualFold(a["name"].(string), id) {
				c.json(http.StatusOK, a)
				return
			}
		}
		writeAzureError(c.w, http.StatusNotFound, fmt.Sprintf("The resource area %s was not found.", id), "")
		return
	}
	value := []any{areas[0], areas[1]}
	c.json(http.StatusOK, map[string]any{"count": len(value), "value": value})
}

// ---- JSON ----

func azTime(t time.Time) any { return providerTime(AzureDevOps, t) }

func azRepoJSON(base string, r *repo) map[string]any {
	return map[string]any{
		"id":   r.uuid,
		"name": r.name,
		"url":  fmt.Sprintf("%s/%s/%s/_apis/git/repositories/%s", base, r.owner, r.project, r.uuid),
		"project": map[string]any{
			"id": r.projectUUID, "name": r.project, "state": "wellFormed", "visibility": "private",
			"url": fmt.Sprintf("%s/%s/_apis/projects/%s", base, r.owner, r.projectUUID),
		},
		"defaultBranch": "refs/heads/" + r.defaultBranch,
		"remoteUrl":     fmt.Sprintf("%s/%s/%s/_git/%s", base, r.owner, r.project, r.name),
		"webUrl":        fmt.Sprintf("%s/%s/%s/_git/%s", base, r.owner, r.project, r.name),
		"size":          0,
		"isDisabled":    false,
	}
}

func azIdentity(name string) map[string]any {
	return map[string]any{
		"displayName": name,
		"uniqueName":  name,
		"id":          uuid.NewSHA1(uuid.NameSpaceOID, []byte("azure-user:"+name)).String(),
	}
}

func (s *Server) azLabelJSONLocked(name string) map[string]any {
	return map[string]any{
		"id":     fmt.Sprintf("00000000-0000-4000-8000-%012d", s.labelNumberLocked(name)),
		"name":   name,
		"active": true,
	}
}

// azMergeStatusLocked returns the PR's mergeStatus (B-AZ3).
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
	case pr.completion != nil || !pr.mergeabilityKnown(s.now()):
		return "queued"
	case pr.conflicts:
		return "conflicts"
	default:
		return "succeeded"
	}
}

func azStatusName(pr *pullRequest) string {
	switch pr.state {
	case stateClosed:
		return "abandoned"
	case stateMerged:
		return "completed"
	default:
		return "active"
	}
}

func (s *Server) azPRJSONLocked(base string, pr *pullRequest, withLabels bool) map[string]any {
	r := pr.repo
	out := map[string]any{
		"repository":            azRepoJSON(base, r),
		"pullRequestId":         pr.number,
		"codeReviewId":          pr.number,
		"status":                azStatusName(pr),
		"createdBy":             azIdentity(pr.author),
		"creationDate":          azTime(pr.createdAt),
		"title":                 pr.title,
		"description":           pr.body,
		"sourceRefName":         "refs/heads/" + pr.source,
		"targetRefName":         "refs/heads/" + pr.target,
		"mergeStatus":           s.azMergeStatusLocked(pr),
		"isDraft":               false,
		"mergeId":               uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("merge:%d", pr.id))).String(),
		"lastMergeSourceCommit": map[string]any{"commitId": pr.headSHA},
		"lastMergeTargetCommit": map[string]any{"commitId": pr.baseSHA},
		"reviewers":             []any{},
		"supportsIterations":    true,
		"url":                   fmt.Sprintf("%s/%s/%s/_apis/git/repositories/%s/pullRequests/%d", base, r.owner, r.project, r.uuid, pr.number),
	}
	if pr.closedAt != nil {
		out["closedDate"] = azTime(*pr.closedAt)
	}
	switch {
	case pr.state == stateMerged:
		out["lastMergeCommit"] = map[string]any{"commitId": pr.mergeCommitSHA}
	case pr.state == stateOpen && pr.mergeabilityKnown(s.now()) && pr.previewMergeSHA != "":
		out["lastMergeCommit"] = map[string]any{"commitId": pr.previewMergeSHA}
	}
	if pr.completionFailure != "" {
		out["mergeFailureMessage"] = pr.completionFailure
		out["mergeFailureType"] = "unknown"
	}
	if pr.completion != nil {
		if pr.completionRequestedAt != nil {
			out["completionQueueTime"] = azTime(*pr.completionRequestedAt)
		}
		opts := map[string]any{}
		for k, v := range pr.completion.options {
			opts[k] = v
		}
		out["completionOptions"] = opts
		out["autoCompleteSetBy"] = azIdentity(pr.completion.author)
	}
	if withLabels {
		labels := []any{}
		for _, l := range pr.labels {
			labels = append(labels, s.azLabelJSONLocked(l))
		}
		out["labels"] = labels
	}
	return out
}

// ---- helpers ----

func azNotFoundRepo(c *reqCtx, name string) {
	writeAzureError(c.w, http.StatusNotFound,
		fmt.Sprintf("TF401019: The Git repository with name or identifier %s does not exist or you do not have permissions for the operation you are attempting.", name),
		"GitRepositoryNotFoundException")
}

func azNotFoundPR(c *reqCtx, id string) {
	writeAzureError(c.w, http.StatusNotFound,
		fmt.Sprintf("TF401180: The requested pull request was not found. Pull request ID: %s.", id), "GitPullRequestNotFoundException")
}

func azErr(c *reqCtx, status int, msg string) { writeAzureError(c.w, status, msg, "") }

func azProjectMatches(r *repo, org, project string) bool {
	return strings.EqualFold(r.owner, org) && (strings.EqualFold(r.project, project) || strings.EqualFold(r.projectUUID, project))
}

func (s *Server) azRepo(c *reqCtx) (*repo, bool) {
	org, project, name := c.param("org"), c.param("project"), c.param("repo")
	s.mu.Lock()
	var found *repo
	for _, r := range s.sortedReposLocked() {
		if r.provider != AzureDevOps || r.deleted || !azProjectMatches(r, org, project) {
			continue
		}
		if strings.EqualFold(r.name, name) || strings.EqualFold(r.uuid, name) {
			found = r
			break
		}
	}
	s.mu.Unlock()
	if found == nil {
		azNotFoundRepo(c, name)
		return nil, false
	}
	return found, true
}

func (s *Server) azPR(c *reqCtx, r *repo) (*pullRequest, bool) {
	n, err := strconv.Atoi(c.param("id"))
	if err == nil {
		s.mu.Lock()
		pr := r.findPR(n)
		s.mu.Unlock()
		if pr != nil {
			return pr, true
		}
	}
	azNotFoundPR(c, c.param("id"))
	return nil, false
}

func (s *Server) azWritePR(c *reqCtx, status int, pr *pullRequest, withLabels bool) {
	s.mu.Lock()
	body := s.azPRJSONLocked(c.base(), pr, withLabels)
	s.mu.Unlock()
	c.json(status, body)
}

func azBranch(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }

// ---- repositories and pull requests ----

func (s *Server) azGetRepo(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	s.mu.Lock()
	body := azRepoJSON(c.base(), r)
	s.mu.Unlock()
	c.json(http.StatusOK, body)
}

func (s *Server) azListPRs(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	status := strings.ToLower(q.Get("searchCriteria.status"))
	if status == "" || status == "notset" {
		status = "active"
	}
	srcRef, tgtRef := q.Get("searchCriteria.sourceRefName"), q.Get("searchCriteria.targetRefName")
	skip, _ := strconv.Atoi(q.Get("$skip"))
	top, err := strconv.Atoi(q.Get("$top"))
	if err != nil || top <= 0 {
		top = 101
	}
	s.mu.Lock()
	now := s.now()
	var matched []*pullRequest
	for _, pr := range r.livePRs() {
		if pr.hidden(now) {
			continue
		}
		name := azStatusName(pr)
		if status != "all" && name != status {
			continue
		}
		if srcRef != "" && !strings.EqualFold(srcRef, "refs/heads/"+pr.source) {
			continue
		}
		if tgtRef != "" && !strings.EqualFold(tgtRef, "refs/heads/"+pr.target) {
			continue
		}
		matched = append(matched, pr)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].number > matched[j].number })
	if skip > len(matched) {
		skip = len(matched)
	}
	matched = matched[skip:]
	if top < len(matched) {
		matched = matched[:top]
	}
	value := []any{}
	for _, pr := range matched {
		value = append(value, s.azPRJSONLocked(c.base(), pr, false))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{"count": len(value), "value": value})
}

func (s *Server) azCreatePR(c *reqCtx) {
	r, ok := s.azRepo(c)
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
	if !c.decode(&body) {
		return
	}
	src, tgt := azBranch(body.SourceRefName), azBranch(body.TargetRefName)
	if src == "" || tgt == "" {
		azErr(c, http.StatusBadRequest, "TF401398: The pull request cannot be activated because the source and/or the target branch no longer exists, or the requested refs are not branches.")
		return
	}
	if src == tgt {
		azErr(c, http.StatusBadRequest, "TF401196: The source and target refs are the same.")
		return
	}
	var labels []string
	for _, l := range body.Labels {
		labels = append(labels, l.Name)
	}
	pr, err := s.createPR(c.r.Context(), r, prCreate{
		title: body.Title, body: body.Description, source: src, target: tgt, author: c.principal.name, labels: labels,
		check: func(chk prCheck) error {
			switch {
			case !chk.headOK || !chk.baseOK:
				azErr(c, http.StatusBadRequest, "TF401398: The pull request cannot be activated because the source and/or the target branch no longer exists, or the requested refs are not branches.")
			case chk.existing != nil:
				writeAzureError(c.w, http.StatusConflict,
					fmt.Sprintf("TF401179: An active pull request for the source and target branch already exists. Pull request ID: %d.", chk.existing.number),
					"GitPullRequestExistsException")
			default:
				return nil
			}
			return errAnswered
		},
	})
	if err != nil {
		if !errors.Is(err, errAnswered) {
			azNotFoundRepo(c, c.param("repo"))
		}
		return
	}
	s.azWritePR(c, http.StatusCreated, pr, true)
}

func (s *Server) azGetPR(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	s.azWritePR(c, http.StatusOK, pr, true)
}

func (s *Server) azGetPRByProject(c *reqCtx) {
	org, project := c.param("org"), c.param("project")
	n, err := strconv.Atoi(c.param("id"))
	var found *pullRequest
	if err == nil {
		s.mu.Lock()
		for _, r := range s.sortedReposLocked() {
			if r.provider != AzureDevOps || r.deleted || !azProjectMatches(r, org, project) {
				continue
			}
			if pr := r.findPR(n); pr != nil {
				found = pr
				break
			}
		}
		s.mu.Unlock()
	}
	if found == nil {
		azNotFoundPR(c, c.param("id"))
		return
	}
	s.azWritePR(c, http.StatusOK, found, true)
}

func (s *Server) azUpdatePR(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	var body struct {
		Status                *string `json:"status"`
		Title                 *string `json:"title"`
		Description           *string `json:"description"`
		TargetRefName         *string `json:"targetRefName"`
		LastMergeSourceCommit *struct {
			CommitID *string `json:"commitId"`
		} `json:"lastMergeSourceCommit"`
		CompletionOptions map[string]any `json:"completionOptions"`
	}
	if !c.decode(&body) {
		return
	}
	ctx := c.r.Context()
	status := ""
	if body.Status != nil {
		status = *body.Status
	}
	switch status {
	case "", "notSet", "abandoned", "active", "completed":
	default:
		azErr(c, http.StatusBadRequest, "Invalid pull request status: "+status)
		return
	}
	s.mu.Lock()
	state := pr.state
	s.mu.Unlock()
	if status == "abandoned" && state == stateMerged {
		azErr(c, http.StatusBadRequest, "TF401181: The pull request cannot be abandoned because it has been completed.")
		return
	}
	if status == "completed" {
		if !s.azQueueCompletion(c, pr, body.LastMergeSourceCommit != nil && body.LastMergeSourceCommit.CommitID != nil,
			func() string {
				if body.LastMergeSourceCommit != nil && body.LastMergeSourceCommit.CommitID != nil {
					return *body.LastMergeSourceCommit.CommitID
				}
				return ""
			}(), body.CompletionOptions) {
			return
		}
	}
	retarget := false
	s.mu.Lock()
	now := s.now()
	if body.Title != nil {
		pr.title = *body.Title
		pr.updatedAt = now
	}
	if body.Description != nil {
		pr.body = *body.Description
		pr.updatedAt = now
	}
	if body.TargetRefName != nil && azBranch(*body.TargetRefName) != "" && azBranch(*body.TargetRefName) != pr.target && pr.state == stateOpen {
		pr.target = azBranch(*body.TargetRefName)
		pr.updatedAt = now
		retarget = true
	}
	s.mu.Unlock()
	switch status {
	case "abandoned":
		_ = s.closePR(pr)
	case "active":
		_ = s.reopenPR(ctx, pr)
	}
	if retarget {
		s.refresh(ctx, pr)
	}
	s.azWritePR(c, http.StatusOK, pr, true)
}

// azQueueCompletion validates and queues a completion (B-AZ5); it answers and returns false on failure.
func (s *Server) azQueueCompletion(c *reqCtx, pr *pullRequest, hasSource bool, source string, opts map[string]any) bool {
	b := s.Behavior(AzureDevOps)
	strategy, _ := opts["mergeStrategy"].(string)
	squash := false
	switch strings.ToLower(strategy) {
	case "", "nofastforward":
	case "squash":
		squash = true
	case "rebase", "rebasemerge":
		azErr(c, http.StatusBadRequest, fmt.Sprintf("The merge strategy %s is not supported by this server.", strategy))
		return false
	default:
		azErr(c, http.StatusBadRequest, fmt.Sprintf("Invalid merge strategy: %s", strategy))
		return false
	}
	message, _ := opts["mergeCommitMessage"].(string)
	deleteSource, _ := opts["deleteSourceBranch"].(bool)

	s.mu.Lock()
	defer s.mu.Unlock()
	if pr.deleted || pr.state != stateOpen {
		azErr(c, http.StatusBadRequest, "TF401181: The pull request cannot be completed because it is not active.")
		return false
	}
	if !hasSource || source == "" {
		azErr(c, http.StatusBadRequest, "The lastMergeSourceCommit must be provided to complete the pull request.")
		return false
	}
	if !strings.EqualFold(source, pr.headSHA) {
		writeAzureError(c.w, http.StatusConflict,
			fmt.Sprintf("The pull request could not be completed because the source branch has been updated. The last merge source commit is %s.", pr.headSHA),
			"GitPullRequestStaleException")
		return false
	}
	now := s.now()
	if !b.AzureAsyncCompletionFailures {
		if pr.mergeabilityKnown(now) && pr.conflicts {
			azErr(c, http.StatusBadRequest, "The pull request cannot be completed because it has merge conflicts.")
			return false
		}
		if missing := s.azureMissingLocked(pr); len(missing) > 0 {
			azErr(c, http.StatusBadRequest, "The pull request cannot be completed because the following required policies are not met: status "+strings.Join(missing, ", ")+".")
			return false
		}
	}
	stored := map[string]any{}
	for k, v := range opts {
		stored[k] = v
	}
	if _, ok := stored["mergeStrategy"]; !ok {
		stored["mergeStrategy"] = "noFastForward"
	}
	pr.completion = &queuedCompletion{
		due: now.Add(b.CompletionDelay.Duration), author: c.principal.name, squash: squash, message: message,
		expectedHead: pr.headSHA, options: stored, deleteSource: deleteSource,
	}
	requested := now
	pr.completionRequestedAt = &requested
	pr.completionFailure = ""
	pr.updatedAt = now
	return true
}

// ---- labels (B-AZ7) ----

func (s *Server) azListLabels(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	value := []any{}
	for _, l := range pr.labels {
		value = append(value, s.azLabelJSONLocked(l))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{"count": len(value), "value": value})
}

func (s *Server) azAddLabel(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if !c.decode(&body) {
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		azErr(c, http.StatusBadRequest, "The label name cannot be empty.")
		return
	}
	s.mu.Lock()
	name := body.Name
	exists := false
	for _, l := range pr.labels {
		if strings.EqualFold(l, name) {
			name, exists = l, true
			break
		}
	}
	if !exists {
		pr.labels = append(pr.labels, name)
		pr.updatedAt = s.now()
	}
	out := s.azLabelJSONLocked(name)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

// azFindLabelLocked finds a PR label by name or id.
func (s *Server) azFindLabelLocked(pr *pullRequest, key string) int {
	for i, l := range pr.labels {
		if strings.EqualFold(l, key) {
			return i
		}
		if strings.EqualFold(fmt.Sprintf("00000000-0000-4000-8000-%012d", s.labelNumberLocked(l)), key) {
			return i
		}
	}
	return -1
}

func (s *Server) azGetLabel(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	key := c.param("label")
	s.mu.Lock()
	i := s.azFindLabelLocked(pr, key)
	var out map[string]any
	if i >= 0 {
		out = s.azLabelJSONLocked(pr.labels[i])
	}
	s.mu.Unlock()
	if out == nil {
		writeAzureError(c.w, http.StatusNotFound, fmt.Sprintf("The label %s was not found on the pull request.", key), "")
		return
	}
	c.json(http.StatusOK, out)
}

func (s *Server) azDeleteLabel(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	key := c.param("label")
	s.mu.Lock()
	i := s.azFindLabelLocked(pr, key)
	if i >= 0 {
		pr.labels = append(pr.labels[:i], pr.labels[i+1:]...)
		pr.updatedAt = s.now()
	}
	s.mu.Unlock()
	if i < 0 {
		writeAzureError(c.w, http.StatusNotFound, fmt.Sprintf("The label %s was not found on the pull request.", key), "")
		return
	}
	c.empty(http.StatusNoContent)
}

// ---- iterations ----

func azIterationJSON(it prIteration) map[string]any {
	return map[string]any{
		"id":              it.id,
		"sourceRefCommit": map[string]any{"commitId": it.head},
		"targetRefCommit": map[string]any{"commitId": it.base},
		"commonRefCommit": map[string]any{"commitId": it.base},
		"reason":          it.reason,
		"createdDate":     azTime(it.created),
		"updatedDate":     azTime(it.created),
	}
}

func (s *Server) azListIterations(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	value := []any{}
	for _, it := range pr.iterations {
		value = append(value, azIterationJSON(it))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{"count": len(value), "value": value})
}

func azIterationNotFound(c *reqCtx, id string) {
	writeAzureError(c.w, http.StatusNotFound, fmt.Sprintf("TF401181: The pull request iteration %s does not exist.", id), "")
}

func (s *Server) azGetIteration(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	id, err := strconv.Atoi(c.param("iteration"))
	s.mu.Lock()
	var out map[string]any
	if err == nil && id >= 1 && id <= len(pr.iterations) {
		out = azIterationJSON(pr.iterations[id-1])
	}
	s.mu.Unlock()
	if out == nil {
		azIterationNotFound(c, c.param("iteration"))
		return
	}
	c.json(http.StatusOK, out)
}

// ---- statuses (B-AZ6, B-AZ8) ----

var azStates = []string{"notSet", "pending", "succeeded", "failed", "error", "notApplicable"}

func azValidState(s string) (string, bool) {
	for _, v := range azStates {
		if strings.EqualFold(v, s) {
			return v, true
		}
	}
	return s, false
}

type azStatusBody struct {
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"targetUrl"`
	Context     struct {
		Name  string `json:"name"`
		Genre string `json:"genre"`
	} `json:"context"`
	IterationID *int `json:"iterationId"`
}

func azStatusContext(name, genre string) map[string]any {
	ctx := map[string]any{"name": name}
	if genre != "" {
		ctx["genre"] = genre
	}
	return ctx
}

func (s *Server) azPRStatusJSON(base string, st *prStatus) map[string]any {
	out := map[string]any{
		"id":           st.id,
		"state":        st.state,
		"description":  st.description,
		"targetUrl":    st.targetURL,
		"context":      azStatusContext(st.context, st.genre),
		"createdBy":    azIdentity(st.createdBy),
		"creationDate": azTime(st.created),
		"updatedDate":  azTime(st.updated),
	}
	if st.iterationID != 0 {
		out["iterationId"] = st.iterationID
	}
	return out
}

func (s *Server) azCreatePRStatus(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	var body azStatusBody
	if !c.decode(&body) {
		return
	}
	state, valid := azValidState(body.State)
	if !valid {
		azErr(c, http.StatusBadRequest, "Invalid status state: "+body.State)
		return
	}
	s.mu.Lock()
	iteration := 0
	if body.IterationID != nil {
		iteration = *body.IterationID
		if iteration < 1 || iteration > len(pr.iterations) {
			s.mu.Unlock()
			azIterationNotFound(c, strconv.Itoa(iteration))
			return
		}
	}
	now := s.now()
	st := &prStatus{
		id: int64(len(pr.prStatuses) + 1), context: body.Context.Name, genre: body.Context.Genre, state: state,
		description: body.Description, targetURL: body.TargetURL, iterationID: iteration, createdBy: c.principal.name,
		created: now, updated: now,
	}
	pr.prStatuses = append(pr.prStatuses, st)
	out := s.azPRStatusJSON(c.base(), st)
	s.mu.Unlock()
	c.json(http.StatusOK, out)
}

func (s *Server) azListPRStatuses(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	pr, ok := s.azPR(c, r)
	if !ok {
		return
	}
	s.mu.Lock()
	value := []any{}
	for _, st := range pr.prStatuses {
		value = append(value, s.azPRStatusJSON(c.base(), st))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{"count": len(value), "value": value})
}

func (s *Server) azCommitStatusJSONLocked(st *commitStatus) map[string]any {
	return map[string]any{
		"id":           st.id,
		"state":        st.state,
		"description":  st.description,
		"targetUrl":    st.targetURL,
		"context":      azStatusContext(st.context, st.genre),
		"createdBy":    azIdentity(st.creator),
		"creationDate": azTime(st.createdAt),
		"updatedDate":  azTime(st.updatedAt),
	}
}

func (s *Server) azCreateCommitStatus(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	var body azStatusBody
	if !c.decode(&body) {
		return
	}
	state, valid := azValidState(body.State)
	if !valid {
		azErr(c, http.StatusBadRequest, "Invalid status state: "+body.State)
		return
	}
	if body.Context.Name == "" {
		azErr(c, http.StatusBadRequest, "The status context name must be provided.")
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		writeAzureError(c.w, http.StatusNotFound, fmt.Sprintf("TF401175: The commit %s does not exist.", c.param("sha")), "GitCommitDoesNotExistException")
		return
	}
	s.mu.Lock()
	now := s.now()
	st := &commitStatus{repo: r, sha: sha, context: body.Context.Name, genre: body.Context.Genre, state: state,
		description: body.Description, targetURL: body.TargetURL, createdAt: now, updatedAt: now, creator: c.principal.name}
	s.addStatusLocked(st)
	out := s.azCommitStatusJSONLocked(st)
	s.mu.Unlock()
	c.json(http.StatusCreated, out)
}

func (s *Server) azListCommitStatuses(c *reqCtx) {
	r, ok := s.azRepo(c)
	if !ok {
		return
	}
	sha, found := s.resolveCommit(c.r.Context(), r.dir, c.param("sha"))
	if !found {
		writeAzureError(c.w, http.StatusNotFound, fmt.Sprintf("TF401175: The commit %s does not exist.", c.param("sha")), "GitCommitDoesNotExistException")
		return
	}
	s.mu.Lock()
	all := s.statusesForLocked(r, sha)
	value := []any{}
	for i := len(all) - 1; i >= 0; i-- {
		value = append(value, s.azCommitStatusJSONLocked(all[i]))
	}
	s.mu.Unlock()
	c.json(http.StatusOK, map[string]any{"count": len(value), "value": value})
}
