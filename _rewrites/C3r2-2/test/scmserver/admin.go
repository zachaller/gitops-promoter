package scmserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	DefaultBranch string   `json:"defaultBranch,omitempty"` // default "main" (forks: the parent's default branch)
	Init          bool     `json:"init,omitempty"`          // create an initial commit on the default branch; not with ForkOf
	ForkOf        int64    `json:"forkOf,omitempty"`        // ID of the GitHub repository to fork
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
	ForkOf        int64             `json:"forkOf,omitempty"`   // parent repository ID, 0 when not a fork
	Archived      bool              `json:"archived,omitempty"` // B-ARCH
}

// CommitRequest writes a commit onto a branch.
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

// CommitResponse is the result of a commit or branch move.
type CommitResponse struct {
	SHA    string `json:"sha"`
	Before string `json:"before"` // previous branch SHA, zero SHA when the branch is new
}

// BranchRequest points a branch at a commit.
type BranchRequest struct {
	SHA   string `json:"sha"`
	Force bool   `json:"force,omitempty"`
}

// PullRequestInfo describes a pull request.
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

// PullRequestStatusInfo describes an Azure DevOps pull request status.
type PullRequestStatusInfo struct {
	Context     string `json:"context"`
	Genre       string `json:"genre,omitempty"`
	State       string `json:"state"`
	IterationID int    `json:"iterationID,omitempty"`
}

// PullRequestAction changes a pull request out of band.
type PullRequestAction struct {
	Action  string   `json:"action"` // merge|close|reopen|set-labels|hide|show|complete-now|fail-completion|delete
	Message string   `json:"message,omitempty"`
	Labels  []string `json:"labels,omitempty"`
	Squash  bool     `json:"squash,omitempty"`
}

// CommitStatusInfo describes a commit status.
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

// ProtectionRequest sets a branch's required status contexts.
type ProtectionRequest struct {
	RequiredStatuses []string `json:"requiredStatuses"` // empty removes protection
}

// ArchiveRequest archives or unarchives a repository (B-ARCH).
type ArchiveRequest struct {
	Archived bool `json:"archived"`
}

// statusError carries an admin HTTP status.
type statusError struct {
	err    error
	status int
}

func (e *statusError) Error() string { return e.err.Error() }
func (e *statusError) Unwrap() error { return e.err }

func badRequest(format string, args ...any) error {
	return &statusError{status: http.StatusBadRequest, err: fmt.Errorf(format, args...)}
}

func conflictErr(err error) error {
	return &statusError{status: http.StatusConflict, err: err}
}

// errStatus maps an error to its admin HTTP status.
func errStatus(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.status
	}
	if errors.Is(err, errNotFound) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

// Info describes every provider listener and the data directory.
func (s *Server) Info() ServerInfo {
	info := ServerInfo{Providers: map[Provider]ProviderInfo{}, DataDir: s.dataDir}
	for _, p := range AllProviders {
		info.Providers[p] = ProviderInfo{Address: s.Addr(p), Domain: s.Domain(p), BaseURL: s.publicBaseURL(p)}
	}
	return info
}

// Reset deletes every repository, pull request, status, credential, app, webhook, delivery, fault and request
// record, and restores default behavior.
func (s *Server) Reset() error {
	s.mu.Lock()
	var repos []*repo
	for _, r := range s.repos {
		repos = append(repos, r)
	}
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
	return errors.Join(errs...)
}

var (
	nameSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	bbdcKeyRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
)

// validateRepoRequest implements the name checks of B10.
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
	if strings.Contains(req.Owner, "..") || strings.Contains(req.Project, "..") || strings.Contains(req.Name, "..") {
		return badRequest(`owner, project and name must not contain ".."`)
	}
	check := func(v string, allowSlash bool) error {
		segs := []string{v}
		if allowSlash {
			segs = strings.Split(v, "/")
		}
		for _, seg := range segs {
			if !nameSegmentRe.MatchString(seg) {
				return badRequest("invalid name %q: use letters, digits, '.', '-' and '_'", v)
			}
		}
		return nil
	}
	if err := check(req.Owner, req.Provider == GitLab); err != nil {
		return err
	}
	if req.Project != "" {
		if err := check(req.Project, false); err != nil {
			return err
		}
	}
	if err := check(req.Name, false); err != nil {
		return err
	}
	if req.Provider == BitbucketDataCenter && !bbdcKeyRe.MatchString(req.Owner) {
		return badRequest("invalid Bitbucket Data Center project key %q: it must start with a letter and contain only letters, digits and '_'", req.Owner)
	}
	return nil
}

