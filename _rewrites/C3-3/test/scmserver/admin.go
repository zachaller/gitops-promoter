package scmserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ProviderInfo describes one provider listener.
type ProviderInfo struct {
	Address string `json:"address"` // Addr(p)
	Domain  string `json:"domain"`  // Domain(p)
	BaseURL string `json:"baseURL"` // "https://<PublicHost>:<port>"
}

// ServerInfo describes the server.
type ServerInfo struct {
	Providers map[Provider]ProviderInfo `json:"providers"`
	DataDir   string                    `json:"dataDir"`
}

// CreateRepoRequest creates a repository.
type CreateRepoRequest struct {
	Provider      Provider `json:"provider"`
	Owner         string   `json:"owner"`             // GitHub/Gitea/Forgejo owner, GitLab namespace, Azure org, Bitbucket workspace, Bitbucket DC project key
	Project       string   `json:"project,omitempty"` // Azure DevOps project (required there)
	Name          string   `json:"name"`
	DefaultBranch string   `json:"defaultBranch,omitempty"` // default "main"
	Init          bool     `json:"init,omitempty"`          // create an initial commit on the default branch
}

// RepoInfo describes a repository.
type RepoInfo struct {
	CreatedAt     time.Time         `json:"createdAt"`
	Branches      map[string]string `json:"branches,omitempty"` // short branch name -> SHA
	Provider      Provider          `json:"provider"`
	Owner         string            `json:"owner"`
	Project       string            `json:"project,omitempty"`
	Name          string            `json:"name"`
	FullName      string            `json:"fullName"`
	DefaultBranch string            `json:"defaultBranch"`
	CloneURL      string            `json:"cloneURL"`
	UUID          string            `json:"uuid,omitempty"`
	ProjectUUID   string            `json:"projectUUID,omitempty"`
	ID            int64             `json:"id"`
}

// CommitRequest creates a commit on a branch.
type CommitRequest struct {
	Files       map[string]string `json:"files,omitempty"` // path -> content to write
	Notes       map[string]string `json:"notes,omitempty"` // notes ref -> note text for the new commit
	Branch      string            `json:"branch"`
	Parent      string            `json:"parent,omitempty"` // any revision; default: branch head, else default-branch head
	Message     string            `json:"message,omitempty"`
	AuthorName  string            `json:"authorName,omitempty"`
	AuthorEmail string            `json:"authorEmail,omitempty"`
	Delete      []string          `json:"delete,omitempty"` // paths to remove
	Orphan      bool              `json:"orphan,omitempty"` // no parent, empty starting tree
	Force       bool              `json:"force,omitempty"`  // allow a non-fast-forward branch move
}

// CommitResponse reports a branch move.
type CommitResponse struct {
	SHA    string `json:"sha"`
	Before string `json:"before"` // previous branch SHA, zero SHA when the branch is new
}

// BranchRequest points a branch at a commit.
type BranchRequest struct {
	SHA   string `json:"sha"`
	Force bool   `json:"force,omitempty"`
}

// PullRequestInfo describes a pull request in provider-neutral terms.
type PullRequestInfo struct {
	CreatedAt             time.Time               `json:"createdAt"`
	UpdatedAt             time.Time               `json:"updatedAt"`
	ClosedAt              *time.Time              `json:"closedAt,omitempty"`
	MergedAt              *time.Time              `json:"mergedAt,omitempty"`
	CompletionRequestedAt *time.Time              `json:"completionRequestedAt,omitempty"`
	Provider              Provider                `json:"provider"`
	Repo                  string                  `json:"repo"`  // fullName
	State                 string                  `json:"state"` // "open" | "closed" | "merged"
	Title                 string                  `json:"title"`
	Body                  string                  `json:"body"`
	Source                string                  `json:"source"`
	Target                string                  `json:"target"`
	Author                string                  `json:"author"`
	HeadSHA               string                  `json:"headSHA"`
	BaseSHA               string                  `json:"baseSHA"`
	MergeCommitSHA        string                  `json:"mergeCommitSHA,omitempty"`
	SquashCommitSHA       string                  `json:"squashCommitSHA,omitempty"`
	PreviewMergeSHA       string                  `json:"previewMergeSHA,omitempty"`
	CompletionFailure     string                  `json:"completionFailure,omitempty"`
	Labels                []string                `json:"labels"` // never null
	Statuses              []PullRequestStatusInfo `json:"statuses,omitempty"`
	Iterations            int                     `json:"iterations,omitempty"`
	ID                    int64                   `json:"id"`
	RepoID                int64                   `json:"repoID"`
	Number                int                     `json:"number"`
	Conflicts             bool                    `json:"conflicts"`
	MergeabilityKnown     bool                    `json:"mergeabilityKnown"`
	CompletionQueued      bool                    `json:"completionQueued"`
	AsyncMergePending     bool                    `json:"asyncMergePending"`
	HiddenFromLists       bool                    `json:"hiddenFromLists"`
	Squashed              bool                    `json:"squashed"`
}

