// Command speccheck validates SpecMD files under specs/ (see specs/SPEC_LANGUAGE.md).
//
// It checks front matter, section order, rule-ID uniqueness, and that the API section of each
// spec mentions every identifier the rest of the codebase or the unit's tests need. With
// -coverage it also checks that every Go file in the module belongs to exactly one unit.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// frontMatter mirrors the YAML header of a spec.
type frontMatter struct {
	SpecMD     int      `yaml:"specmd"`
	ID         string   `yaml:"id"`
	Title      string   `yaml:"title"`
	Package    string   `yaml:"package"`
	Dir        string   `yaml:"dir"`
	Implements []string `yaml:"implements"`
	Generated  []string `yaml:"generated"`
	Tests      []string `yaml:"tests"`
	TestCmd    string   `yaml:"test_cmd"`
	DependsOn  []string `yaml:"depends_on"`
}

type spec struct {
	path     string
	fm       frontMatter
	sections []string          // level-2 headings in order
	body     map[string]string // section name -> text
}

var sectionOrder = []string{
	"Purpose", "Concepts", "API", "Behavior", "Errors", "Literals",
	"State and Concurrency", "Side Effects", "Examples", "Freedom", "Notes",
}

var requiredSections = map[string]bool{"Purpose": true, "API": true, "Behavior": true, "Freedom": true}

var (
	ruleRe  = regexp.MustCompile(`(?m)^\s*-\s+\*\*((?:EX|B|E|L|S|X)\d+)\*\*`)
	fenceRe = regexp.MustCompile("(?s)```go\\s*\n(.*?)```")
)

