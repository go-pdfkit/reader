// Package budgetcheck finds the uses of the reader's uncharged package-level
// decoders in a source tree.
//
// The reader's package-level Decode*, Operations* and NewContentScanner take a
// budget of their own (or none) and charge nothing to a document's delivery
// ceiling, so a consumer that calls them walks around the bound that every
// Document method keeps. A test that greps for the text "reader.Decode(" sees
// neither a function value (f := reader.Operations), an aliased import
// (r.Decode(...)), a dot import, nor a subpackage. This package resolves every
// identifier with go/types instead, so the question asked is "does this
// identifier denote one of those functions", not "does this line contain a
// string".
//
// The check does NOT look at what a consumer gives to SetDecodeBudget. That
// rule was a pattern, and every round found a spelling around it (a variable, a
// parenthesised literal, a method value...); the reader now holds the property
// itself: a zero field of a DecodeBudget means the default for that field, never
// "unlimited", and a ContentScanner made by a Document stays bound to the
// document's delivery ceiling whatever budget it is given. There is no
// spelling of the zero value that unbinds it, so there is nothing to match.
//
// A gate that cannot read refuses. A file that does not parse, a package that
// does not type-check (beyond the references the stub importer cannot resolve
// by design), a directory that cannot be listed, the platform list the Go tool
// cannot give, and a file that no platform and no tag selects (so that it
// cannot be examined) are errors that name the file, never a silent pass.
//
// Build constraints are honoured for EVERY GOOS/GOARCH pair `go tool dist list`
// names, with cgo on and off, and for every combination of the custom tags the
// tree's own constraints mention (at most maxTags per directory): a file that
// any combination selects is examined. Only the tag "ignore", which the go
// command never satisfies, keeps a file out.
package budgetcheck

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// maxTags is the most custom build tags one directory may mention: its
// combinations are enumerated, and 2^maxTags of them are checked per platform.
const maxTags = 6

// ReaderPath is the import path of the reader.
const ReaderPath = "github.com/go-pdfkit/reader"

// Forbidden are the package-level functions of the reader that decode or scan
// without being charged to a document's delivery ceiling. Each one is a Document
// method (or has one) that is.
var Forbidden = []string{
	"Decode", "DecodeRecovering", "DecodeRecoveringLimit", "DecodeRecoveringBudget",
	"DecodeBudgeted", "DecodeStream", "DecodeStreamRecovering",
	"NewContentScanner", "Operations", "OperationsBudget",
}

// distList is the platform list, as the Go tool prints it ("os/arch" per line).
// A variable so that a test can make the tool unreadable.
var distList = func() ([]byte, error) {
	return exec.Command("go", "tool", "dist", "list").Output()
}

// platforms returns every GOOS/GOARCH pair the Go tool can build for; none, or
// a list it cannot read, is an error.
func platforms() ([][2]string, error) {
	out, err := distList()
	if err != nil {
		return nil, fmt.Errorf("budgetcheck: the platform list (go tool dist list) cannot be read: %w", err)
	}
	var ps [][2]string
	for _, l := range strings.Fields(string(out)) {
		goos, goarch, ok := strings.Cut(l, "/")
		if !ok {
			return nil, fmt.Errorf("budgetcheck: go tool dist list gave %q, not os/arch", l)
		}
		ps = append(ps, [2]string{goos, goarch})
	}
	if len(ps) == 0 {
		return nil, fmt.Errorf("budgetcheck: go tool dist list names no platform")
	}
	return ps, nil
}

// fileTags returns the tags a source file's build constraints mention, and
// whether it says "ignore".
func fileTags(f string) (tags []string, ignore bool, err error) {
	af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ParseComments|parser.PackageClauseOnly)
	if err != nil {
		return nil, false, err
	}
	var walk func(constraint.Expr)
	walk = func(e constraint.Expr) {
		switch e := e.(type) {
		case *constraint.AndExpr:
			walk(e.X)
			walk(e.Y)
		case *constraint.OrExpr:
			walk(e.X)
			walk(e.Y)
		case *constraint.NotExpr:
			walk(e.X)
		case *constraint.TagExpr:
			if e.Tag == "ignore" {
				ignore = true
			} else {
				tags = append(tags, e.Tag)
			}
		}
	}
	for _, cg := range af.Comments {
		// PackageClauseOnly stops the parser at the package clause, so these
		// are the comments before it: the only place a constraint counts.
		for _, c := range cg.List {
			if !constraint.IsGoBuild(c.Text) && !constraint.IsPlusBuild(c.Text) {
				continue
			}
			e, perr := constraint.Parse(c.Text)
			if perr != nil {
				return nil, false, fmt.Errorf("%s: %w", f, perr)
			}
			walk(e)
		}
	}
	return tags, ignore, nil
}