// PullRequestStatusInfo is an Azure DevOps pull request status.
type PullRequestStatusInfo struct {
	Context     string `json:"context"`
	Genre       string `json:"genre,omitempty"`
	State       string `json:"state"`
	IterationID int    `json:"iterationID,omitempty"`
}

// PullRequestAction is an out-of-band pull request action.
type PullRequestAction struct {
	Action  string   `json:"action"` // merge|close|reopen|set-labels|hide|show|complete-now|fail-completion|delete
	Message string   `json:"message,omitempty"`
	Labels  []string `json:"labels,omitempty"`
	Squash  bool     `json:"squash,omitempty"`
}

// CommitStatusInfo describes a commit status, build status or check run.
type CommitStatusInfo struct {
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	Repo        string    `json:"repo"`
	SHA         string    `json:"sha"`
	Context     string    `json:"context"`
	State       string    `json:"state"` // provider-native vocabulary
	Description string    `json:"description,omitempty"`
	TargetURL   string    `json:"targetURL,omitempty"`
	Status      string    `json:"status,omitempty"`     // GitHub check runs
	Conclusion  string    `json:"conclusion,omitempty"` // GitHub check runs
	ID          int64     `json:"id"`
	RepoID      int64     `json:"repoID"`
}

// ProtectionRequest sets the required status contexts of a branch.
type ProtectionRequest struct {
	RequiredStatuses []string `json:"requiredStatuses"` // empty removes protection
}

// adminError is an error with an admin API status code.
type adminError struct {
	msg    string
	status int
}

func (e *adminError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &adminError{msg: fmt.Sprintf(format, args...), status: http.StatusBadRequest}
}

var (
	errRepoNotFound = &adminError{msg: "repository not found", status: http.StatusNotFound}
	errPRNotFound   = &adminError{msg: "pull request not found", status: http.StatusNotFound}
)

var (
	nameSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	bbdcKeyRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
	farFuture     = time.Date(9999, time.December, 31, 0, 0, 0, 0, time.UTC)
)

// Info returns the listener addresses and the data directory.
func (s *Server) Info() ServerInfo {
	info := ServerInfo{Providers: map[Provider]ProviderInfo{}, DataDir: s.dataDir}
	for _, p := range AllProviders {
		info.Providers[p] = ProviderInfo{Address: s.Addr(p), Domain: s.Domain(p), BaseURL: s.baseURL(p)}
	}
	return info
}

