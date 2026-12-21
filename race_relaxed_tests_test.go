package connect

// The tests whose assertions the race detector skips or relaxes, and the list
// of them that test.sh runs again without -race (race_relaxed_tests.txt).
//
// A test branches on the race detector through a declaration of a file whose
// build constraint names the race tag, such as raceEnabled (race_on_test.go,
// race_off_test.go) or the extender's testLagRaceEnabled. A test is race
// relaxed when it reaches one of those through the functions, methods and
// package-level values of its package's test files, at any depth. Test files
// alone are read: a non-test file cannot name a test file's declaration, so
// the check fails instead on a non-test file built only with or only without
// -race, whose callers in other packages it would not see.
//
// Names are matched without types: a method reaches through every method of
// its name, and a local variable through the declaration it shadows. So the
// check can take a test for race relaxed that is not, but never misses one
// that branches through a build constraint. A test that asked at run time
// (debug.ReadBuildInfo's -race setting) would not be seen; none does.
// Packages are the directories test.sh runs: hidden, underscore, testdata,
// vendor and nested-module directories are left out, as go list ./... leaves
// them out. Files are read whatever their GOOS or GOARCH.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The list test.sh reads, relative to the repository root.
const raceRelaxedTestsPath = "race_relaxed_tests.txt"

// One test of the list: its package directory, slash separated and relative
// to the repository root ("." for the root), and its name.
type raceRelaxedTest struct {
	dir  string
	name string
}

// One top-level declaration of a test file and the names it mentions.
type raceRelaxedDecl struct {
	name string
	path string
	// a Test or Fuzz function, which go test runs by name
	entry bool
	// declared in a file built only with or only without -race
	raceConditional bool
	refs            []string
}

// What one go file contributes to the check.
type raceRelaxedFile struct {
	dir   string
	path  string
	test  bool
	race  bool
	decls []raceRelaxedDecl
}

// Every test of the repository that reaches a race-conditional declaration,
// with the chain of names that reaches it, and the problems that keep the
// check from holding.
func raceRelaxedTestChains(t *testing.T) (map[raceRelaxedTest]string, []string) {
	t.Helper()
	// the walk starts at the repository root, where this package is
	if _, err := os.Stat("go.mod"); err != nil {
		t.Fatalf("the check walks from the repository root, but this package has no go.mod: %v", err)
	}
	paths := []string{}
	err := filepath.WalkDir(".", func(osPath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if osPath == "." {
				return nil
			}
			// what go list ./... leaves out of the module's packages
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(osPath, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, ".go") {
			paths = append(paths, osPath)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the repository: %v", err)
	}

	// parse in parallel; a file's syntax tree is dropped once its names are read
	files := make([]raceRelaxedFile, len(paths))
	errs := make([]error, len(paths))
	next := make(chan int)
	var workers sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		workers.Go(func() {
			for i := range next {
				files[i], errs[i] = readRaceRelaxedFile(paths[i])
			}
		})
	}
	for i := range paths {
		next <- i
	}
	close(next)
	workers.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}

	problems := []string{}
	dirDecls := map[string][]raceRelaxedDecl{}
	testFileCount := 0
	for _, file := range files {
		if !file.test {
			if file.race {
				problems = append(problems, fmt.Sprintf("%s is a non-test file built only with or only without -race; the check reads test files only, so tests in other packages that reach it are not found", file.path))
			}
			continue
		}
		testFileCount += 1
		dirDecls[file.dir] = append(dirDecls[file.dir], file.decls...)
	}
	if testFileCount == 0 {
		t.Fatal("the walk read no test file, so it read the wrong tree")
	}

	chains := map[raceRelaxedTest]string{}
	dirs := slices.Sorted(maps.Keys(dirDecls))
	for _, dir := range dirs {
		decls := dirDecls[dir]
		// the declarations that mention each name
		mentions := map[string][]int{}
		for i, decl := range decls {
			for _, ref := range decl.refs {
				mentions[ref] = append(mentions[ref], i)
			}
		}
		// from the race-conditional declarations out to what mentions them; a
		// chain names each step from the test down to the declaration
		chainOf := map[string]string{}
		queue := []string{}
		for _, decl := range decls {
			if decl.raceConditional {
				if _, ok := chainOf[decl.name]; !ok {
					chainOf[decl.name] = fmt.Sprintf("%s (%s)", decl.name, decl.path)
					queue = append(queue, decl.name)
				}
			}
		}
		for len(queue) != 0 {
			name := queue[0]
			queue = queue[1:]
			for _, i := range mentions[name] {
				decl := decls[i]
				if _, ok := chainOf[decl.name]; ok {
					continue
				}
				chainOf[decl.name] = decl.name + " -> " + chainOf[name]
				queue = append(queue, decl.name)
			}
		}
		for _, decl := range decls {
			if !decl.entry {
				continue
			}
			chain, ok := chainOf[decl.name]
			if !ok {
				continue
			}
			if decl.name == "TestMain" {
				problems = append(problems, fmt.Sprintf("%s: TestMain reaches %s, so every test of %s branches on -race", decl.path, chain, dir))
				continue
			}
			chains[raceRelaxedTest{dir: dir, name: decl.name}] = chain
		}
	}
	return chains, problems
}

