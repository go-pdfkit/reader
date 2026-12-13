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
// The check also refuses a ContentScanner whose budget is replaced by the zero
// value: s.SetDecodeBudget(reader.DecodeBudget{}) unbinds the scanner from the
// document's ceiling just as a package-level decoder does.
//
// A gate that cannot read refuses. A file that does not parse, a package that
// does not type-check (beyond the references the stub importer cannot resolve
// by design) and a directory that cannot be listed are errors that name the
// file, never a silent pass. Build constraints are honoured, for each of the
// platforms in Platforms: a file that no platform selects is not examined, and a
// file that any platform selects is.
package budgetcheck

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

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

// Platforms are the GOOS/GOARCH pairs whose build constraints are evaluated: a
// source file is examined if any of them selects it.
var Platforms = [][2]string{
	{"linux", "amd64"}, {"linux", "386"}, {"darwin", "arm64"}, {"windows", "amd64"},
	{"freebsd", "amd64"}, {"js", "wasm"}, {"wasip1", "wasm"}, {"aix", "ppc64"},
}

// Check parses and type-checks every package under root (subpackages included,
// test files, testdata, vendor and .git excluded) and returns one line per use
// of a forbidden function, "file:line: reader.Name", sorted, with the number of
// source files examined. A use is any identifier that denotes the function: a
// call, a function value, a call through an aliased or dot import; a zero-value
// DecodeBudget given to a ContentScanner's SetDecodeBudget is a use too.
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
	imp := &stubImporter{pkgs: map[string]*types.Package{}}
	seen := map[string]bool{}
	counted := map[string]bool{}
	for dir, names := range dirs {
		for _, plat := range Platforms {
			ctxt := build.Default
			ctxt.GOOS, ctxt.GOARCH = plat[0], plat[1]
			ctxt.CgoEnabled = true
			fset := token.NewFileSet()
			groups := map[string][]*ast.File{}
			for _, f := range names {
				ok, merr := ctxt.MatchFile(dir, filepath.Base(f))
				if merr != nil {
					return nil, 0, fmt.Errorf("%s: %w", f, merr)
				}
				if !ok {
					continue
				}
				counted[f] = true
				af, perr := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
				if perr != nil {
					return nil, 0, perr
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
		Uses:       map[*ast.Ident]types.Object{},
		Types:      map[ast.Expr]types.TypeAndValue{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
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
	for _, f := range parsed {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			// A call whose function is not a selector gives a nil key, which
			// selects nothing.
			sel, _ := call.Fun.(*ast.SelectorExpr)
			s := info.Selections[sel]
			if s == nil || s.Obj().Name() != "SetDecodeBudget" || s.Obj().Pkg().Path() != ReaderPath {
				return true
			}
			lit, ok := call.Args[0].(*ast.CompositeLit)
			if !ok || len(lit.Elts) != 0 {
				return true
			}
			if nt, ok := info.Types[lit].Type.(*types.Named); ok && nt.Obj().Name() == "DecodeBudget" {
				uses = append(uses, fmt.Sprintf("%s: reader.SetDecodeBudget(reader.DecodeBudget{})", fset.Position(call.Pos())))
			}
			return true
		})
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

// stubType reports whether t is a type the stub importer made: the shared
// signature of the forbidden functions, or a named type of a stubbed package
// (possibly behind a pointer).
func (s *stubImporter) stubType(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if t == types.Type(s.sig) {
		return true
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && s.pkgs[n.Obj().Pkg().Path()] == n.Obj().Pkg()
}

// stubImporter gives the reader a package that holds the forbidden functions
// and the types the scanner rule needs, and every other import an empty one: the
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
		named := func(n string) *types.Named {
			tn := types.NewTypeName(token.NoPos, pkg, n, nil)
			nt := types.NewNamed(tn, types.NewStruct(nil, nil), nil)
			pkg.Scope().Insert(tn)
			return nt
		}
		budget, scanner, doc := named("DecodeBudget"), named("ContentScanner"), named("Document")
		scanner.AddMethod(types.NewFunc(token.NoPos, pkg, "SetDecodeBudget", types.NewSignatureType(
			types.NewVar(token.NoPos, pkg, "s", types.NewPointer(scanner)), nil, nil,
			types.NewTuple(types.NewVar(token.NoPos, pkg, "b", budget)), nil, false)))
		doc.AddMethod(types.NewFunc(token.NoPos, pkg, "ContentScanner", types.NewSignatureType(
			types.NewVar(token.NoPos, pkg, "d", types.NewPointer(doc)), nil, nil,
			types.NewTuple(types.NewVar(token.NoPos, pkg, "data", types.NewSlice(types.Typ[types.Byte]))),
			types.NewTuple(types.NewVar(token.NoPos, pkg, "", types.NewPointer(scanner))), false)))
	}
	pkg.MarkComplete()
	s.pkgs[p] = pkg
	return pkg, nil
}
