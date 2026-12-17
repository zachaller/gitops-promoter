package scmserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// gitError is a failed git command.
type gitError struct {
	args     []string
	stderr   string
	exitCode int
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.args, " "), e.exitCode, strings.TrimSpace(e.stderr))
}

// exitCode returns the exit code of a gitError, or -1.
func exitCode(err error) int {
	var ge *gitError
	if errors.As(err, &ge) {
		return ge.exitCode
	}
	return -1
}

// ident is a git author or committer identity.
type ident struct {
	when  time.Time
	name  string
	email string
}

func (i ident) env(prefix string) []string {
	date := ""
	if !i.when.IsZero() {
		date = fmt.Sprintf("%d %s", i.when.Unix(), i.when.Format("-0700"))
	}
	out := []string{
		"GIT_" + prefix + "_NAME=" + i.name,
		"GIT_" + prefix + "_EMAIL=" + i.email,
	}
	if date != "" {
		out = append(out, "GIT_"+prefix+"_DATE="+date)
	}
	return out
}

// defaultIdent is the default commit author.
func defaultIdent() ident { return ident{name: "scmserver", email: "scmserver@example.com"} }

// runGit runs git in dir with extra environment and stdin, returning stdout.
func (s *Server) runGit(dir string, env []string, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), s.gitPath, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
	)
	cmd.Env = append(cmd.Env, env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		return stdout.String(), &gitError{args: args, stderr: stderr.String() + err.Error(), exitCode: code}
	}
	return stdout.String(), nil
}

