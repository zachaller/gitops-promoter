package scmserver

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// gitIdent is a git author or committer identity.
type gitIdent struct {
	name  string
	email string
}

var defaultIdent = gitIdent{name: "scmserver", email: "scmserver@example.com"}

// botIdent returns the provider's bot identity (B-PR4).
func botIdent(p Provider) gitIdent {
	switch p {
	case GitHub:
		return gitIdent{"GitHub", "noreply@github.com"}
	case GitLab:
		return gitIdent{"GitLab", "noreply@gitlab.com"}
	case AzureDevOps:
		return gitIdent{"Azure DevOps", "noreply@dev.azure.com"}
	case BitbucketCloud:
		return gitIdent{"Bitbucket", "noreply@bitbucket.org"}
	case Gitea:
		return gitIdent{"Gitea", "noreply@gitea.io"}
	case Forgejo:
		return gitIdent{"Forgejo", "noreply@forgejo.org"}
	case BitbucketDataCenter:
		return gitIdent{"Bitbucket", "noreply@bitbucket.example.com"}
	default:
		return defaultIdent
	}
}

// userIdent is the identity of a principal acting as commit author.
func userIdent(p Provider, name string) gitIdent {
	return gitIdent{name: name, email: name + "@users.noreply." + string(p) + ".test"}
}

// gitEnv is the environment of every git subprocess: the inherited environment without GIT_* variables.
func gitEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "GIT_EXEC_PATH=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME="+defaultIdent.name,
		"GIT_AUTHOR_EMAIL="+defaultIdent.email,
		"GIT_COMMITTER_NAME="+defaultIdent.name,
		"GIT_COMMITTER_EMAIL="+defaultIdent.email,
	)
	return append(env, extra...)
}

// gitResult is the outcome of one git command.
type gitResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// runGit runs git in dir. A non-zero exit is reported in the result, not as an error.
func runGit(ctx context.Context, dir string, stdin []byte, env []string, args ...string) (gitResult, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := gitResult{stdout: stdout.String(), stderr: stderr.String()}
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			res.exitCode = exitErr.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return res, nil
}

// git runs git and fails on a non-zero exit, returning the trimmed stdout.
func gitOut(ctx context.Context, dir string, stdin []byte, env []string, args ...string) (string, error) {
	res, err := runGit(ctx, dir, stdin, env, args...)
	if err != nil {
		return "", err
	}
	if res.exitCode != 0 {
		return "", fmt.Errorf("git %s: exit %d: %s", strings.Join(args, " "), res.exitCode, strings.TrimSpace(res.stderr))
	}
	return strings.TrimSpace(res.stdout), nil
}

// checkGitVersion verifies git is installed and at least 2.38.
func checkGitVersion(ctx context.Context) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("git is required on PATH")
	}
	out, err := gitOut(ctx, "", nil, nil, "version")
	if err != nil {
		return fmt.Errorf("git version: %w", err)
	}
	fields := strings.Fields(out)
	ver := ""
	if len(fields) >= 3 {
		ver = fields[2]
	}
	parts := strings.SplitN(ver, ".", 3)
	major, minor := "0", "0"
	if len(parts) >= 1 {
		major = parts[0]
	}
	if len(parts) >= 2 {
		minor = parts[1]
	}
	ma, err1 := strconv.Atoi(major)
	mi, err2 := strconv.Atoi(minor)
	if err1 != nil || err2 != nil || ma < 2 || (ma == 2 && mi < 38) {
		return fmt.Errorf("git %d.%d or newer is required, found %s.%s", 2, 38, major, minor)
	}
	return nil
}