// Reset deletes every repository, pull request, status, credential, app, webhook, delivery, fault and request
// record, and restores default behavior.
func (s *Server) Reset() error {
	s.mu.Lock()
	repos := s.reposSortedLocked()
	s.resetStateLocked()
	s.mu.Unlock()
	var errs []error
	for _, r := range repos {
		r.gitMu.Lock()
		if err := os.RemoveAll(r.dir); err != nil {
			errs = append(errs, err)
		}
		r.gitMu.Unlock()
	}
	for _, p := range AllProviders {
		if err := os.RemoveAll(filepath.Join(s.dataDir, string(p))); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// validateRepoRequest applies B10's validation.
func validateRepoRequest(req CreateRepoRequest) error {
	if !req.Provider.Valid() {
		return badRequest("unknown provider %q", req.Provider)
	}
	if req.Owner == "" || req.Name == "" {
		return badRequest("owner and name are required")
	}
	if req.Provider == AzureDevOps && req.Project == "" {
		return badRequest("project is required for Azure DevOps repositories")
	}
	for _, v := range []string{req.Owner, req.Project, req.Name} {
		if strings.Contains(v, "..") {
			return badRequest(`owner, project and name must not contain ".."`)
		}
	}
	ownerSegs := []string{req.Owner}
	if req.Provider == GitLab {
		ownerSegs = strings.Split(req.Owner, "/")
	}
	segs := append(ownerSegs, req.Name)
	if req.Project != "" {
		segs = append(segs, req.Project)
	}
	for _, seg := range segs {
		if !nameSegmentRe.MatchString(seg) {
			return badRequest("invalid name %q: use letters, digits, '.', '-' and '_'", seg)
		}
	}
	if req.Provider == BitbucketDataCenter && !bbdcKeyRe.MatchString(req.Owner) {
		return badRequest("invalid Bitbucket Data Center project key %q: it must start with a letter and contain only letters, digits and '_'", req.Owner)
	}
	return nil
}

// CreateRepo creates a bare repository (B10, B11).
func (s *Server) CreateRepo(_ context.Context, req CreateRepoRequest) (RepoInfo, error) {
	if err := validateRepoRequest(req); err != nil {
		return RepoInfo{}, err
	}
	if req.Provider != AzureDevOps {
		req.Project = ""
	}
	if req.DefaultBranch == "" {
		req.DefaultBranch = "main"
	}
	relParts := []string{string(req.Provider)}
	relParts = append(relParts, strings.Split(req.Owner, "/")...)
	if req.Project != "" {
		relParts = append(relParts, req.Project)
	}
	relParts = append(relParts, req.Name+".git")
	rel := strings.Join(relParts, "/")

	s.mu.Lock()
	if s.findRepoLocked(req.Provider, req.Owner, req.Project, req.Name) != nil {
		s.mu.Unlock()
		full := req.Owner
		if req.Project != "" {
			full += "/" + req.Project
		}
		return RepoInfo{}, badRequest("repository %s/%s already exists", full, req.Name)
	}
	r := &repo{
		createdAt:     s.now().UTC(),
		protection:    map[string][]string{},
		provider:      req.Provider,
		owner:         req.Owner,
		project:       req.Project,
		name:          req.Name,
		defaultBranch: req.DefaultBranch,
		dir:           filepath.Join(s.dataDir, filepath.FromSlash(rel)),
		rel:           rel,
		id:            s.newID(),
	}
	switch req.Provider {
	case AzureDevOps:
		r.uuid = uuid.NewString()
		key := strings.ToLower(req.Owner + "/" + req.Project)
		if _, ok := s.projUUIDs[key]; !ok {
			s.projUUIDs[key] = uuid.NewString()
		}
		r.projectUUID = s.projUUIDs[key]
	case BitbucketCloud:
		r.uuid = "{" + uuid.NewString() + "}"
	}
	s.repos[r.id] = r
	s.mu.Unlock()

	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	fail := func(err error) (RepoInfo, error) {
		s.mu.Lock()
		delete(s.repos, r.id)
		s.mu.Unlock()
		_ = os.RemoveAll(r.dir)
		return RepoInfo{}, err
	}
	_ = os.RemoveAll(r.dir)
	if err := s.initBareRepo(r.dir, r.defaultBranch); err != nil {
		return fail(fmt.Errorf("create repository: %w", err))
	}
	if req.Init {
		if _, err := s.commitLocked(r, CommitRequest{
			Branch: r.defaultBranch, Files: map[string]string{"README.md": "# " + r.name + "\n"}, Message: "Initial commit",
		}); err != nil {
			return fail(err)
		}
	}
	return s.repoInfo(r, s.branches(r.dir)), nil
}

// repoInfoByID returns a repository with its branches.
func (s *Server) repoInfoByID(id int64) (RepoInfo, error) {
	r := s.repoByID(id)
	if r == nil {
		return RepoInfo{}, errRepoNotFound
	}
	return s.repoInfo(r, s.branches(r.dir)), nil
}

// deleteRepo removes a repository, its PRs, statuses and directory.
func (s *Server) deleteRepo(id int64) error {
	s.mu.Lock()
	r := s.repos[id]
	if r == nil {
		s.mu.Unlock()
		return errRepoNotFound
	}
	delete(s.repos, id)
	for prID, pr := range s.prs {
		if pr.repo == r {
			delete(s.prs, prID)
		}
	}
	kept := s.statuses[:0]
	for _, cs := range s.statuses {
		if cs.repoID != id {
			kept = append(kept, cs)
		}
	}
	s.statuses = kept
	s.mu.Unlock()
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	return os.RemoveAll(r.dir)
}

// Commit creates a commit on a branch (B13).
func (s *Server) Commit(_ context.Context, repoID int64, req CommitRequest) (CommitResponse, error) {
	r := s.repoByID(repoID)
	if r == nil {
		return CommitResponse{}, errRepoNotFound
	}
	if req.Branch == "" {
		return CommitResponse{}, badRequest("branch is required")
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	return s.commitLocked(r, req)
}

// commitLocked is Commit for callers holding r.gitMu.
func (s *Server) commitLocked(r *repo, req CommitRequest) (CommitResponse, error) {
	if req.Branch == "" {
		return CommitResponse{}, badRequest("branch is required")
	}
	before := s.branchSHA(r.dir, req.Branch)
	parent := ""
	switch {
	case req.Orphan:
	case req.Parent != "":
		parent = s.resolveCommit(r.dir, req.Parent)
		if parent == "" {
			return CommitResponse{}, badRequest("parent %q not found", req.Parent)
		}
	case before != "":
		parent = before
	default:
		parent = s.branchSHA(r.dir, r.defaultBranch)
	}
	tree, err := s.buildTree(r.dir, parent, req.Files, req.Delete)
	if err != nil {
		return CommitResponse{}, badRequest("write tree: %v", err)
	}
	msg := req.Message
	if msg == "" {
		msg = "Update " + req.Branch
	}
	author := defaultAuthor
	if req.AuthorName != "" {
		author.name = req.AuthorName
	}
	if req.AuthorEmail != "" {
		author.email = req.AuthorEmail
	}
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	sha, err := s.commitTree(r.dir, tree, parents, msg, author, author)
	if err != nil {
		return CommitResponse{}, fmt.Errorf("commit: %w", err)
	}
	if before != "" && !req.Force && !s.isAncestor(r.dir, before, sha) {
		return CommitResponse{}, badRequest("commit %s does not descend from %s (set force to rewrite the branch)", sha, before)
	}
	refs := make([]string, 0, len(req.Notes))
	for ref := range req.Notes {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	for _, ref := range refs {
		if err := s.addNote(r.dir, ref, req.Notes[ref], sha); err != nil {
			return CommitResponse{}, badRequest("add note %s: %v", ref, err)
		}
	}
	return s.moveBranchLocked(r, req.Branch, sha, before)
}

// moveBranchLocked points a branch at sha and processes the change as a push by scmserver.
func (s *Server) moveBranchLocked(r *repo, branch, sha, before string) (CommitResponse, error) {
	old := before
	if old == "" {
		old = zeroSHA
	}
	if before != sha {
		if err := s.updateRef(r.dir, "refs/heads/"+branch, sha, old); err != nil {
			return CommitResponse{}, badRequest("update branch %s: %v", branch, err)
		}
		s.processRefChanges(r, []refChange{{ref: "refs/heads/" + branch, old: old, new: sha}}, defaultAuthor.name)
	}
	return CommitResponse{SHA: sha, Before: old}, nil
}

// SetBranch points a branch at an existing commit (B14).
func (s *Server) SetBranch(_ context.Context, repoID int64, branch string, req BranchRequest) (CommitResponse, error) {
	r := s.repoByID(repoID)
	if r == nil {
		return CommitResponse{}, errRepoNotFound
	}
	if branch == "" {
		return CommitResponse{}, badRequest("branch is required")
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	sha := s.resolveCommit(r.dir, req.SHA)
	if sha == "" {
		return CommitResponse{}, badRequest("commit %q not found", req.SHA)
	}
	before := s.branchSHA(r.dir, branch)
	if before != "" && !req.Force && !s.isAncestor(r.dir, before, sha) {
		return CommitResponse{}, badRequest("%s does not descend from %s (set force to rewrite the branch)", sha, before)
	}
	return s.moveBranchLocked(r, branch, sha, before)
}

// setProtection stores the required status contexts of a target branch.
func (s *Server) setProtection(repoID int64, branch string, contexts []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repos[repoID]
	if r == nil {
		return errRepoNotFound
	}
	if len(contexts) == 0 {
		delete(r.protection, branch)
		return nil
	}
	r.protection[branch] = append([]string{}, contexts...)
	return nil
}

// PullRequests returns the PRs of a repository (0 = all), oldest first.
func (s *Server) PullRequests(repoID int64) []PullRequestInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	prs := make([]*pullRequest, 0, len(s.prs))
	for _, pr := range s.prs {
		if repoID == 0 || pr.repo.id == repoID {
			prs = append(prs, pr)
		}
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].id < prs[j].id })
	out := make([]PullRequestInfo, 0, len(prs))
	for _, pr := range prs {
		out = append(out, s.prInfoLocked(pr))
	}
	return out
}

// CommitStatuses returns the statuses of a repository (0 = all) at sha ("" = all).
func (s *Server) CommitStatuses(repoID int64, sha string) []CommitStatusInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.statusesLocked(repoID, sha)
	out := make([]CommitStatusInfo, 0, len(list))
	for _, cs := range list {
		out = append(out, s.statusInfoLocked(cs))
	}
	return out
}

// adminPR returns a repository's PR by number.
func (s *Server) adminPR(repoID int64, number int) (*pullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repos[repoID]
	if r == nil {
		return nil, errRepoNotFound
	}
	pr := s.prByNumberLocked(r, number)
	if pr == nil {
		return nil, errPRNotFound
	}
	return pr, nil
}

func (s *Server) prInfo(pr *pullRequest) PullRequestInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prInfoLocked(pr)
}