// initBareRepo creates a bare repository at dir with HEAD at defaultBranch.
func (s *Server) initBareRepo(dir, defaultBranch string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return fmt.Errorf("create repository parent: %w", err)
	}
	if _, err := s.runGit("", nil, nil, "init", "--bare", "--quiet", "--initial-branch="+defaultBranch, dir); err != nil {
		return err
	}
	settings := [][2]string{
		{"http.receivepack", "true"},
		{"uploadpack.allowReachableSHA1InWant", "true"},
		{"uploadpack.allowFilter", "true"},
		{"receive.advertisePushOptions", "true"},
		{"gc.auto", "0"},
		{"receive.autogc", "false"},
		{"core.logAllRefUpdates", "false"},
	}
	for _, kv := range settings {
		if _, err := s.runGit(dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	if _, err := s.runGit(dir, nil, nil, "symbolic-ref", "HEAD", "refs/heads/"+defaultBranch); err != nil {
		return err
	}
	return nil
}

// resolveCommit resolves rev to a commit SHA.
func (s *Server) resolveCommit(dir, rev string) (string, bool) {
	if rev == "" {
		return "", false
	}
	out, err := s.runGit(dir, nil, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(out), true
}

// branchSHA returns the tip of a branch.
func (s *Server) branchSHA(dir, branch string) (string, bool) {
	if branch == "" {
		return "", false
	}
	out, err := s.runGit(dir, nil, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(out), true
}

// listRefs returns every ref of a repository with its SHA, filtered by prefixes (none = all).
func (s *Server) listRefs(dir string, prefixes ...string) map[string]string {
	args := append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, prefixes...)
	out, err := s.runGit(dir, nil, nil, args...)
	refs := map[string]string{}
	if err != nil {
		return refs
	}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok {
			refs[ref] = sha
		}
	}
	return refs
}

// listBranches returns short branch name -> SHA.
func (s *Server) listBranches(dir string) map[string]string {
	out := map[string]string{}
	for ref, sha := range s.listRefs(dir, "refs/heads/") {
		out[strings.TrimPrefix(ref, "refs/heads/")] = sha
	}
	return out
}

// isAncestor reports whether a is an ancestor of (or equal to) b.
func (s *Server) isAncestor(dir, a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	_, err := s.runGit(dir, nil, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// mergeTree merges head into base, returning the merged tree and whether there were conflicts.
func (s *Server) mergeTree(dir, base, head string) (string, bool, error) {
	out, err := s.runGit(dir, nil, nil, "merge-tree", "--write-tree", "--no-messages", base, head)
	tree := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	if err != nil {
		if exitCode(err) == 1 {
			return tree, true, nil
		}
		return "", false, err
	}
	return tree, false, nil
}

// commitTree writes a commit object.
func (s *Server) commitTree(dir, tree string, parents []string, message string, author, committer ident) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-F", "-")
	env := append(author.env("AUTHOR"), committer.env("COMMITTER")...)
	out, err := s.runGit(dir, env, []byte(message), args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// updateRef moves ref to newSHA, guarded by oldSHA ("" = must not exist; zeroSHA likewise).
func (s *Server) updateRef(dir, ref, newSHA, oldSHA string) error {
	if oldSHA == "" {
		oldSHA = zeroSHA
	}
	_, err := s.runGit(dir, nil, nil, "update-ref", ref, newSHA, oldSHA)
	return err
}

// setRef moves ref to newSHA unconditionally.
func (s *Server) setRef(dir, ref, newSHA string) error {
	_, err := s.runGit(dir, nil, nil, "update-ref", ref, newSHA)
	return err
}

// deleteRef deletes ref if it exists.
func (s *Server) deleteRef(dir, ref string) {
	_, _ = s.runGit(dir, nil, nil, "update-ref", "-d", ref)
}

// treeOf returns the tree of a commit.
func (s *Server) treeOf(dir, commit string) (string, error) {
	out, err := s.runGit(dir, nil, nil, "rev-parse", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// writeTree builds a tree from parent's tree (or an empty one) with files written and paths deleted.
func (s *Server) writeTree(dir, parent string, files map[string]string, deletes []string) (string, error) {
	tmp, err := os.MkdirTemp("", "scmserver-index-*")
	if err != nil {
		return "", fmt.Errorf("create index dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if parent != "" {
		if _, err := s.runGit(dir, env, nil, "read-tree", parent+"^{tree}"); err != nil {
			return "", err
		}
	} else {
		if _, err := s.runGit(dir, env, nil, "read-tree", "--empty"); err != nil {
			return "", err
		}
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var info bytes.Buffer
	for _, p := range deletes {
		p = strings.Trim(p, "/")
		if p == "" {
			continue
		}
		// Remove the path itself and anything below it.
		out, err := s.runGit(dir, env, nil, "ls-files", "-z", "--", p)
		if err != nil {
			return "", err
		}
		for _, f := range strings.Split(out, "\x00") {
			if f != "" {
				fmt.Fprintf(&info, "0 %s\t%s\n", zeroSHA, f)
			}
		}
	}
	for _, p := range paths {
		clean := strings.Trim(p, "/")
		if clean == "" {
			continue
		}
		sha, err := s.runGit(dir, nil, []byte(files[p]), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&info, "100644 %s\t%s\n", strings.TrimSpace(sha), clean)
	}
	if info.Len() > 0 {
		if _, err := s.runGit(dir, env, info.Bytes(), "update-index", "--index-info"); err != nil {
			return "", err
		}
	}
	out, err := s.runGit(dir, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// addNote attaches a git note under refs/notes/<ref> to sha.
func (s *Server) addNote(dir, ref, text, sha string, who ident) error {
	env := append(who.env("AUTHOR"), who.env("COMMITTER")...)
	_, err := s.runGit(dir, env, nil, "notes", "--ref", ref, "add", "-f", "-m", text, sha)
	return err
}

// commitInfo is a commit as webhook payloads describe it.
type commitInfo struct {
	when        time.Time
	sha         string
	message     string
	authorName  string
	authorEmail string
}

// logCommits returns up to max commits of before..after, newest first.
func (s *Server) logCommits(dir, before, after string, max int) []commitInfo {
	if after == "" || after == zeroSHA {
		return nil
	}
	rng := after
	if before != "" && before != zeroSHA {
		rng = before + ".." + after
	}
	out, err := s.runGit(dir, nil, nil, "log", fmt.Sprintf("-n%d", max), "--format=%H%x00%an%x00%ae%x00%at%x00%B%x1e", rng, "--")
	if err != nil {
		return nil
	}
	var commits []commitInfo
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x00", 5)
		if len(f) < 5 {
			continue
		}
		var unix int64
		_, _ = fmt.Sscan(f[3], &unix)
		commits = append(commits, commitInfo{
			sha:         f[0],
			authorName:  f[1],
			authorEmail: f[2],
			when:        time.Unix(unix, 0).UTC(),
			message:     f[4],
		})
	}
	return commits
}

// commitMessage returns the full message of a commit.
func (s *Server) commitMessage(dir, sha string) string {
	out, err := s.runGit(dir, nil, nil, "log", "-n1", "--format=%B", sha, "--")
	if err != nil {
		return ""
	}
	return strings.TrimRight(out, "\n")
}

// commitDetails returns the author and date of a commit.
func (s *Server) commitDetails(dir, sha string) commitInfo {
	c := s.logCommits(dir, "", sha, 1)
	if len(c) == 0 {
		return commitInfo{sha: sha}
	}
	return c[0]
}

// firstMergeOnAncestryPath returns the first merge commit on the ancestry path head..tip.
func (s *Server) firstMergeOnAncestryPath(dir, head, tip string) string {
	out, err := s.runGit(dir, nil, nil, "rev-list", "--ancestry-path", "--merges", "--reverse", head+".."+tip)
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(line)
}

// containsCommit reports whether a repository has the commit object.
func (s *Server) containsCommit(dir, sha string) bool {
	_, err := s.runGit(dir, nil, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// ---- git smart HTTP ----

// repoFromGitPath maps a git URL prefix to (owner, project, name) for provider p.
func repoFromGitPath(p Provider, prefix string) (owner, project, name string, ok bool) {
	prefix = strings.Trim(prefix, "/")
	prefix = strings.TrimSuffix(prefix, ".git")
	segs := strings.Split(prefix, "/")
	switch p {
	case AzureDevOps:
		if len(segs) != 4 || !strings.EqualFold(segs[2], "_git") {
			return "", "", "", false
		}
		return segs[0], segs[1], segs[3], true
	case BitbucketDataCenter:
		if len(segs) != 3 || !strings.EqualFold(segs[0], "scm") {
			return "", "", "", false
		}
		return segs[1], "", segs[2], true
	default:
		i := strings.LastIndex(prefix, "/")
		if i <= 0 || i == len(prefix)-1 {
			return "", "", "", false
		}
		owner, name = prefix[:i], prefix[i+1:]
		if p != GitLab && strings.Contains(owner, "/") {
			return "", "", "", false
		}
		return owner, "", name, true
	}
}

// serveGit serves a git smart HTTP request.
func (s *Server) serveGit(w http.ResponseWriter, r *http.Request, p Provider, state *requestState) {
	path := r.URL.Path
	var suffix string
	for _, sfx := range gitSuffixes {
		if strings.HasSuffix(path, sfx) {
			suffix = sfx
			break
		}
	}
	prefix := strings.TrimSuffix(path, suffix)

	pr, ok := s.authenticateGit(p, r)
	if !ok {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf("Basic realm=%q", string(p)))
		writeText(w, http.StatusUnauthorized, "authentication required\n")
		return
	}
	state.principal = pr.name

	owner, project, name, ok := repoFromGitPath(p, prefix)
	var rp *repo
	var archived bool
	var relDir string
	if ok {
		s.mu.Lock()
		rp = s.findRepoLocked(p, owner, project, name)
		if rp != nil {
			archived = rp.archived
			relDir = rp.relDir
		}
		s.mu.Unlock()
	}
	if rp == nil {
		writeText(w, http.StatusNotFound, "repository not found\n")
		return
	}

	receive := suffix == "/git-receive-pack" ||
		(suffix == "/info/refs" && r.URL.Query().Get("service") == "git-receive-pack")
	if receive && archived {
		writeText(w, http.StatusForbidden, "repository is archived\n")
		return
	}

	handler := &cgi.Handler{
		Path: s.gitPath,
		Args: []string{"http-backend"},
		Dir:  s.dataDir,
		Env: []string{
			"GIT_PROJECT_ROOT=" + s.dataDir,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=" + pr.name,
			"GIT_CONFIG_NOSYSTEM=1",
		},
		InheritEnv: []string{"HOME", "PATH", "TMPDIR"},
		Stderr:     discardWriter{},
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + filepath.ToSlash(relDir) + suffix
	r2.URL.RawPath = ""
	r2.RequestURI = r2.URL.RequestURI()

	if suffix != "/git-receive-pack" {
		handler.ServeHTTP(w, r2)
		return
	}

	// receive-pack: snapshot refs under the repository's git mutex and process the changes as a push.
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	before := s.listRefs(rp.dir)
	handler.ServeHTTP(w, r2)
	after := s.listRefs(rp.dir)
	s.processRefChangesGitHeld(rp, diffRefs(before, after), pr.name)
}

// discardWriter discards writes.
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// refChange is one changed ref.
type refChange struct {
	ref    string
	before string
	after  string
}

// diffRefs returns the refs that differ between two snapshots, sorted by ref.
func diffRefs(before, after map[string]string) []refChange {
	var out []refChange
	for ref, a := range after {
		if b, ok := before[ref]; !ok || b != a {
			if !ok {
				b = zeroSHA
			}
			out = append(out, refChange{ref: ref, before: b, after: a})
		}
	}
	for ref, b := range before {
		if _, ok := after[ref]; !ok {
			out = append(out, refChange{ref: ref, before: b, after: zeroSHA})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ref < out[j].ref })
	return out
}