// CreateRepo creates a repository (B10–B12).
func (s *Server) CreateRepo(_ context.Context, req CreateRepoRequest) (RepoInfo, error) {
	if err := validateRepoRequest(req); err != nil {
		return RepoInfo{}, err
	}
	if req.ForkOf != 0 && req.Provider != GitHub {
		return RepoInfo{}, badRequest("only GitHub repositories can be forked")
	}
	if req.ForkOf != 0 && req.Init {
		return RepoInfo{}, badRequest("init cannot be combined with forkOf: a fork copies its parent's branches")
	}
	if req.Provider != AzureDevOps {
		req.Project = ""
	}

	s.mu.Lock()
	var parent *repo
	if req.ForkOf != 0 {
		p, ok := s.repos[req.ForkOf]
		if !ok || p.deleted || p.provider != GitHub {
			s.mu.Unlock()
			return RepoInfo{}, &statusError{status: http.StatusBadRequest, err: fmt.Errorf("fork parent %d: %w", req.ForkOf, errNotFound)}
		}
		parent = p
	}
	if s.findRepoLocked(req.Provider, req.Owner, req.Project, req.Name) != nil {
		s.mu.Unlock()
		return RepoInfo{}, badRequest("repository %s/%s already exists", req.Owner, req.Name)
	}
	defaultBranch := req.DefaultBranch
	if defaultBranch == "" {
		if parent != nil {
			defaultBranch = parent.defaultBranch
		} else {
			defaultBranch = "main"
		}
	}
	rel := filepath.Join(string(req.Provider), filepath.FromSlash(req.Owner))
	if req.Project != "" {
		rel = filepath.Join(rel, req.Project)
	}
	rel = filepath.Join(rel, req.Name+".git")
	r := &repo{
		id:            s.nextIDLocked(),
		createdAt:     s.now(),
		provider:      req.Provider,
		owner:         req.Owner,
		project:       req.Project,
		name:          req.Name,
		defaultBranch: defaultBranch,
		gitMu:         &sync.Mutex{},
		parent:        parent,
		protection:    map[string][]string{},
		dir:           filepath.Join(s.dataDir, rel),
		relDir:        filepath.ToSlash(rel),
	}
	switch req.Provider {
	case AzureDevOps:
		r.uuid = uuid.NewString()
		key := strings.ToLower(req.Owner) + "/" + strings.ToLower(req.Project)
		pu, ok := s.projectUUIDs[key]
		if !ok {
			pu = uuid.NewString()
			s.projectUUIDs[key] = pu
		}
		r.projectUUID = pu
	case BitbucketCloud:
		r.uuid = "{" + uuid.NewString() + "}"
	default:
	}
	s.repos[r.id] = r
	var parentDir string
	if parent != nil {
		parentDir = parent.dir
	}
	s.mu.Unlock()

	fail := func(err error) (RepoInfo, error) {
		s.mu.Lock()
		delete(s.repos, r.id)
		s.mu.Unlock()
		_ = os.RemoveAll(r.dir)
		return RepoInfo{}, err
	}

	r.gitMu.Lock()
	_ = os.RemoveAll(r.dir)
	err := s.initBareRepo(r.dir, defaultBranch)
	if err == nil && parentDir != "" {
		_, err = s.runGit(r.dir, nil, nil, "fetch", "--quiet", "--no-tags", parentDir, "+refs/heads/*:refs/heads/*")
	}
	if err == nil && req.Init {
		_, err = s.writeCommit(r, CommitRequest{
			Branch:  defaultBranch,
			Files:   map[string]string{"README.md": "# " + req.Name + "\n"},
			Message: "Initial commit",
		})
	}
	r.gitMu.Unlock()
	if err != nil {
		return fail(err)
	}
	return s.repoInfo(r.id, true)
}

// repoInfo returns a repository's admin representation, optionally with its branches.
func (s *Server) repoInfo(id int64, branches bool) (RepoInfo, error) {
	s.mu.Lock()
	r, err := s.repoByIDLocked(id)
	if err != nil {
		s.mu.Unlock()
		return RepoInfo{}, err
	}
	info := RepoInfo{
		CreatedAt:     r.createdAt,
		Provider:      r.provider,
		Owner:         r.owner,
		Project:       r.project,
		Name:          r.name,
		FullName:      r.fullName(),
		DefaultBranch: r.defaultBranch,
		UUID:          r.uuid,
		ProjectUUID:   r.projectUUID,
		ID:            r.id,
		Archived:      r.archived,
	}
	if r.parent != nil {
		info.ForkOf = r.parent.id
	}
	dir := r.dir
	s.mu.Unlock()
	info.CloneURL = cloneURL(r, s.publicBaseURL(r.provider))
	if branches {
		if b := s.listBranches(dir); len(b) > 0 {
			info.Branches = b
		}
	}
	return info, nil
}

