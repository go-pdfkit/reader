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
// does not type-check (every import is loaded from source with its real types,
// and no type error is tolerated), a directory that cannot be listed, the platform list the Go tool
// cannot give, and a file that no platform and no tag selects (so that it
// cannot be examined) are errors that name the file, never a silent pass. So is
// a dependency made only of files that import "C": dependencies are loaded with
// cgo off, even for the combinations that have it on, and such a tree is refused
// although go build accepts it.
//
// Build constraints are honoured for EVERY GOOS/GOARCH pair `go tool dist list`
// names, with cgo on and off, and for every combination of the custom tags the
// tree's own constraints mention (at most maxTags per directory): a file that
// any combination selects is examined. Only a constraint that REQUIRES the tag
// "ignore" (ignore, ignore && linux...), which the go command never satisfies,
// keeps a file out; "ignore" is never set, so a file that merely mentions it
// (ignore || go1.99, !ignore && go1.99) must still be selected by some
// combination or it is refused.
//
// The uses are looked for in the packages under root AND in every LOCAL package
// they import: one that is neither in the module cache nor part of the reader —
// a package under testdata, behind a symbolic link, in a nested module or in a
// directory a replace directive points at. A wrapper that calls a forbidden
// function there is found where it calls it. A module from the module cache is
// a published dependency with its own gate, and its uses are not reported; the
// same module copied under vendor is made of local packages, which are examined
// under every rule above (maxTags included), except the reader's own, which is
// exempt wherever it is. Which module a package belongs to is the go command's
// answer.
//
// What this is for: catching an ACCIDENTAL use, in a tree whose authors want the
// gate to hold. It is not a barrier against an author who means to get past it,
// and these are not seen: a wrapper published as a module of its own and read
// from the module cache; a copy of the reader under another module path, or a
// changed one a replace directive puts in its place; a file built by hand with
// -tags ignore; assembly; a function reached through reflection or unsafe; a
// tree built in GOPATH mode. The bound itself is kept by the reader's Document
// methods, not by this package.
//
// A //go:linkname whose target is a forbidden function is a use; one that
// names any other symbol of the reader is an error, since it reaches the
// reader's internals past every check.
//
// Check walks the tree it is given and runs the go command there, never in the
// working directory. It also reads what that tree imports: the standard library,
// the module cache and the directories replace directives name. It runs on the caller's own source, not on a tree an
// attacker hands it: it sets no time bound of its own, and the caller's test
// timeout is the one that applies.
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
// It runs in dir, the checked tree, so that a go.mod (or a toolchain line) of
// the working directory plays no part. A variable so that a test can make the
// tool unreadable.
var distList = func(dir string) ([]byte, error) {
	cmd := exec.Command("go", "tool", "dist", "list")
	cmd.Dir = dir
	return cmd.Output()
}

// platforms returns every GOOS/GOARCH pair the Go tool, run in dir, can build
// for; none, or a list it cannot read, is an error.
func platforms(dir string) ([][2]string, error) {
	out, err := distList(dir)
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

// requiresIgnore reports whether e is false whenever the tag "ignore" is: the
// go command never sets it, so a file whose constraint requires it is never
// built. A mention under a negation or beside an alternative does not count.
func requiresIgnore(e constraint.Expr) bool {
	switch e := e.(type) {
	case *constraint.AndExpr:
		return requiresIgnore(e.X) || requiresIgnore(e.Y)
	case *constraint.OrExpr:
		return requiresIgnore(e.X) && requiresIgnore(e.Y)
	case *constraint.TagExpr:
		return e.Tag == "ignore"
	}
	return false
}

// fileTags returns the tags a source file's build constraints mention, and
// whether its constraint requires "ignore" (so that no build ever selects it).
// "ignore" itself is never among the tags: it is never set.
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
			if e.Tag != "ignore" {
				tags = append(tags, e.Tag)
			}
		}
	}
	// A //go:build line, when there is one, is the constraint and the // +build
	// lines are not read (go/build does the same); otherwise every // +build line
	// must hold.
	var goBuild, plusBuild []constraint.Expr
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
			if constraint.IsGoBuild(c.Text) {
				goBuild = append(goBuild, e)
			} else {
				plusBuild = append(plusBuild, e)
			}
		}
	}
	effective := goBuild
	if len(goBuild) == 0 {
		effective = plusBuild
	}
	for _, e := range effective {
		if requiresIgnore(e) {
			ignore = true
		}
	}
	return tags, ignore, nil
}