func conflictErr(msg string) error { return &adminError{msg: msg, status: http.StatusConflict} }

// closePR closes an open PR and emits the closed webhook.
func (s *Server) closePR(pr *pullRequest, actor string) error {
	s.mu.Lock()
	if pr.state != stateOpen {
		s.mu.Unlock()
		return errNotOpen
	}
	now := s.now()
	pr.state = stateClosed
	pr.closedAt = timePtr(now)
	pr.updatedAt = now
	pr.version++
	pr.completion = nil
	pr.completionRequestedAt = nil
	pr.asyncMerge = nil
	s.mu.Unlock()
	s.emitPREvent(pr, "closed", actor)
	return nil
}

// errOnlyClosedReopen is returned when reopening a PR that is not closed.
var errOnlyClosedReopen = errors.New("only closed pull requests can be reopened")

// reopenPR reopens a closed PR, refreshes it and emits the reopened webhook.
func (s *Server) reopenPR(pr *pullRequest, actor string) error {
	s.mu.Lock()
	if pr.state != stateClosed {
		s.mu.Unlock()
		return errOnlyClosedReopen
	}
	if other := s.openPRForLocked(pr.repo, pr.source, pr.target); other != nil {
		s.mu.Unlock()
		return fmt.Errorf("another open pull request already exists for %s into %s", pr.source, pr.target)
	}
	pr.state = stateOpen
	pr.closedAt = nil
	pr.updatedAt = s.now()
	pr.version++
	s.mu.Unlock()
	s.refresh(pr)
	s.emitPREvent(pr, "reopened", actor)
	return nil
}