func main() {
	coverage := flag.Bool("coverage", false, "also require every Go file in the module to belong to exactly one unit")
	root := flag.String("root", ".", "repository root")
	list := flag.String("list", "", "print one front-matter list (implements|generated|tests|test_cmd) of the given spec and exit")
	flag.Parse()

	if *list != "" {
		if flag.NArg() != 1 {
			fatal(fmt.Errorf("-list needs exactly one spec path"))
		}
		s, err := load(flag.Arg(0))
		if err != nil {
			fatal(err)
		}
		switch *list {
		case "implements":
			fmt.Println(strings.Join(s.fm.Implements, "\n"))
		case "generated":
			fmt.Println(strings.Join(s.fm.Generated, "\n"))
		case "tests":
			fmt.Println(strings.Join(s.fm.Tests, "\n"))
		case "test_cmd":
			fmt.Println(s.fm.TestCmd)
		default:
			fatal(fmt.Errorf("unknown list %q", *list))
		}
		return
	}

	paths := flag.Args()
	if len(paths) == 0 {
		matches, err := filepath.Glob(filepath.Join(*root, "specs", "*.spec.md"))
		if err != nil {
			fatal(err)
		}
		paths = matches
	}

	var specs []*spec
	problems := 0
	report := func(s string, args ...any) {
		problems++
		fmt.Printf(s+"\n", args...)
	}

	for _, p := range paths {
		s, err := load(p)
		if err != nil {
			report("%s: %v", p, err)
			continue
		}
		specs = append(specs, s)
		for _, msg := range checkSpec(*root, s) {
			report("%s: %s", p, msg)
		}
	}

	if *coverage {
		for _, msg := range checkCoverage(*root, specs) {
			report("coverage: %s", msg)
		}
	}

	fmt.Printf("speccheck: %d spec(s), %d problem(s)\n", len(specs), problems)
	if problems > 0 {
		os.Exit(1)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(2)
}

func load(path string) (*spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(data)
	if !strings.HasPrefix(text, "---\n") {
		return nil, fmt.Errorf("missing YAML front matter")
	}
	end := strings.Index(text[4:], "\n---\n")
	if end < 0 {
		return nil, fmt.Errorf("unterminated YAML front matter")
	}
	s := &spec{path: path, body: map[string]string{}}
	if err := yaml.Unmarshal([]byte(text[4:4+end]), &s.fm); err != nil {
		return nil, fmt.Errorf("front matter: %w", err)
	}

	rest := text[4+end+5:]
	current := ""
	var buf strings.Builder
	inFence := false
	sc := bufio.NewScanner(strings.NewReader(rest))
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	flush := func() {
		if current != "" {
			s.body[current] += buf.String()
		}
		buf.Reset()
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
		}
		if !inFence && strings.HasPrefix(line, "## ") {
			flush()
			current = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			s.sections = append(s.sections, current)
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	flush()
	return s, sc.Err()
}

func checkSpec(root string, s *spec) []string {
	var out []string
	add := func(f string, a ...any) { out = append(out, fmt.Sprintf(f, a...)) }

	fm := s.fm
	if fm.SpecMD != 1 {
		add("front matter: specmd must be 1")
	}
	wantID := strings.TrimSuffix(filepath.Base(s.path), ".spec.md")
	if fm.ID != wantID {
		add("front matter: id %q must equal file name %q", fm.ID, wantID)
	}
	for k, v := range map[string]string{"title": fm.Title, "package": fm.Package, "dir": fm.Dir} {
		if v == "" {
			add("front matter: %s is required", k)
		}
	}
	if len(fm.Implements) == 0 && len(fm.Generated) == 0 && len(fm.Tests) == 0 {
		add("front matter: implements, generated or tests must list at least one file")
	}
	if len(fm.Tests) > 0 && fm.TestCmd == "" {
		add("front matter: test_cmd is required when tests are listed")
	}
	for _, list := range [][]string{fm.Implements, fm.Generated, fm.Tests} {
		for _, f := range list {
			if _, err := os.Stat(filepath.Join(root, f)); err != nil {
				add("front matter: listed file %s does not exist", f)
			}
			if filepath.Dir(f) != filepath.Clean(fm.Dir) {
				add("front matter: file %s is not in dir %s", f, fm.Dir)
			}
		}
	}

	// Section order and presence.
	pos := map[string]int{}
	for i, name := range sectionOrder {
		pos[name] = i
	}
	last := -1
	seen := map[string]bool{}
	for _, name := range s.sections {
		i, ok := pos[name]
		if !ok {
			add("unknown section %q", name)
			continue
		}
		if seen[name] {
			add("duplicate section %q", name)
		}
		seen[name] = true
		if i < last {
			add("section %q is out of order", name)
		}
		last = i
	}
	for name := range requiredSections {
		if !seen[name] {
			add("missing required section %q", name)
		}
	}

	// Rule IDs.
	ids := map[string]int{}
	for _, name := range s.sections {
		for _, m := range ruleRe.FindAllStringSubmatch(s.body[name], -1) {
			ids[m[1]]++
		}
	}
	for id, n := range ids {
		if n > 1 {
			add("rule ID %s is used %d times", id, n)
		}
	}
	if len(fm.Implements) > 0 && !hasPrefixKey(ids, "B") {
		add("Behavior section has no **B<n>** rules")
	}

	// API coverage (only for hand-written units).
	if len(fm.Implements) > 0 {
		for _, msg := range checkAPI(root, s) {
			add("%s", msg)
		}
	}
	return out
}

func hasPrefixKey(m map[string]int, p string) bool {
	for k := range m {
		if strings.HasPrefix(k, p) && !strings.HasPrefix(k, "EX") {
			return true
		}
	}
	return false
}

// checkAPI returns the identifiers that the API section must mention but does not.
func checkAPI(root string, s *spec) []string {
	fset := token.NewFileSet()
	declared := map[string]bool{}   // all top-level names declared by the unit (incl. methods)
	required := map[string]string{} // name -> reason
	exportedTypes := map[string]bool{}

	implSet := map[string]bool{}
	for _, f := range s.fm.Implements {
		implSet[filepath.Clean(f)] = true
	}
	var pkgName string
	for _, f := range s.fm.Implements {
		file, err := parser.ParseFile(fset, filepath.Join(root, f), nil, parser.SkipObjectResolution)
		if err != nil {
			return []string{fmt.Sprintf("parse %s: %v", f, err)}
		}
		pkgName = file.Name.Name
		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					switch sp := sp.(type) {
					case *ast.TypeSpec:
						declared[sp.Name.Name] = true
						if sp.Name.IsExported() {
							exportedTypes[sp.Name.Name] = true
							required[sp.Name.Name] = "exported"
						}
					case *ast.ValueSpec:
						for _, n := range sp.Names {
							if n.Name == "_" {
								continue
							}
							declared[n.Name] = true
							if n.IsExported() {
								required[n.Name] = "exported"
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Name.Name == "init" || d.Name.Name == "main" {
					continue
				}
				declared[d.Name.Name] = true
				if d.Recv == nil {
					if d.Name.IsExported() {
						required[d.Name.Name] = "exported"
					}
				}
			}
		}
	}
	// Exported methods on exported types.
	for _, f := range s.fm.Implements {
		file, _ := parser.ParseFile(fset, filepath.Join(root, f), nil, parser.SkipObjectResolution)
		for _, d := range file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || !fd.Name.IsExported() {
				continue
			}
			if exportedTypes[recvName(fd.Recv)] {
				required[fd.Name.Name] = "exported method of " + recvName(fd.Recv)
			}
		}
	}

	// Names referenced from the unit's tests or from other files of the same package.
	entries, err := os.ReadDir(filepath.Join(root, s.fm.Dir))
	if err != nil {
		return []string{err.Error()}
	}
	testSet := map[string]bool{}
	for _, f := range s.fm.Tests {
		testSet[filepath.Clean(f)] = true
	}
	siblingMethods := map[string]bool{}
	for _, e := range entries {
		rel := filepath.Join(filepath.Clean(s.fm.Dir), e.Name())
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || implSet[rel] {
			continue
		}
		if file, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, parser.SkipObjectResolution); err == nil {
			for _, d := range file.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil {
					siblingMethods[fd.Name.Name] = true
				}
			}
		}
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		rel := filepath.Join(filepath.Clean(s.fm.Dir), e.Name())
		if implSet[rel] {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, parser.SkipObjectResolution)
		if err != nil || file.Name.Name != pkgName {
			continue // external test package or unparsable
		}
		ownTest := testSet[rel]
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && declared[id.Name] && !ast.IsExported(id.Name) {
				// A method name that a sibling file also declares (on another type) is ambiguous
				// without type information; only the unit's own tests make it required.
				if siblingMethods[id.Name] && !ownTest {
					return true
				}
				if _, already := required[id.Name]; !already {
					required[id.Name] = "referenced by " + rel
				}
			}
			return true
		})
	}

	api := strings.Join(goBlocks(s.body["API"]), "\n")
	var missing []string
	for name, why := range required {
		if !containsWord(api, name) {
			missing = append(missing, fmt.Sprintf("API section does not mention %s (%s)", name, why))
		}
	}
	sort.Strings(missing)
	if strings.TrimSpace(api) == "" {
		missing = append([]string{"API section has no ```go blocks"}, missing...)
	}
	return missing
}