// importsC reports whether a parsed file imports "C".
func importsC(af *ast.File) bool {
	for _, i := range af.Imports {
		if i.Path.Value == `"C"` || i.Path.Value == "`C`" {
			return true
		}
	}
	return false
}

// Check parses and type-checks every package under root (subpackages included,
// test files, testdata, vendor and .git excluded) and returns one line per use
// of a forbidden function, "file:line: reader.Name", sorted, with the number of
// source files examined (those of the local dependencies included). A use is
// any identifier that denotes the function: a call, a function value, a call
// through an aliased or dot import, in a package under root or in a local
// package one of them imports, directly or not (testdata included: a package
// that is imported is examined wherever it lives, under its own build
// constraints, as if it were under root).
// A file that does not parse or a package that does not type-check is an error
// naming it.
//
// The dependencies are loaded from source under each platform's own build
// context, with the tags the Go tool sets for it (go list), never the host's;
// build.Default is neither read for them nor changed.
func Check(root string) (uses []string, files int, err error) {
	// go/build resolves a module path by running the go command in ctxt.Dir,
	// and in the caller's working directory when Dir is empty: the imports of
	// the checked tree must be resolved from that tree's module, not from
	// wherever the program happens to run. The tree is walked by its absolute
	// path, the one go/build gives the local dependencies, so that a package
	// both walked and imported is checked once.
	modDir, err := absPath(root)
	if err != nil {
		return nil, 0, err
	}
	dirs := map[string][]string{}
	err = filepath.WalkDir(modDir, func(p string, e fs.DirEntry, werr error) error {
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
	plats, err := platforms(modDir)
	if err != nil {
		return nil, 0, err
	}
	mc, err := modCache(modDir)
	if err != nil {
		return nil, 0, err
	}
	seen := map[string]bool{}
	counted := map[string]bool{}
	fset := token.NewFileSet()
	asts := map[string]*ast.File{}
	// One importer per GOOS/GOARCH/tags (cgo is off for the dependencies
	// whatever the checked combination says), all sharing the packages whose
	// files, sizes and imports are the same.
	cache := newTypedCache(fset, mc)
	cache.modDir = modDir
	bad := cache.bad
	importers := map[string]*depImporter{}
	tools := map[[2]string][]string{}
	for _, p := range plats {
		if tools[p], err = toolTags(modDir, p); err != nil {
			return nil, 0, err
		}
	}
	// checkDir checks one directory's non-test files under every platform, cgo
	// on and off, and every combination of the custom tags THEY mention.
	checkDir := func(dir string, names []string) error {
		sort.Strings(names)
		// The custom tags this directory's constraints mention, and the files
		// that say "ignore" (which no combination selects).
		tagSet := map[string]bool{}
		ignored := map[string]bool{}
		for _, f := range names {
			tags, ignore, terr := fileTags(f)
			if terr != nil {
				return terr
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
			return fmt.Errorf("budgetcheck: %s mentions %d custom build tags (%s), more than the %d whose combinations are checked", dir, len(custom), strings.Join(custom, " "), maxTags)
		}
		checked := map[string]bool{}
		for _, plat := range plats {
			for _, cgo := range []bool{true, false} {
				for mask := 0; mask < 1<<len(custom); mask++ {
					ctxt := build.Default
					ctxt.Dir = modDir
					ctxt.GOOS, ctxt.GOARCH, ctxt.CgoEnabled = plat[0], plat[1], cgo
					ctxt.ToolTags = tools[plat]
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
						if ok, _ := ctxt.MatchFile(dir, filepath.Base(f)); !ok {
							continue
						}
						af := asts[f]
						if af == nil {
							var perr error
							if af, perr = parser.ParseFile(fset, f, nil, parser.SkipObjectResolution|parser.ParseComments); perr != nil {
								return perr
							}
							asts[f] = af
						}
						// With cgo off the go command leaves out every file that
						// imports "C", constrained or not; MatchFile does not.
						if cgo || !importsC(af) {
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
						groups[af.Name.Name] = append(groups[af.Name.Name], af)
					}
					ikey := ctxt.GOOS + "/" + ctxt.GOARCH + "/" + strings.Join(ctxt.BuildTags, ",")
					imp := importers[ikey]
					if imp == nil {
						imp = newDepImporter(ctxt, cache)
						importers[ikey] = imp
					}
					for pkgName, parsed := range groups {
						found, cerr := checkPackage(ctxt, imp, fset, pkgName, parsed, bad)
						if cerr != nil {
							return cerr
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
				return fmt.Errorf("budgetcheck: %s is selected by no platform and no combination of its tags, so it cannot be examined", f)
			}
		}
		return nil
	}
	walked := make([]string, 0, len(dirs))
	for dir := range dirs {
		walked = append(walked, dir)
	}
	sort.Strings(walked)
	done := map[string]bool{}
	for _, dir := range walked {
		done[dir] = true
		if err := checkDir(dir, dirs[dir]); err != nil {
			return nil, 0, err
		}
	}
	// Every local package the checked ones import, directly or not, is checked
	// as if it were walked: under its OWN tags, every platform and cgo on and
	// off, never only under the combinations of the package that imports it. A
	// package found while checking one is checked in turn.
	pending := func() []string {
		var next []string
		for dir := range cache.localDirs {
			if !done[dir] {
				next = append(next, dir)
			}
		}
		sort.Strings(next)
		return next
	}
	for next := pending(); len(next) > 0; next = pending() {
		for _, dir := range next {
			done[dir] = true
			names, lerr := goFiles(dir)
			if lerr != nil {
				return nil, 0, lerr
			}
			if err := checkDir(dir, names); err != nil {
				return nil, 0, err
			}
		}
	}
	files = len(counted)
	sort.Strings(uses)
	return uses, files, nil
}

// checkPackage type-checks one package against the REAL types of everything it
// imports, loaded from source under the build context ctxt, and returns its
// uses. Any type error at all is returned: there is no tolerance list.
func checkPackage(ctxt build.Context, imp *depImporter, fset *token.FileSet, name string, parsed []*ast.File, bad map[string]bool) ([]string, error) {
	// The dependencies are loaded by imp with cgo off: a cgo package of the
	// standard library has a pure Go variant, and running the cgo tool for a
	// platform other than the host's cannot work; a dependency that needs cgo to
	// type-check is an error here, not a pass.
	info := &types.Info{
		Uses: map[*ast.Ident]types.Object{},
	}
	var first error
	conf := types.Config{
		// imp is shared by every package checked under the same GOOS/GOARCH/tags.
		Importer: imp,
		Sizes:    types.SizesFor("gc", ctxt.GOARCH),
		// import "C" in the checked files resolves to nothing the tool can read
		// without running cgo; the references through it are the only ones that
		// are not checked.
		FakeImportC: true,
		Error: func(e error) {
			if first == nil {
				first = e
			}
		},
	}
	_, _ = conf.Check(name, fset, parsed, info)
	if first != nil {
		return nil, fmt.Errorf("budgetcheck: package %s does not type-check under %s/%s: %w", name, ctxt.GOOS, ctxt.GOARCH, first)
	}
	return scan(fset, parsed, info, bad)
}

// scan returns the uses of a forbidden function in files type-checked into
// info: every identifier that denotes one, and every //go:linkname that names
// one. A //go:linkname to any other symbol of the reader is an error.
func scan(fset *token.FileSet, files []*ast.File, info *types.Info, bad map[string]bool) ([]string, error) {
	var uses []string
	for id, obj := range info.Uses {
		if obj.Pkg() != nil && obj.Pkg().Path() == ReaderPath && bad[obj.Name()] {
			uses = append(uses, fmt.Sprintf("%s: reader.%s", fset.Position(id.Pos()), obj.Name()))
		}
	}
	for _, f := range files {
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				fields := strings.Fields(c.Text)
				if len(fields) < 3 || fields[0] != "//go:linkname" {
					continue
				}
				name, ok := strings.CutPrefix(fields[2], ReaderPath+".")
				if !ok {
					continue
				}
				if !bad[name] {
					return nil, fmt.Errorf("budgetcheck: %s: //go:linkname to %s reaches the reader's internals past every check", fset.Position(c.Pos()), fields[2])
				}
				uses = append(uses, fmt.Sprintf("%s: reader.%s", fset.Position(c.Pos()), name))
			}
		}
	}
	return uses, nil
}