// prAction runs an admin PR action (B17). It returns nil info for delete.
func (s *Server) prAction(repoID int64, number int, act PullRequestAction) (*PullRequestInfo, error) {
	pr, err := s.adminPR(repoID, number)
	if err != nil {
		return nil, err
	}
	const actor = "admin"
	switch act.Action {
	case "merge":
		s.mu.Lock()
		mergeMsg, squashMsg := defaultMergeMessages(pr, act.Message)
		s.mu.Unlock()
		if err := s.landMerge(pr, mergeOptions{author: actor, mergeMsg: mergeMsg, squashMsg: squashMsg, squash: act.Squash}); err != nil {
			return nil, conflictErr(err.Error())
		}
	case "close":
		if err := s.closePR(pr, actor); err != nil {
			return nil, conflictErr(err.Error())
		}
	case "reopen":
		if err := s.reopenPR(pr, actor); err != nil {
			return nil, conflictErr(err.Error())
		}
	case "set-labels":
		s.mu.Lock()
		pr.labels = append([]string{}, act.Labels...)
		pr.updatedAt = s.now()
		s.mu.Unlock()
	case "hide":
		s.mu.Lock()
		pr.hiddenUntil = farFuture
		s.mu.Unlock()
	case "show":
		s.mu.Lock()
		pr.hiddenUntil = time.Time{}
		s.mu.Unlock()
	case "complete-now":
		s.mu.Lock()
		queued := pr.completion != nil
		s.mu.Unlock()
		if !queued {
			return nil, conflictErr("no completion is queued")
		}
		s.landCompletion(pr)
	case "fail-completion":
		msg := act.Message
		if msg == "" {
			msg = "The merge failed."
		}
		s.mu.Lock()
		if pr.completion == nil {
			s.mu.Unlock()
			return nil, conflictErr("no completion is queued")
		}
		pr.completion = nil
		pr.completionFailure = msg
		pr.updatedAt = s.now()
		s.mu.Unlock()
	case "delete":
		s.mu.Lock()
		delete(s.prs, pr.id)
		s.mu.Unlock()
		return nil, nil
	default:
		return nil, badRequest("unknown action %q", act.Action)
	}
	info := s.prInfo(pr)
	return &info, nil
}