// cloneURL returns a repository's clone URL on base (B12).
func cloneURL(r *repo, base string) string {
	switch r.provider {
	case AzureDevOps:
		return base + "/" + r.owner + "/" + r.project + "/_git/" + r.name
	case BitbucketDataCenter:
		return base + "/scm/" + r.owner + "/" + r.name + ".git"
	default:
		return base + "/" + r.owner + "/" + r.name + ".git"
	}
}

// listRepoInfos returns every repository ordered by ID.
func (s *Server) listRepoInfos() []RepoInfo {
	s.mu.Lock()
	var ids []int64
	for _, r := range s.sortedReposLocked() {
		ids = append(ids, r.id)
	}
	s.mu.Unlock()
	out := []RepoInfo{}
	for _, id := range ids {
		if info, err := s.repoInfo(id, false); err == nil {
			out = append(out, info)
		}
	}
	return out
}

// writeCommit writes a commit (B13) without processing the ref change. Caller holds r.gitMu.
func (s *Server) writeCommit(r *repo, req CommitRequest) (CommitResponse, error) {
	if req.Branch == "" {
		return CommitResponse{}, badRequest("branch is required")
	}
	before, exists := s.branchSHA(r.dir, req.Branch)
	var parent string
	switch {
	case req.Orphan:
	case req.Parent != "":
		sha, ok := s.resolveCommit(r.dir, req.Parent)
		if !ok {
			return CommitResponse{}, badRequest("parent %q: commit not found", req.Parent)
		}
		parent = sha
	case exists:
		parent = before
	default:
		s.mu.Lock()
		def := r.defaultBranch
		s.mu.Unlock()
		if sha, ok := s.branchSHA(r.dir, def); ok {
			parent = sha
		}
	}
	tree, err := s.writeTree(r.dir, parent, req.Files, req.Delete)
	if err != nil {
		return CommitResponse{}, err
	}
	author := defaultIdent()
	if req.AuthorName != "" {
		author.name = req.AuthorName
	}
	if req.AuthorEmail != "" {
		author.email = req.AuthorEmail
	}
	author.when = s.now()
	msg := req.Message
	if msg == "" {
		msg = "Update " + req.Branch
	}
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	sha, err := s.commitTree(r.dir, tree, parents, msg, author, author)
	if err != nil {
		return CommitResponse{}, err
	}
	if exists && !req.Force && !s.isAncestor(r.dir, before, sha) {
		return CommitResponse{}, badRequest("commit %s does not descend from %s (set force to rewrite the branch)", sha, before)
	}
	refs := make([]string, 0, len(req.Notes))
	for ref := range req.Notes {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	for _, ref := range refs {
		if err := s.addNote(r.dir, ref, req.Notes[ref], sha, author); err != nil {
			return CommitResponse{}, err
		}
	}
	old := before
	if !exists {
		old = zeroSHA
	}
	if err := s.updateRef(r.dir, "refs/heads/"+req.Branch, sha, old); err != nil {
		return CommitResponse{}, err
	}
	return CommitResponse{SHA: sha, Before: old}, nil
}

// Commit writes a commit onto a branch and processes it as a push (B13).
func (s *Server) Commit(_ context.Context, repoID int64, req CommitRequest) (CommitResponse, error) {
	if req.Branch == "" {
		return CommitResponse{}, badRequest("branch is required")
	}
	r, err := s.repoByID(repoID)
	if err != nil {
		return CommitResponse{}, err
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	resp, err := s.writeCommit(r, req)
	if err != nil {
		return CommitResponse{}, err
	}
	s.processRefChangesGitHeld(r, []refChange{{ref: "refs/heads/" + req.Branch, before: resp.Before, after: resp.SHA}}, "scmserver")
	return resp, nil
}

// SetBranch points a branch at an existing commit and processes it as a push (B14).
func (s *Server) SetBranch(_ context.Context, repoID int64, branch string, req BranchRequest) (CommitResponse, error) {
	if branch == "" {
		return CommitResponse{}, badRequest("branch is required")
	}
	r, err := s.repoByID(repoID)
	if err != nil {
		return CommitResponse{}, err
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	sha, ok := s.resolveCommit(r.dir, req.SHA)
	if !ok {
		return CommitResponse{}, badRequest("commit %q not found", req.SHA)
	}
	before, exists := s.branchSHA(r.dir, branch)
	if !exists {
		before = zeroSHA
	}
	if exists && !req.Force && !s.isAncestor(r.dir, before, sha) {
		return CommitResponse{}, badRequest("%s does not descend from %s (set force to rewrite the branch)", sha, before)
	}
	if before == sha {
		return CommitResponse{SHA: sha, Before: before}, nil
	}
	if err := s.updateRef(r.dir, "refs/heads/"+branch, sha, before); err != nil {
		return CommitResponse{}, err
	}
	s.processRefChangesGitHeld(r, []refChange{{ref: "refs/heads/" + branch, before: before, after: sha}}, "scmserver")
	return CommitResponse{SHA: sha, Before: before}, nil
}

// deleteRepo removes a repository, its pull requests, statuses and directory, and re-parents its forks.
func (s *Server) deleteRepo(id int64) error {
	s.mu.Lock()
	r, err := s.repoByIDLocked(id)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	r.deleted = true
	delete(s.repos, id)
	for pid, pr := range s.prs {
		if pr.repoID == id {
			delete(s.prs, pid)
		}
	}
	kept := s.statuses[:0]
	for _, cs := range s.statuses {
		if cs.repoID != id {
			kept = append(kept, cs)
		}
	}
	s.statuses = kept
	for _, other := range s.repos {
		if other.parent == r {
			other.parent = r.parent
		}
	}
	s.mu.Unlock()
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	return os.RemoveAll(r.dir)
}

// setProtection stores (or clears) a branch's required status contexts.
func (s *Server) setProtection(id int64, branch string, contexts []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.repoByIDLocked(id)
	if err != nil {
		return err
	}
	if len(contexts) == 0 {
		delete(r.protection, branch)
		return nil
	}
	r.protection[branch] = append([]string(nil), contexts...)
	return nil
}

// setArchived sets or clears a repository's archived flag (B-ARCH1).
func (s *Server) setArchived(id int64, archived bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.repoByIDLocked(id)
	if err != nil {
		return err
	}
	switch r.provider {
	case GitHub, GitLab, Gitea, Forgejo, BitbucketDataCenter:
	default:
		return badRequest("archiving is not modelled for %s", r.provider)
	}
	if archived && r.provider == BitbucketDataCenter {
		for _, pr := range s.prsOfRepoLocked(r.id) {
			if pr.state == stateOpen {
				return conflictErr(errors.New("cannot archive repository because it has open pull requests"))
			}
		}
	}
	r.archived = archived
	return nil
}

// adminPR returns a repository and its pull request ID by number.
func (s *Server) adminPR(repoID int64, number int) (*repo, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.repoByIDLocked(repoID)
	if err != nil {
		return nil, 0, err
	}
	pr := s.prByNumberLocked(repoID, number)
	if pr == nil {
		return nil, 0, fmt.Errorf("pull request %d: %w", number, errNotFound)
	}
	return r, pr.id, nil
}

// prInfo returns the admin representation of a pull request.
func (s *Server) prInfo(prID int64) (PullRequestInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr := s.prs[prID]
	if pr == nil {
		return PullRequestInfo{}, fmt.Errorf("pull request: %w", errNotFound)
	}
	return s.prInfoLocked(pr), nil
}

// prAction applies an out-of-band pull request action (B17). It returns (info, deleted, error).
func (s *Server) prAction(repoID int64, number int, a PullRequestAction) (PullRequestInfo, bool, error) {
	r, id, err := s.adminPR(repoID, number)
	if err != nil {
		return PullRequestInfo{}, false, err
	}
	switch a.Action {
	case "merge":
		if _, err := s.landMerge(r, id, mergeOpts{author: "admin", squash: a.Squash, override: a.Message}); err != nil {
			return PullRequestInfo{}, false, conflictErr(err)
		}
	case "close":
		if err := s.closePR(r, id, "admin"); err != nil {
			return PullRequestInfo{}, false, conflictErr(err)
		}
	case "reopen":
		if err := s.reopenPR(r, id, "admin"); err != nil {
			return PullRequestInfo{}, false, conflictErr(err)
		}
	case "set-labels":
		s.mu.Lock()
		if pr := s.prs[id]; pr != nil {
			pr.labels = append([]string{}, a.Labels...)
			pr.updatedAt = s.now()
		}
		s.mu.Unlock()
	case "hide":
		s.mu.Lock()
		if pr := s.prs[id]; pr != nil {
			pr.hiddenUntil = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		s.mu.Unlock()
	case "show":
		s.mu.Lock()
		if pr := s.prs[id]; pr != nil {
			pr.hiddenUntil = time.Time{}
		}
		s.mu.Unlock()
	case "complete-now":
		if err := s.landCompletion(id); err != nil {
			return PullRequestInfo{}, false, conflictErr(err)
		}
	case "fail-completion":
		msg := a.Message
		if msg == "" {
			msg = "The merge failed."
		}
		if !s.failCompletion(id, nil, msg) {
			return PullRequestInfo{}, false, conflictErr(errNoCompletion)
		}
	case "delete":
		s.mu.Lock()
		pr := s.prs[id]
		delete(s.prs, id)
		s.mu.Unlock()
		if pr != nil {
			r.gitMu.Lock()
			s.deleteRef(r.dir, pullHeadRef(r.provider, pr.number))
			s.deleteRef(r.dir, pullMergeRef(r.provider, pr.number))
			r.gitMu.Unlock()
		}
		return PullRequestInfo{}, true, nil
	default:
		return PullRequestInfo{}, false, badRequest("unknown action %q", a.Action)
	}
	info, err := s.prInfo(id)
	return info, false, err
}

// ---- admin HTTP API (B16) ----

func adminJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func adminError(w http.ResponseWriter, status int, msg string) {
	adminJSON(w, status, map[string]string{"error": msg})
}

func adminErr(w http.ResponseWriter, err error) {
	adminError(w, errStatus(err), err.Error())
}

func adminDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := readBody(r)
	if err == nil && len(strings.TrimSpace(string(b))) > 0 {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		adminError(w, http.StatusBadRequest, "decode request: "+err.Error())
		return false
	}
	return true
}

func adminRepoID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		adminError(w, http.StatusBadRequest, "invalid repository ID")
		return 0, false
	}
	return id, true
}

// adminHandler returns the admin API handler.
func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /ca.pem", func(w http.ResponseWriter, _ *http.Request) {
		ca := s.CAPEM()
		if len(ca) == 0 {
			adminError(w, http.StatusNotFound, "CA not known")
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(ca)
	})
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.Info())
	})
	mux.HandleFunc("POST /api/reset", func(w http.ResponseWriter, _ *http.Request) {
		if err := s.Reset(); err != nil {
			adminErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/credentials", func(w http.ResponseWriter, r *http.Request) {
		var c Credential
		if !adminDecode(w, r, &c) {
			return
		}
		if err := s.AddCredential(c); err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/github/apps", func(w http.ResponseWriter, r *http.Request) {
		var req RegisterGitHubAppRequest
		if !adminDecode(w, r, &req) {
			return
		}
		if err := s.RegisterGitHubApp(req); err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/repos", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.listRepoInfos())
	})
	mux.HandleFunc("POST /api/repos", func(w http.ResponseWriter, r *http.Request) {
		var req CreateRepoRequest
		if !adminDecode(w, r, &req) {
			return
		}
		info, err := s.CreateRepo(r.Context(), req)
		if err != nil {
			status := errStatus(err)
			if status == http.StatusInternalServerError || status == http.StatusNotFound {
				status = http.StatusBadRequest
			}
			adminError(w, status, err.Error())
			return
		}
		adminJSON(w, http.StatusCreated, info)
	})
	mux.HandleFunc("GET /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		info, err := s.repoInfo(id, true)
		if err != nil {
			adminErr(w, err)
			return
		}
		adminJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("DELETE /api/repos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		if err := s.deleteRepo(id); err != nil {
			adminErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/repos/{id}/commits", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req CommitRequest
		if !adminDecode(w, r, &req) {
			return
		}
		resp, err := s.Commit(r.Context(), id, req)
		if err != nil {
			adminErr(w, err)
			return
		}
		adminJSON(w, http.StatusCreated, resp)
	})
	mux.HandleFunc("PUT /api/repos/{id}/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req BranchRequest
		if !adminDecode(w, r, &req) {
			return
		}
		resp, err := s.SetBranch(r.Context(), id, r.PathValue("branch"), req)
		if err != nil {
			adminErr(w, err)
			return
		}
		adminJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("PUT /api/repos/{id}/protection/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req ProtectionRequest
		if !adminDecode(w, r, &req) {
			return
		}
		if err := s.setProtection(id, r.PathValue("branch"), req.RequiredStatuses); err != nil {
			adminErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/repos/{id}/archived", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		var req ArchiveRequest
		if !adminDecode(w, r, &req) {
			return
		}
		if err := s.setArchived(id, req.Archived); err != nil {
			adminErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/repos/{id}/pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			adminError(w, http.StatusBadRequest, "invalid pull request number")
			return
		}
		_, prID, err := s.adminPR(id, n)
		if err != nil {
			adminErr(w, err)
			return
		}
		info, err := s.prInfo(prID)
		if err != nil {
			adminErr(w, err)
			return
		}
		adminJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("POST /api/repos/{id}/pulls/{number}/actions", func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminRepoID(w, r)
		if !ok {
			return
		}
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			adminError(w, http.StatusBadRequest, "invalid pull request number")
			return
		}
		var a PullRequestAction
		if !adminDecode(w, r, &a) {
			return
		}
		info, deleted, err := s.prAction(id, n, a)
		if err != nil {
			adminErr(w, err)
			return
		}
		if deleted {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		adminJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var repoID int64
		if v := q.Get("repo"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				adminError(w, http.StatusBadRequest, "invalid repository ID")
				return
			}
			repoID = id
		}
		state := q.Get("state")
		out := []PullRequestInfo{}
		for _, pr := range s.PullRequests(repoID) {
			if state == "" || pr.State == state {
				out = append(out, pr)
			}
		}
		adminJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /api/statuses", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var repoID int64
		if v := q.Get("repo"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				adminError(w, http.StatusBadRequest, "invalid repository ID")
				return
			}
			repoID = id
		}
		adminJSON(w, http.StatusOK, s.CommitStatuses(repoID, q.Get("sha")))
	})
	mux.HandleFunc("GET /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		out := s.Requests()
		if out == nil {
			out = []RequestRecord{}
		}
		adminJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("DELETE /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		s.clearRequests()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/behavior", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.behaviors())
	})
	mux.HandleFunc("PUT /api/behavior/{provider}", func(w http.ResponseWriter, r *http.Request) {
		p := Provider(r.PathValue("provider"))
		if !p.Valid() {
			adminError(w, http.StatusNotFound, fmt.Sprintf("unknown provider %q", p))
			return
		}
		b, err := readBody(r)
		if err != nil {
			adminError(w, http.StatusBadRequest, "decode request: "+err.Error())
			return
		}
		if err := s.patchBehavior(p, b); err != nil {
			adminError(w, http.StatusBadRequest, "decode request: "+err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/behavior", func(w http.ResponseWriter, _ *http.Request) {
		s.resetBehavior()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/faults", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.listFaults())
	})
	mux.HandleFunc("POST /api/faults", func(w http.ResponseWriter, r *http.Request) {
		var rule FaultRule
		if !adminDecode(w, r, &rule) {
			return
		}
		out, err := s.AddFault(rule)
		if err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		adminJSON(w, http.StatusCreated, out)
	})
	mux.HandleFunc("DELETE /api/faults", func(w http.ResponseWriter, _ *http.Request) {
		s.ClearFaults()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/faults/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || !s.removeFault(id) {
			adminError(w, http.StatusNotFound, "fault not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/webhooks", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.listWebhooks())
	})
	mux.HandleFunc("POST /api/webhooks", func(w http.ResponseWriter, r *http.Request) {
		var sub WebhookSubscription
		if !adminDecode(w, r, &sub) {
			return
		}
		if !sub.Provider.Valid() || sub.URL == "" {
			adminError(w, http.StatusBadRequest, "a valid provider and url are required")
			return
		}
		adminJSON(w, http.StatusCreated, s.AddWebhook(sub))
	})
	mux.HandleFunc("GET /api/webhooks/deliveries", func(w http.ResponseWriter, _ *http.Request) {
		adminJSON(w, http.StatusOK, s.WebhookDeliveries())
	})
	mux.HandleFunc("DELETE /api/webhooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || !s.removeWebhook(id) {
			adminError(w, http.StatusNotFound, "webhook not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		adminError(w, http.StatusNotFound, "not found")
	})
	return mux
}
