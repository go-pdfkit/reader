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
package budgetcheck

import (
	"fmt"
	"go/ast"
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

// Check parses and type-checks every package under root (subpackages included,
// test files, testdata, vendor and .git excluded) and returns one line per use
// of a forbidden function, "file:line: reader.Name", sorted, with the number of
// source files examined. A use is any identifier that denotes the function: a
// call, a function value, a call through an aliased or dot import.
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
	for _, names := range dirs {
		fset := token.NewFileSet()
		var parsed []*ast.File
		for _, f := range names {
			af, perr := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
			if perr != nil {
				return nil, 0, perr
			}
			parsed = append(parsed, af)
			files++
		}
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: imp, Error: func(error) {}}
		_, _ = conf.Check(parsed[0].Name.Name, fset, parsed, info)
		for id, obj := range info.Uses {
			if obj.Pkg() != nil && obj.Pkg().Path() == ReaderPath && bad[obj.Name()] {
				uses = append(uses, fmt.Sprintf("%s: reader.%s", fset.Position(id.Pos()), obj.Name()))
			}
		}
	}
	sort.Strings(uses)
	return uses, files, nil
}

// stubImporter gives the reader a package that holds the forbidden functions
// and every other import an empty one: the question is only which identifiers
// resolve to the reader's functions, and type errors elsewhere do not hide a use
// that resolved.
type stubImporter struct{ pkgs map[string]*types.Package }

var _ types.Importer = (*stubImporter)(nil)

func (s *stubImporter) Import(p string) (*types.Package, error) {
	if pkg, ok := s.pkgs[p]; ok {
		return pkg, nil
	}
	pkg := types.NewPackage(p, path.Base(p))
	if p == ReaderPath {
		sig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
		for _, n := range Forbidden {
			pkg.Scope().Insert(types.NewFunc(token.NoPos, pkg, n, sig))
		}
	}
	pkg.MarkComplete()
	s.pkgs[p] = pkg
	return pkg, nil
}