// Reads one go file: its directory, whether it is a test file, whether its
// build constraint names the race tag, and for a test file the names each
// top-level declaration mentions.
func readRaceRelaxedFile(osPath string) (raceRelaxedFile, error) {
	file := raceRelaxedFile{
		dir:  filepath.ToSlash(filepath.Dir(osPath)),
		path: filepath.ToSlash(osPath),
		test: strings.HasSuffix(osPath, "_test.go"),
	}
	source, err := os.ReadFile(osPath)
	if err != nil {
		return file, err
	}
	fset := token.NewFileSet()
	header, err := parser.ParseFile(fset, osPath, source, parser.PackageClauseOnly|parser.ParseComments)
	if err != nil {
		return file, err
	}
	for _, group := range header.Comments {
		if header.Package < group.Pos() {
			break
		}
		for _, comment := range group.List {
			if !constraint.IsGoBuild(comment.Text) && !constraint.IsPlusBuild(comment.Text) {
				continue
			}
			expr, err := constraint.Parse(comment.Text)
			if err != nil {
				return file, fmt.Errorf("%s: %w", file.path, err)
			}
			if raceRelaxedNamesRace(expr) {
				file.race = true
			}
		}
	}
	if !file.test {
		return file, nil
	}
	syntax, err := parser.ParseFile(fset, osPath, source, parser.SkipObjectResolution)
	if err != nil {
		return file, err
	}
	for _, decl := range syntax.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			name := decl.Name.Name
			file.decls = append(file.decls, raceRelaxedDecl{
				name:            name,
				path:            file.path,
				entry:           decl.Recv == nil && (raceRelaxedEntryName(name, "Test") || raceRelaxedEntryName(name, "Fuzz")),
				raceConditional: file.race,
				refs:            raceRelaxedRefs(decl),
			})
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.ValueSpec:
					refs := raceRelaxedRefs(spec)
					for _, name := range spec.Names {
						file.decls = append(file.decls, raceRelaxedDecl{name: name.Name, path: file.path, raceConditional: file.race, refs: refs})
					}
				case *ast.TypeSpec:
					file.decls = append(file.decls, raceRelaxedDecl{name: spec.Name.Name, path: file.path, raceConditional: file.race, refs: raceRelaxedRefs(spec)})
				}
			}
		}
	}
	return file, nil
}

