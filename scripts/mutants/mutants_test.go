// Package mutants_test checks that the mutation cases in this directory
// still fit the code: a case whose text no longer occurs once in its
// file, or whose run pattern names no test, would only show when someone
// next runs it.
package mutants_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// mutant is one case of a list: replace old with new once in file, then
// run the tests of package that match run.
type mutant struct {
	Name    string  `json:"name"`
	File    string  `json:"file"`
	Package string  `json:"package"`
	Run     *string `json:"run"`
	Old     string  `json:"old"`
	New     string  `json:"new"`
}

// TestMutantListsMatchCode checks every list's cases against the
// module's current code.
func TestMutantListsMatchCode(t *testing.T) {
	root, err := os.OpenRoot("../..")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	lists, err := fs.Glob(os.DirFS("."), "*.json")
	if err != nil || len(lists) == 0 {
		t.Fatalf("no mutant lists: %v", err)
	}
	m := &matcher{root: root, tests: map[string][]string{}}
	for _, list := range lists {
		t.Run(list, func(t *testing.T) {
			data, err := fs.ReadFile(os.DirFS("."), list)
			if err != nil {
				t.Fatal(err)
			}
			for _, problem := range m.check(data) {
				t.Error(problem)
			}
		})
	}
}

// matcher checks cases against the code under root, keeping each
// package's test names.
type matcher struct {
	root  *os.Root
	tests map[string][]string
}

// check returns the problems of one list.
func (m *matcher) check(data []byte) []string {
	var cases []mutant
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cases); err != nil {
		return []string{"list does not parse: " + err.Error()}
	}
	var problems []string
	names := map[string]bool{}
	for i, c := range cases {
		label := fmt.Sprintf("case %d %q: ", i+1, c.Name)
		if names[c.Name] {
			problems = append(problems, label+"name used twice")
		}
		names[c.Name] = true
		for _, p := range m.caseProblems(c) {
			problems = append(problems, label+p)
		}
	}
	return problems
}

// caseProblems returns what is wrong with one case.
func (m *matcher) caseProblems(c mutant) []string {
	if c.Name == "" || c.File == "" || c.Package == "" || c.Old == "" {
		return []string{"name, file, package and old are required"}
	}
	var problems []string
	if c.Old == c.New {
		problems = append(problems, "new is the same as old")
	}
	src, err := m.root.ReadFile(c.File)
	if err != nil {
		return append(problems, "file: "+err.Error())
	}
	// A Windows checkout can have CRLF line endings; the cases use LF.
	if n := strings.Count(strings.ReplaceAll(string(src), "\r\n", "\n"), c.Old); n != 1 {
		problems = append(problems, fmt.Sprintf("old occurs %d times in %s, want once", n, c.File))
	}
	if c.Run != nil {
		problems = append(problems, m.runProblems(c.Package, *c.Run)...)
	}
	return problems
}

// runProblems reports each alternative of a -run pattern's top level
// that matches no test, fuzz target or example of the package.
func (m *matcher) runProblems(pkg, run string) []string {
	tests, err := m.testNames(pkg)
	if err != nil {
		return []string{"package: " + err.Error()}
	}
	var problems []string
	top, _, _ := strings.Cut(run, "/")
	for _, alt := range topAlternatives(top) {
		re, err := regexp.Compile(alt)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("run %q: %v", alt, err))
		case !slices.ContainsFunc(tests, re.MatchString):
			problems = append(problems, fmt.Sprintf("run %q matches no test in %s", alt, pkg))
		}
	}
	return problems
}

// topAlternatives splits a pattern at each | outside parentheses and
// brackets, so that ^(A|B)$ stays whole while A|B gives A and B.
func topAlternatives(pattern string) []string {
	var alts []string
	depth, start := 0, 0
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case '|':
			if depth == 0 {
				alts = append(alts, pattern[start:i])
				start = i + 1
			}
		}
	}
	return append(alts, pattern[start:])
}

// testNames returns the names of the tests, fuzz targets and examples
// in a package's test files, whatever their build tags.
func (m *matcher) testNames(pkg string) ([]string, error) {
	dir := path.Clean(pkg)
	if names, ok := m.tests[dir]; ok {
		return names, nil
	}
	files, err := fs.Glob(m.root.FS(), path.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	var names []string
	fset := token.NewFileSet()
	for _, f := range files {
		src, err := m.root.ReadFile(f)
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(fset, f, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			if name := fn.Name.Name; strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") ||
				strings.HasPrefix(name, "Example") {
				names = append(names, name)
			}
		}
	}
	m.tests[dir] = names
	return names, nil
}