func recvName(fl *ast.FieldList) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	t := fl.List[0].Type
	for {
		switch tt := t.(type) {
		case *ast.StarExpr:
			t = tt.X
		case *ast.IndexExpr:
			t = tt.X
		case *ast.IndexListExpr:
			t = tt.X
		case *ast.Ident:
			return tt.Name
		default:
			return ""
		}
	}
}

func goBlocks(text string) []string {
	var out []string
	for _, m := range fenceRe.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	return out
}

func containsWord(text, word string) bool {
	re := regexp.MustCompile(`(^|[^A-Za-z0-9_])` + regexp.QuoteMeta(word) + `($|[^A-Za-z0-9_])`)
	return re.MatchString(text)
}

func checkCoverage(root string, specs []*spec) []string {
	owner := map[string][]string{}
	for _, s := range specs {
		for _, list := range [][]string{s.fm.Implements, s.fm.Generated, s.fm.Tests} {
			for _, f := range list {
				owner[filepath.Clean(f)] = append(owner[filepath.Clean(f)], s.fm.ID)
			}
		}
	}
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			base := d.Name()
			if rel != "." && (strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") || base == "node_modules" || base == "bin" ||
				base == "vendor" || base == "testdata" || base == "ui" || base == "dist" || base == "docs") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasPrefix(rel, filepath.Join("hack", "speccheck")) {
			return nil
		}
		switch n := len(owner[rel]); {
		case n == 0:
			out = append(out, rel+" is not owned by any spec")
		case n > 1:
			out = append(out, fmt.Sprintf("%s is owned by %d specs: %v", rel, n, owner[rel]))
		}
		return nil
	})
	if err != nil {
		out = append(out, err.Error())
	}
	sort.Strings(out)
	return out
}