// ---- admin HTTP API (B16) ----

func writeAdminError(w http.ResponseWriter, err error) {
	var ae *adminError
	if errors.As(err, &ae) {
		writeJSON(w, ae.status, obj{"error": ae.msg})
		return
	}
	writeJSON(w, http.StatusInternalServerError, obj{"error": err.Error()})
}

func adminMsg(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, obj{"error": msg})
}

// decodeAdmin decodes a JSON body; on failure it answers 400 and returns false.
func decodeAdmin(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := decodeJSON(r, v); err != nil {
		adminMsg(w, http.StatusBadRequest, "decode request: "+err.Error())
		return false
	}
	return true
}

func adminRepoID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		adminMsg(w, http.StatusBadRequest, "invalid repository ID")
		return 0, false
	}
	return id, true
}

func queryRepoID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v := r.URL.Query().Get("repo")
	if v == "" {
		return 0, true
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		adminMsg(w, http.StatusBadRequest, "invalid repository ID")
		return 0, false
	}
	return id, true
}

// adminHandler serves the admin API.
func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, obj{"status": "ok"})
	})
	mux.HandleFunc("GET /ca.pem", func(w http.ResponseWriter, _ *http.Request) {
		if len(s.caPEM) == 0 {
			writeText(w, http.StatusNotFound, "CA not known")
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Header().Set("Content-Length", strconv.Itoa(len(s.caPEM)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.caPEM)
	})
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Info())
	})
	mux.HandleFunc("POST /api/reset", func(w http.ResponseWriter, _ *http.Request) {
		if err := s.Reset(); err != nil {
			writeAdminError(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/credentials", func(w http.ResponseWriter, r *http.Request) {
		var c Credential
		if !decodeAdmin(w, r, &c) {
			return
		}
		if err := s.AddCredential(c); err != nil {
			adminMsg(w, http.StatusBadRequest, err.Error())
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/github/apps", func(w http.ResponseWriter, r *http.Request) {
		var req RegisterGitHubAppRequest
		if !decodeAdmin(w, r, &req) {
			return
		}
		if err := s.RegisterGitHubApp(req); err != nil {
			adminMsg(w, http.StatusBadRequest, err.Error())
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/repos", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		repos := s.reposSortedLocked()
		s.mu.Unlock()
		out := make([]RepoInfo, 0, len(repos))
		for _, r := range repos {
			out = append(out, s.repoInfo(r, s.branches(r.dir)))
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /api/repos", func(w http.ResponseWriter, r *http.Request) {
		var req CreateRepoRequest
		if !decodeAdmin(w, r, &req) {
			return
		}
		info, err := s.CreateRepo(r.Context(), req)
		if err != nil {
			writeAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, info)
	})
	mux.HandleFunc("GET /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		info, err := s.repoInfoByID(id)
		if err != nil {
			writeAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("DELETE /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		if err := s.deleteRepo(id); err != nil {
			writeAdminError(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/repos/{id}/commits", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req CommitRequest
		if !decodeAdmin(w, r, &req) {
			return
		}
		resp, err := s.Commit(r.Context(), id, req)
		if err != nil {
			writeAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, resp)
	})
	mux.HandleFunc("PUT /api/repos/{id}/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req BranchRequest
		if !decodeAdmin(w, r, &req) {
			return
		}
		resp, err := s.SetBranch(r.Context(), id, r.PathValue("branch"), req)
		if err != nil {
			writeAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("PUT /api/repos/{id}/protection/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req ProtectionRequest
		if !decodeAdmin(w, r, &req) {
			return
		}
		if err := s.setProtection(id, r.PathValue("branch"), req.RequiredStatuses); err != nil {
			writeAdminError(w, err)
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/repos/{id}/pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			adminMsg(w, http.StatusBadRequest, "invalid pull request number")
			return
		}
		pr, err := s.adminPR(id, n)
		if err != nil {
			writeAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.prInfo(pr))
	})
	mux.HandleFunc("POST /api/repos/{id}/pulls/{number}/actions", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			adminMsg(w, http.StatusBadRequest, "invalid pull request number")
			return
		}
		var act PullRequestAction
		if !decodeAdmin(w, r, &act) {
			return
		}
		info, err := s.prAction(id, n, act)
		if err != nil {
			writeAdminError(w, err)
			return
		}
		if info == nil {
			writeEmpty(w, http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		id, ok := queryRepoID(w, r)
		if !ok {
			return
		}
		state := r.URL.Query().Get("state")
		out := []PullRequestInfo{}
		for _, pr := range s.PullRequests(id) {
			if state == "" || pr.State == state {
				out = append(out, pr)
			}
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /api/statuses", func(w http.ResponseWriter, r *http.Request) {
		id, ok := queryRepoID(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, s.CommitStatuses(id, r.URL.Query().Get("sha")))
	})
	mux.HandleFunc("GET /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Requests())
	})
	mux.HandleFunc("DELETE /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		s.clearRequests()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/behavior", func(w http.ResponseWriter, _ *http.Request) {
		out := map[Provider]Behavior{}
		for _, p := range AllProviders {
			out[p] = s.Behavior(p)
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("PUT /api/behavior/{provider}", func(w http.ResponseWriter, r *http.Request) {
		p := Provider(r.PathValue("provider"))
		if !p.Valid() {
			adminMsg(w, http.StatusNotFound, fmt.Sprintf("unknown provider %q", p))
			return
		}
		data, err := readBody(r)
		if err != nil {
			adminMsg(w, http.StatusBadRequest, "decode request: "+err.Error())
			return
		}
		b, err := decodeBehaviorOnto(s.Behavior(p), data)
		if err != nil {
			adminMsg(w, http.StatusBadRequest, "decode request: "+err.Error())
			return
		}
		s.SetBehavior(p, b)
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/behavior", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.resetBehaviorLocked()
		s.mu.Unlock()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/faults", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Faults())
	})
	mux.HandleFunc("POST /api/faults", func(w http.ResponseWriter, r *http.Request) {
		var rule FaultRule
		if !decodeAdmin(w, r, &rule) {
			return
		}
		out, err := s.AddFault(rule)
		if err != nil {
			adminMsg(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, out)
	})
	mux.HandleFunc("DELETE /api/faults", func(w http.ResponseWriter, _ *http.Request) {
		s.ClearFaults()
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/faults/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || !s.deleteFault(id) {
			adminMsg(w, http.StatusNotFound, "fault not found")
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/webhooks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.webhookList())
	})
	mux.HandleFunc("POST /api/webhooks", func(w http.ResponseWriter, r *http.Request) {
		var sub WebhookSubscription
		if !decodeAdmin(w, r, &sub) {
			return
		}
		if !sub.Provider.Valid() || sub.URL == "" {
			adminMsg(w, http.StatusBadRequest, "a valid provider and url are required")
			return
		}
		writeJSON(w, http.StatusCreated, s.AddWebhook(sub))
	})
	mux.HandleFunc("GET /api/webhooks/deliveries", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.WebhookDeliveries())
	})
	mux.HandleFunc("DELETE /api/webhooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || !s.deleteWebhook(id) {
			adminMsg(w, http.StatusNotFound, "webhook not found")
			return
		}
		writeEmpty(w, http.StatusNoContent)
	})
	return mux
}