// initBareRepo creates the bare repository of rp on disk.
func (s *Server) initBareRepo(ctx context.Context, rp *repo) error {
	if err := os.MkdirAll(filepath.Dir(rp.dir), 0o755); err != nil {
		return fmt.Errorf("create repository directory: %w", err)
	}
	if _, err := gitOut(ctx, "", nil, nil, "init", "--bare", "--quiet", rp.dir); err != nil {
		return err
	}
	if _, err := gitOut(ctx, rp.dir, nil, nil, "symbolic-ref", "HEAD", "refs/heads/"+rp.defaultBranch); err != nil {
		return err
	}
	for _, kv := range [][2]string{
		{"http.receivepack", "true"},
		{"uploadpack.allowReachableSHA1InWant", "true"},
		{"uploadpack.allowFilter", "true"},
		{"receive.advertisePushOptions", "true"},
		{"gc.auto", "0"},
		{"receive.autogc", "false"},
		{"core.logAllRefUpdates", "false"},
	} {
		if _, err := gitOut(ctx, rp.dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// listRefs returns every ref of rp mapped to its object name.
func (s *Server) listRefs(ctx context.Context, rp *repo) (map[string]string, error) {
	out, err := gitOut(ctx, rp.dir, nil, nil, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok {
			refs[ref] = sha
		}
	}
	return refs, nil
}

// resolveCommit resolves rev to a full commit SHA.
func resolveCommit(ctx context.Context, dir, rev string) (string, bool) {
	if rev == "" {
		return "", false
	}
	res, err := runGit(ctx, dir, nil, nil, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil || res.exitCode != 0 {
		return "", false
	}
	return strings.TrimSpace(res.stdout), true
}

// branchSHA returns the tip of a branch.
func branchSHA(ctx context.Context, dir, branch string) (string, bool) {
	res, err := runGit(ctx, dir, nil, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil || res.exitCode != 0 {
		return "", false
	}
	return strings.TrimSpace(res.stdout), true
}

// isAncestor reports whether a is an ancestor of (or equal to) b.
func isAncestor(ctx context.Context, dir, a, b string) bool {
	res, err := runGit(ctx, dir, nil, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil && res.exitCode == 0
}

// mergeTree computes the merged tree of base and head. conflict is true when they cannot be merged cleanly.
func mergeTree(ctx context.Context, dir, base, head string) (tree string, conflict bool, err error) {
	res, err := runGit(ctx, dir, nil, nil, "merge-tree", "--write-tree", "--no-messages", base, head)
	if err != nil {
		return "", false, err
	}
	switch res.exitCode {
	case 0:
		line, _, _ := strings.Cut(strings.TrimSpace(res.stdout), "\n")
		return strings.TrimSpace(line), false, nil
	case 1:
		return "", true, nil
	default:
		// Unrelated histories and similar refusals cannot be merged either.
		return "", true, nil
	}
}

// commitTree creates a commit object.
func commitTree(ctx context.Context, dir, tree string, parents []string, message string, author, committer gitIdent) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	env := []string{
		"GIT_AUTHOR_NAME=" + author.name, "GIT_AUTHOR_EMAIL=" + author.email,
		"GIT_COMMITTER_NAME=" + committer.name, "GIT_COMMITTER_EMAIL=" + committer.email,
	}
	return gitOut(ctx, dir, []byte(message), env, args...)
}

// treeOf returns the tree of a commit.
func treeOf(ctx context.Context, dir, commit string) (string, error) {
	return gitOut(ctx, dir, nil, nil, "rev-parse", commit+"^{tree}")
}

// updateRef moves ref to sha; old ("" = unchecked, zeroSHA = must not exist) guards the update.
func updateRef(ctx context.Context, dir, ref, sha, old string) error {
	args := []string{"update-ref", ref, sha}
	if old != "" {
		args = append(args, old)
	}
	_, err := gitOut(ctx, dir, nil, nil, args...)
	return err
}

// deleteRef deletes ref when it exists.
func deleteRef(ctx context.Context, dir, ref string) {
	_, _ = runGit(ctx, dir, nil, nil, "update-ref", "-d", ref)
}

// gitCommit is one commit read from git log.
type gitCommit struct {
	authorDate    time.Time
	committerDate time.Time
	sha           string
	authorName    string
	authorEmail   string
	committerName string
	committerMail string
	message       string
	parents       []string
}

const logFormat = "%H%x00%P%x00%an%x00%ae%x00%aI%x00%cn%x00%ce%x00%cI%x00%B%x1e"

func parseLog(out string) []gitCommit {
	var commits []gitCommit
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x00", 9)
		if len(f) < 9 {
			continue
		}
		c := gitCommit{
			sha: f[0], authorName: f[2], authorEmail: f[3], committerName: f[5], committerMail: f[6],
			message: strings.TrimRight(f[8], "\n"),
		}
		if f[1] != "" {
			c.parents = strings.Fields(f[1])
		}
		c.authorDate, _ = time.Parse(time.RFC3339, f[4])
		c.committerDate, _ = time.Parse(time.RFC3339, f[7])
		commits = append(commits, c)
	}
	return commits
}

// commitsBetween returns up to limit commits in before..after, newest first (before may be zero).
func commitsBetween(ctx context.Context, dir, before, after string, limit int) []gitCommit {
	if after == "" || after == zeroSHA {
		return nil
	}
	rng := after
	if before != "" && before != zeroSHA {
		rng = before + ".." + after
	}
	res, err := runGit(ctx, dir, nil, nil, "log", "--format="+logFormat, "-n", strconv.Itoa(limit), rng)
	if err != nil || res.exitCode != 0 {
		return nil
	}
	return parseLog(res.stdout)
}

// readCommit reads one commit.
func readCommit(ctx context.Context, dir, rev string) (gitCommit, bool) {
	res, err := runGit(ctx, dir, nil, nil, "log", "-n", "1", "--format="+logFormat, rev+"^{commit}", "--")
	if err != nil || res.exitCode != 0 {
		return gitCommit{}, false
	}
	commits := parseLog(res.stdout)
	if len(commits) == 0 {
		return gitCommit{}, false
	}
	return commits[0], true
}

// firstMergeCommit returns the first merge commit on the ancestry path head..tip.
func firstMergeCommit(ctx context.Context, dir, head, tip string) string {
	out, err := gitOut(ctx, dir, nil, nil, "rev-list", "--ancestry-path", "--merges", "--reverse", head+".."+tip)
	if err != nil || out == "" {
		return ""
	}
	line, _, _ := strings.Cut(out, "\n")
	return strings.TrimSpace(line)
}

// writeCommit creates a commit from parent's tree (or an empty tree) with files written and paths deleted.
func writeCommit(ctx context.Context, dir, parent string, files map[string]string, del []string, message string, author gitIdent) (string, error) {
	tmp, err := os.CreateTemp("", "scmserver-index-*")
	if err != nil {
		return "", fmt.Errorf("create index file: %w", err)
	}
	indexPath := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(indexPath)
	defer func() { _ = os.Remove(indexPath) }()
	env := []string{"GIT_INDEX_FILE=" + indexPath}

	if parent != "" {
		if _, err := gitOut(ctx, dir, nil, env, "read-tree", parent+"^{tree}"); err != nil {
			return "", err
		}
	} else {
		if _, err := gitOut(ctx, dir, nil, env, "read-tree", "--empty"); err != nil {
			return "", err
		}
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		blob, err := gitOut(ctx, dir, []byte(files[p]), nil, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "/")
		if _, err := gitOut(ctx, dir, nil, env, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+clean); err != nil {
			return "", err
		}
	}
	for _, p := range del {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "/")
		if _, err := gitOut(ctx, dir, nil, env, "update-index", "--force-remove", "--", clean); err != nil {
			return "", err
		}
	}
	tree, err := gitOut(ctx, dir, nil, env, "write-tree")
	if err != nil {
		return "", err
	}
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	return commitTree(ctx, dir, tree, parents, message, author, author)
}

// Commit writes a commit to a branch, as a push would (B13).
func (s *Server) Commit(ctx context.Context, repoID int64, req CommitRequest) (CommitResponse, error) {
	rp, err := s.repoByID(repoID)
	if err != nil {
		return CommitResponse{}, err
	}
	if req.Branch == "" {
		return CommitResponse{}, errors.New("branch is required")
	}
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()

	before, err := s.listRefs(ctx, rp)
	if err != nil {
		return CommitResponse{}, err
	}
	ref := "refs/heads/" + req.Branch
	cur, exists := before[ref]
	parent := ""
	switch {
	case req.Orphan:
	case req.Parent != "":
		sha, ok := resolveCommit(ctx, rp.dir, req.Parent)
		if !ok {
			return CommitResponse{}, fmt.Errorf("unknown parent revision %q", req.Parent)
		}
		parent = sha
	case exists:
		parent = cur
	default:
		if sha, ok := before["refs/heads/"+rp.defaultBranch]; ok {
			parent = sha
		}
	}
	msg := req.Message
	if msg == "" {
		msg = "Update " + req.Branch
	}
	author := defaultIdent
	if req.AuthorName != "" {
		author.name = req.AuthorName
	}
	if req.AuthorEmail != "" {
		author.email = req.AuthorEmail
	}
	sha, err := writeCommit(ctx, rp.dir, parent, req.Files, req.Delete, msg, author)
	if err != nil {
		return CommitResponse{}, err
	}
	if exists && !req.Force && !isAncestor(ctx, rp.dir, cur, sha) {
		return CommitResponse{}, fmt.Errorf("commit %s does not descend from %s (set force to rewrite the branch)", sha, cur)
	}
	old := cur
	if !exists {
		old = zeroSHA
	}
	if err := updateRef(ctx, rp.dir, ref, sha, old); err != nil {
		return CommitResponse{}, err
	}
	refs := make([]string, 0, len(req.Notes))
	for r := range req.Notes {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	for _, notesRef := range refs {
		if _, err := gitOut(ctx, rp.dir, nil, nil, "notes", "--ref", notesRef, "add", "-f", "-m", req.Notes[notesRef], sha); err != nil {
			return CommitResponse{}, err
		}
	}
	after, err := s.listRefs(ctx, rp)
	if err != nil {
		return CommitResponse{}, err
	}
	s.processRefChangesLocked(ctx, rp, before, after, defaultIdent.name)
	if !exists {
		cur = zeroSHA
	}
	return CommitResponse{SHA: sha, Before: cur}, nil
}

// SetBranch points a branch at an existing commit (B14).
func (s *Server) SetBranch(ctx context.Context, repoID int64, branch string, req BranchRequest) (CommitResponse, error) {
	rp, err := s.repoByID(repoID)
	if err != nil {
		return CommitResponse{}, err
	}
	if branch == "" {
		return CommitResponse{}, errors.New("branch is required")
	}
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	sha, ok := resolveCommit(ctx, rp.dir, req.SHA)
	if !ok {
		return CommitResponse{}, fmt.Errorf("commit %q not found", req.SHA)
	}
	before, err := s.listRefs(ctx, rp)
	if err != nil {
		return CommitResponse{}, err
	}
	ref := "refs/heads/" + branch
	cur, exists := before[ref]
	if exists && !req.Force && !isAncestor(ctx, rp.dir, cur, sha) {
		return CommitResponse{}, fmt.Errorf("%s does not descend from %s (set force to rewrite the branch)", sha, cur)
	}
	old := cur
	if !exists {
		old = zeroSHA
	}
	if err := updateRef(ctx, rp.dir, ref, sha, old); err != nil {
		return CommitResponse{}, err
	}
	after, err := s.listRefs(ctx, rp)
	if err != nil {
		return CommitResponse{}, err
	}
	s.processRefChangesLocked(ctx, rp, before, after, defaultIdent.name)
	if !exists {
		cur = zeroSHA
	}
	return CommitResponse{SHA: sha, Before: cur}, nil
}

// gitServicePath reports whether path is a git smart HTTP request and returns the repository prefix and the
// service suffix.
func gitServicePath(path string) (prefix, suffix string, ok bool) {
	for _, sfx := range []string{"/info/refs", "/git-upload-pack", "/git-receive-pack", "/HEAD"} {
		if p, found := strings.CutSuffix(path, sfx); found {
			p = strings.Trim(p, "/")
			if p == "" {
				return "", "", false
			}
			return p, sfx, true
		}
	}
	return "", "", false
}

// gitRepoForPrefix maps a git URL prefix to a repository (B-GIT1).
func (s *Server) gitRepoForPrefix(p Provider, prefix string) *repo {
	prefix = strings.TrimSuffix(prefix, ".git")
	switch p {
	case AzureDevOps:
		parts := strings.Split(prefix, "/")
		if len(parts) != 4 || !strings.EqualFold(parts[2], "_git") {
			return nil
		}
		return s.findRepo(p, parts[0], parts[1], parts[3])
	case BitbucketDataCenter:
		parts := strings.Split(prefix, "/")
		if len(parts) != 3 || parts[0] != "scm" {
			return nil
		}
		return s.findRepo(p, parts[1], "", parts[2])
	default:
		i := strings.LastIndex(prefix, "/")
		if i <= 0 {
			return nil
		}
		return s.findRepo(p, prefix[:i], "", prefix[i+1:])
	}
}

// serveGit serves git smart HTTP through git http-backend (B-GIT).
func (s *Server) serveGit(p Provider, w http.ResponseWriter, r *http.Request, info *requestInfo) {
	info.git = true
	prefix, suffix, _ := gitServicePath(r.URL.Path)
	pr, ok := s.gitPrincipal(p, r)
	if !ok {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf("Basic realm=%q", string(p)))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writeRaw(w, http.StatusUnauthorized, []byte("authentication required\n"))
		return
	}
	info.principal = pr.name
	rp := s.gitRepoForPrefix(p, prefix)
	if rp == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writeRaw(w, http.StatusNotFound, []byte("repository not found\n"))
		return
	}
	if _, err := os.Stat(rp.dir); err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writeRaw(w, http.StatusNotFound, []byte("repository not found\n"))
		return
	}
	env := []string{
		"GIT_PROJECT_ROOT=" + s.dataDir,
		"GIT_HTTP_EXPORT_ALL=1",
		"REMOTE_USER=" + pr.name,
		"GIT_COMMITTER_NAME=" + pr.name,
		"GIT_COMMITTER_EMAIL=" + userIdent(p, pr.name).email,
	}
	pathInfo := "/" + filepath.ToSlash(rp.rel) + suffix
	if suffix != "/git-receive-pack" {
		runHTTPBackend(w, r, pathInfo, env)
		return
	}
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	ctx := context.WithoutCancel(r.Context())
	before, err := s.listRefs(ctx, rp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	runHTTPBackend(w, r, pathInfo, env)
	after, err := s.listRefs(ctx, rp)
	if err != nil {
		return
	}
	s.processRefChangesLocked(ctx, rp, before, after, pr.name)
}

// runHTTPBackend runs git http-backend as a CGI program for r, streaming its response to w.
func runHTTPBackend(w http.ResponseWriter, r *http.Request, pathInfo string, extraEnv []string) {
	env := []string{
		"GATEWAY_INTERFACE=CGI/1.1",
		"SERVER_PROTOCOL=HTTP/1.1",
		"REQUEST_METHOD=" + r.Method,
		"QUERY_STRING=" + r.URL.RawQuery,
		"PATH_INFO=" + pathInfo,
		"REMOTE_ADDR=" + r.RemoteAddr,
	}
	if r.ContentLength > 0 {
		env = append(env, "CONTENT_LENGTH="+strconv.FormatInt(r.ContentLength, 10))
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		env = append(env, "CONTENT_TYPE="+ct)
	}
	if ce := r.Header.Get("Content-Encoding"); ce != "" {
		env = append(env, "HTTP_CONTENT_ENCODING="+ce)
	}
	if gp := r.Header.Get("Git-Protocol"); gp != "" {
		env = append(env, "HTTP_GIT_PROTOCOL="+gp, "GIT_PROTOCOL="+gp)
	}
	env = append(env, extraEnv...)

	cmd := exec.CommandContext(r.Context(), "git", "http-backend")
	cmd.Env = gitEnv(env...)
	if r.Body != nil {
		cmd.Stdin = r.Body
	}
	cmd.Stderr = io.Discard
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := cmd.Start(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { _ = cmd.Wait() }()
	br := bufio.NewReader(stdout)
	status := http.StatusOK
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if err != nil && !errors.Is(err, io.EOF) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if strings.EqualFold(k, "Status") {
			code, _, _ := strings.Cut(v, " ")
			if n, convErr := strconv.Atoi(code); convErr == nil {
				status = n
			}
			continue
		}
		w.Header().Add(k, v)
		if err != nil {
			break
		}
	}
	w.WriteHeader(status)
	buf := make([]byte, 32*1024)
	flusher, _ := w.(http.Flusher)
	for {
		n, err := br.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				_, _ = io.Copy(io.Discard, br)
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
