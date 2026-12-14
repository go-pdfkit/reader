package budgetcheck

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// goListToolTags prints the tags the Go tool itself sets for a platform: the
// enabled GOEXPERIMENTs and the architecture feature levels. They differ from
// one GOARCH to another (regabiargs is on for arm64 and off for 386), so the
// host's build.Default.ToolTags select the wrong files of internal/abi for
// another architecture. A variable so that a test can make it unreadable.
var goListToolTags = func(goos, goarch string) ([]byte, error) {
	cmd := exec.Command("go", "list", "-f", `{{join context.ToolTags " "}}`, "unsafe")
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	return cmd.Output()
}

// absPath is filepath.Abs, a variable so that a test can make the working
// directory unreadable.
var absPath = filepath.Abs

var (
	toolTagsMu    sync.Mutex
	toolTagsCache = map[[2]string][]string{}
)

// toolTags returns the Go tool's own tags for a platform; a list it cannot read
// is an error, never the host's tags.
func toolTags(p [2]string) ([]string, error) {
	toolTagsMu.Lock()
	defer toolTagsMu.Unlock()
	if t, ok := toolTagsCache[p]; ok {
		return t, nil
	}
	out, err := goListToolTags(p[0], p[1])
	if err != nil {
		return nil, fmt.Errorf("budgetcheck: the Go tool's tags for %s/%s (go list) cannot be read: %w", p[0], p[1], err)
	}
	t := strings.Fields(string(out))
	toolTagsCache[p] = t
	return t, nil
}

// typedCache holds the packages type-checked during one Check, shared by every
// platform: a package's identity is its import path, its files, the sizes it is
// checked with and the identities of its imports, so two platforms that select
// the same files of the same dependencies get the same *types.Package. Most of
// the standard library is the same on most platforms; loading it once per
// platform made a Check take minutes.
type typedCache struct {
	fset *token.FileSet
	asts map[string]*ast.File
	pkgs map[string]*types.Package
	// dirs maps (import path, importing dir) to (resolved import path, dir).
	dirs map[[2]string][2]string
}

func newTypedCache(fset *token.FileSet) *typedCache {
	return &typedCache{fset: fset, asts: map[string]*ast.File{}, pkgs: map[string]*types.Package{}, dirs: map[[2]string][2]string{}}
}

// depEntry is one import path as one build context resolved it.
type depEntry struct {
	pkg  *types.Package
	key  string
	err  error
	busy bool
}

// depImporter loads the dependencies of the checked packages from source under
// one build context (cgo off). It never reads or writes build.Default.
type depImporter struct {
	ctxt     build.Context
	sizes    types.Sizes
	sizesKey string
	cache    *typedCache
	bps      map[[2]string]*build.Package
	bpErrs   map[[2]string]error
	byPath   map[string]*depEntry
}

func newDepImporter(ctxt build.Context, cache *typedCache) *depImporter {
	ctxt.CgoEnabled = false
	sizes := types.SizesFor("gc", ctxt.GOARCH)
	return &depImporter{
		ctxt:     ctxt,
		sizes:    sizes,
		sizesKey: fmt.Sprintf("%v", sizes),
		cache:    cache,
		bps:      map[[2]string]*build.Package{},
		bpErrs:   map[[2]string]error{},
		byPath:   map[string]*depEntry{},
	}
}

func (d *depImporter) Import(path string) (*types.Package, error) {
	return d.ImportFrom(path, "", 0)
}

func (d *depImporter) ImportFrom(path, dir string, _ types.ImportMode) (*types.Package, error) {
	p, _, err := d.load(path, dir)
	return p, err
}

func (d *depImporter) find(path, dir string) (*build.Package, error) {
	k := [2]string{path, dir}
	if bp, ok := d.bps[k]; ok {
		return bp, d.bpErrs[k]
	}
	bp, err := d.read(path, dir)
	d.bps[k], d.bpErrs[k] = bp, err
	return bp, err
}