// Check parses and type-checks every package under root (subpackages included,
// test files, testdata, vendor and .git excluded) and returns one line per use
// of a forbidden function, "file:line: reader.Name", sorted, with the number of
// source files examined. A use is any identifier that denotes the function: a
// call, a function value, a call through an aliased or dot import.
// A file that does not parse or a package that does not type-check is an error
// naming it.
func Check(root string) (uses []string, files int, err error) {
	dirs := map[string][]string{}
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if e.IsDir() {
			switch e.Name() {
			case ".git", "testdata", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			dirs[filepath.Dir(p)] = append(dirs[filepath.Dir(p)], p)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	bad := map[string]bool{}
	for _, n := range Forbidden {
		bad[n] = true
	}
	plats, err := platforms()
	if err != nil {
		return nil, 0, err
	}
	imp := &stubImporter{pkgs: map[string]*types.Package{}}
	seen := map[string]bool{}
	counted := map[string]bool{}
	fset := token.NewFileSet()
	asts := map[string]*ast.File{}
	for dir, names := range dirs {
		sort.Strings(names)
		// The custom tags this directory's constraints mention, and the files
		// that say "ignore" (which no combination selects).
		tagSet := map[string]bool{}
		ignored := map[string]bool{}
		for _, f := range names {
			tags, ignore, terr := fileTags(f)
			if terr != nil {
				return nil, 0, terr
			}
			ignored[f] = ignore
			for _, t := range tags {
				tagSet[t] = true
			}
		}
		for _, p := range plats {
			delete(tagSet, p[0])
			delete(tagSet, p[1])
		}
		for _, t := range []string{"cgo", "unix", "gc", "gccgo"} {
			delete(tagSet, t)
		}
		var custom []string
		for t := range tagSet {
			if !strings.HasPrefix(t, "go1.") {
				custom = append(custom, t)
			}
		}
		sort.Strings(custom)
		if len(custom) > maxTags {
			return nil, 0, fmt.Errorf("budgetcheck: %s mentions %d custom build tags (%s), more than the %d whose combinations are checked", dir, len(custom), strings.Join(custom, " "), maxTags)
		}
		checked := map[string]bool{}
		for _, plat := range plats {
			for _, cgo := range []bool{true, false} {
				for mask := 0; mask < 1<<len(custom); mask++ {
					ctxt := build.Default
					ctxt.GOOS, ctxt.GOARCH, ctxt.CgoEnabled = plat[0], plat[1], cgo
					ctxt.BuildTags = nil
					for i, t := range custom {
						if mask&(1<<i) != 0 {
							ctxt.BuildTags = append(ctxt.BuildTags, t)
						}
					}
					var chosen []string
					for _, f := range names {
						// MatchFile fails only on a file it cannot read or whose
						// constraint it cannot parse; fileTags refused both above.
						if ok, _ := ctxt.MatchFile(dir, filepath.Base(f)); ok {
							chosen = append(chosen, f)
						}
					}
					key := strings.Join(chosen, "\x00")
					if checked[key] {
						continue
					}
					checked[key] = true
					groups := map[string][]*ast.File{}
					for _, f := range chosen {
						counted[f] = true
						af := asts[f]
						if af == nil {
							var perr error
							if af, perr = parser.ParseFile(fset, f, nil, parser.SkipObjectResolution); perr != nil {
								return nil, 0, perr
							}
							asts[f] = af
						}
						groups[af.Name.Name] = append(groups[af.Name.Name], af)
					}
					for pkgName, parsed := range groups {
						found, cerr := checkPackage(imp, fset, pkgName, parsed, bad)
						if cerr != nil {
							return nil, 0, cerr
						}
						for _, u := range found {
							if !seen[u] {
								seen[u] = true
								uses = append(uses, u)
							}
						}
					}
				}
			}
		}
		for _, f := range names {
			if !counted[f] && !ignored[f] {
				return nil, 0, fmt.Errorf("budgetcheck: %s is selected by no platform and no combination of its tags, so it cannot be examined", f)
			}
		}
	}
	files = len(counted)
	sort.Strings(uses)
	return uses, files, nil
}

// checkPackage type-checks one package and returns its uses. Any type error
// that is not an unresolved reference into a stubbed import is returned.
func checkPackage(imp *stubImporter, fset *token.FileSet, name string, parsed []*ast.File, bad map[string]bool) ([]string, error) {
	dot := false
	for _, f := range parsed {
		for _, is := range f.Imports {
			if is.Name != nil && is.Name.Name == "." {
				dot = true
			}
		}
	}
	info := &types.Info{
		Uses: map[*ast.Ident]types.Object{},
	}
	var errs []types.Error
	conf := types.Config{Importer: imp, Error: func(e error) {
		errs = append(errs, e.(types.Error)) // go/types reports only types.Error
	}}
	_, _ = conf.Check(name, fset, parsed, info)
	for _, te := range errs {
		if !stubbed(te, dot, parsed, info, imp) {
			return nil, fmt.Errorf("budgetcheck: package %s does not type-check: %w", name, te)
		}
	}
	var uses []string
	for id, obj := range info.Uses {
		if obj.Pkg() != nil && obj.Pkg().Path() == ReaderPath && bad[obj.Name()] {
			uses = append(uses, fmt.Sprintf("%s: reader.%s", fset.Position(id.Pos()), obj.Name()))
		}
	}
	return uses, nil
}

// stubbed reports whether a type error is only the stub importer's doing: it
// lies inside a statement (or a variable declaration) that names an imported
// package, whose members the stubs do not hold and whose signatures they do not
// state, or it is an unqualified name where a dot import stands. Any other
// error is the tree's own and refuses the check.
func stubbed(te types.Error, dot bool, files []*ast.File, info *types.Info, imp *stubImporter) bool {
	if dot && strings.HasPrefix(te.Msg, "undefined: ") {
		return true
	}
	var inner ast.Node
	for _, f := range files {
		if f.FileStart > te.Pos || te.Pos >= f.FileEnd {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n.(type) {
			case ast.Stmt, *ast.ValueSpec, *ast.Field, *ast.TypeSpec:
				if n.Pos() <= te.Pos && te.Pos < n.End() {
					inner = n
				}
			}
			return n != nil && n.Pos() <= te.Pos && te.Pos < n.End()
		})
	}
	if inner == nil {
		return false
	}
	named := false
	ast.Inspect(inner, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			obj := info.Uses[id]
			if pn, ok := obj.(*types.PkgName); ok && imp.pkgs[pn.Imported().Path()] == pn.Imported() {
				named = true
			} else if obj != nil && imp.stubType(obj.Type()) {
				named = true
			}
		}
		return !named
	})
	return named
}

// stubType reports whether t is the shared signature the stub importer gave the
// forbidden functions.
func (s *stubImporter) stubType(t types.Type) bool { return t == types.Type(s.sig) }

// stubImporter gives the reader a package that holds the forbidden functions,
// and every other import an empty one: the
// question is only which identifiers resolve to the reader's functions, and
// references the stubs cannot resolve do not hide a use that resolved.
type stubImporter struct {
	pkgs map[string]*types.Package
	sig  *types.Signature
}

var _ types.Importer = (*stubImporter)(nil)

func (s *stubImporter) Import(p string) (*types.Package, error) {
	if pkg, ok := s.pkgs[p]; ok {
		return pkg, nil
	}
	pkg := types.NewPackage(p, path.Base(p))
	if p == ReaderPath {
		s.sig = types.NewSignatureType(nil, nil, nil, nil, nil, false)
		for _, n := range Forbidden {
			pkg.Scope().Insert(types.NewFunc(token.NoPos, pkg, n, s.sig))
		}
	}
	pkg.MarkComplete()
	s.pkgs[p] = pkg
	return pkg, nil
}