// Whether a build constraint names the race tag anywhere.
func raceRelaxedNamesRace(expr constraint.Expr) bool {
	switch expr := expr.(type) {
	case *constraint.TagExpr:
		return expr.Tag == "race"
	case *constraint.NotExpr:
		return raceRelaxedNamesRace(expr.X)
	case *constraint.AndExpr:
		return raceRelaxedNamesRace(expr.X) || raceRelaxedNamesRace(expr.Y)
	case *constraint.OrExpr:
		return raceRelaxedNamesRace(expr.X) || raceRelaxedNamesRace(expr.Y)
	}
	return false
}

// Whether go test runs a function of this name with this prefix: the prefix
// alone, or the prefix and a name that does not start in lower case.
func raceRelaxedEntryName(name string, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

// Every name a declaration mentions, once each.
func raceRelaxedRefs(node ast.Node) []string {
	refs := []string{}
	ast.Inspect(node, func(node ast.Node) bool {
		if ident, ok := node.(*ast.Ident); ok {
			refs = append(refs, ident.Name)
		}
		return true
	})
	slices.Sort(refs)
	return slices.Compact(refs)
}

// Reads the list test.sh runs without -race: a test per line, as its package
// directory and its name, and # comments.
func readRaceRelaxedTests(t *testing.T) ([]raceRelaxedTest, []string) {
	t.Helper()
	content, err := os.ReadFile(raceRelaxedTestsPath)
	if err != nil {
		t.Fatal(err)
	}
	listed := []raceRelaxedTest{}
	problems := []string{}
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for lineNumber := 1; scanner.Scan(); lineNumber += 1 {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// one space between the two fields and none around them, as test.sh
		// reads them; the name is one go test runs and a -run pattern matches
		// literally
		dir, name, ok := strings.Cut(line, " ")
		ok = ok && dir != "" && !strings.ContainsAny(dir, " \t") &&
			(raceRelaxedEntryName(name, "Test") || raceRelaxedEntryName(name, "Fuzz")) &&
			!strings.ContainsFunc(name, func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
			})
		if !ok {
			problems = append(problems, fmt.Sprintf("%s:%d: %q is not \"<package directory> <test>\"", raceRelaxedTestsPath, lineNumber, line))
			continue
		}
		listed = append(listed, raceRelaxedTest{dir: dir, name: name})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return listed, problems
}

// The list test.sh runs again without -race is exactly the tests whose
// assertions the race detector skips or relaxes. Each problem names the line
// to add or remove, with the chain that makes a test race relaxed.
func TestRaceRelaxedTestsRunWithoutRace(t *testing.T) {
	chains, problems := raceRelaxedTestChains(t)
	listed, listProblems := readRaceRelaxedTests(t)
	problems = append(problems, listProblems...)

	seen := map[raceRelaxedTest]bool{}
	for _, test := range listed {
		if seen[test] {
			problems = append(problems, fmt.Sprintf("%s lists \"%s %s\" twice", raceRelaxedTestsPath, test.dir, test.name))
			continue
		}
		seen[test] = true
		if _, ok := chains[test]; !ok {
			problems = append(problems, fmt.Sprintf("%s lists \"%s %s\", which reaches no race-conditional declaration: remove the line", raceRelaxedTestsPath, test.dir, test.name))
		}
	}
	missing := []string{}
	for test, chain := range chains {
		if !seen[test] {
			missing = append(missing, fmt.Sprintf("%s does not list %s, which branches on -race through %s: add the line \"%s %s\"", raceRelaxedTestsPath, test.name, chain, test.dir, test.name))
		}
	}
	slices.Sort(missing)
	problems = append(problems, missing...)

	// the list only counts if test.sh runs it without -race
	script, err := os.ReadFile("test.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, mention := range []string{raceRelaxedTestsPath, "-race=false"} {
		if !bytes.Contains(script, []byte(mention)) {
			problems = append(problems, fmt.Sprintf("test.sh does not mention %s, so it does not run the list without -race", mention))
		}
	}

	for _, problem := range problems {
		t.Error(problem)
	}
	t.Logf("%d race-relaxed tests listed", len(listed))
}