// read locates a package, then reads its files under this platform. go/build
// resolves a module path only with the host's tool tags (it hands the lookup to
// the go command and refuses any other ToolTags), so the directory is found with
// them — where a package lives does not depend on the platform — and the files
// are then selected with the platform's own tags.
//
// Like go/build, read returns a non-nil package beside its error, so a caller
// that ignored the error would type-check an empty package and answer wrongly
// rather than crash: every error test then fails on its assertion.
func (d *depImporter) read(path, dir string) (*build.Package, error) {
	k := [2]string{path, dir}
	found, ok := d.cache.dirs[k]
	if !ok {
		loc := d.ctxt
		loc.GOOS, loc.GOARCH = build.Default.GOOS, build.Default.GOARCH
		loc.ToolTags = build.Default.ToolTags
		f, err := loc.Import(path, dir, build.FindOnly)
		if err != nil {
			return &build.Package{ImportPath: path}, err
		}
		found = [2]string{f.ImportPath, f.Dir}
		d.cache.dirs[k] = found
	}
	bp, err := d.ctxt.ImportDir(found[1], 0)
	if err != nil {
		return &build.Package{ImportPath: found[0]}, fmt.Errorf("package %s (%s) under %s/%s: %w", found[0], found[1], d.ctxt.GOOS, d.ctxt.GOARCH, err)
	}
	bp.ImportPath = found[0]
	return bp, nil
}

func (d *depImporter) load(path, dir string) (*types.Package, string, error) {
	if path == "unsafe" {
		return types.Unsafe, "unsafe", nil
	}
	bp, err := d.find(path, dir)
	if err != nil {
		return nil, "", err
	}
	if e := d.byPath[bp.ImportPath]; e != nil {
		if e.busy {
			return nil, "", fmt.Errorf("import cycle through %s", bp.ImportPath)
		}
		return e.pkg, e.key, e.err
	}
	e := &depEntry{busy: true}
	d.byPath[bp.ImportPath] = e
	e.pkg, e.key, e.err = d.check(bp)
	e.busy = false
	return e.pkg, e.key, e.err
}

// check type-checks one dependency after its imports; the first type error is
// returned, as for the checked packages.
//
// The context has cgo off, so go/build files every file that imports "C" under
// IgnoredGoFiles and drops its imports (go/build build.go, "Ignore imports and
// embeds from cgo files if cgo is disabled"): bp.CgoFiles is empty and "C" is
// never among bp.Imports. A package made only of cgo files has no Go files
// under this context and ImportDir refused it in read.
func (d *depImporter) check(bp *build.Package) (*types.Package, string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", bp.ImportPath, d.sizesKey)
	for _, imp := range bp.Imports {
		_, k, err := d.load(imp, bp.Dir)
		if err != nil {
			return nil, "", fmt.Errorf("type-checking package %q failed: %w", bp.ImportPath, err)
		}
		fmt.Fprintf(h, "%s=%s\x00", imp, k)
	}
	var parsed []*ast.File
	for _, f := range bp.GoFiles {
		full := filepath.Join(bp.Dir, f)
		fmt.Fprintf(h, "%s\x00", full)
		af := d.cache.asts[full]
		if af == nil {
			var err error
			if af, err = parser.ParseFile(d.cache.fset, full, nil, parser.SkipObjectResolution); err != nil {
				return nil, "", err
			}
			d.cache.asts[full] = af
		}
		parsed = append(parsed, af)
	}
	key := hex.EncodeToString(h.Sum(nil))
	if p := d.cache.pkgs[key]; p != nil {
		return p, key, nil
	}
	var first error
	conf := types.Config{
		Importer: d,
		Sizes:    d.sizes,
		Error: func(e error) {
			if first == nil {
				first = e
			}
		},
	}
	p, _ := conf.Check(bp.ImportPath, d.cache.fset, parsed, nil)
	if first != nil {
		return nil, "", fmt.Errorf("type-checking package %q failed (%w)", bp.ImportPath, first)
	}
	d.cache.pkgs[key] = p
	return p, key, nil
}
