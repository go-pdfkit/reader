package budgetcheck

import (
	"errors"
	"go/build"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

// depModule plants a module m holding files and returns an importer for one
// platform that resolves from it.
func depModule(t *testing.T, goos, goarch string, files map[string]string) *depImporter {
	t.Helper()
	dir := t.TempDir()
	plant(t, dir, "go.mod", "module m\n\ngo 1.27.4\n")
	for rel, src := range files {
		plant(t, dir, rel, src)
	}
	tags, err := toolTags([2]string{goos, goarch})
	if err != nil {
		t.Fatal(err)
	}
	ctxt := build.Default
	ctxt.Dir = dir
	ctxt.GOOS, ctxt.GOARCH, ctxt.ToolTags = goos, goarch, tags
	return newDepImporter(ctxt, newTypedCache(token.NewFileSet()))
}

func TestImporterImportResolvesLikeImportFrom(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{"dep/x.go": "package dep\n\nconst N = 1\n"})
	if p, err := d.Import("unsafe"); err != nil || p != types.Unsafe {
		t.Fatalf("unsafe: p=%v err=%v", p, err)
	}
	p, err := d.Import("m/dep")
	if err != nil || p.Scope().Lookup("N") == nil {
		t.Fatalf("m/dep: p=%v err=%v", p, err)
	}
}

// A dependency with no file for the platform is refused, and the error names
// the platform: where a package lives is found with the host's tags, its files
// are chosen with the platform's.
func TestImporterRefusesADependencyWithNoFileForThePlatform(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{"dep/x_windows.go": "package dep\n"})
	_, err := d.Import("m/dep")
	if err == nil || !strings.Contains(err.Error(), "linux/amd64") {
		t.Fatalf("err=%v", err)
	}
}

// An import cycle between dependencies is an error, not an endless recursion,
// and it reaches the importing package's error.
func TestImporterRefusesAnImportCycle(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{
		"a/a.go": "package a\n\nimport _ \"m/b\"\n",
		"b/b.go": "package b\n\nimport _ \"m/a\"\n",
	})
	_, err := d.Import("m/a")
	if err == nil || !strings.Contains(err.Error(), "import cycle through m/a") || !strings.Contains(err.Error(), `type-checking package "m/b" failed`) {
		t.Fatalf("err=%v", err)
	}
}

// A dependency that does not parse, or does not type-check, is refused with
// the error that says why.
func TestImporterRefusesABrokenDependency(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{
		"syntax/x.go": "package syntax\n\nfunc {\n",
		"types/x.go":  "package types\n\nvar A int = \"a\"\nvar B int = \"b\"\n",
	})
	if _, err := d.Import("m/syntax"); err == nil || !strings.Contains(err.Error(), "x.go") {
		t.Fatalf("syntax: err=%v", err)
	}
	_, err := d.Import("m/types")
	if err == nil || !strings.Contains(err.Error(), `type-checking package "m/types" failed`) || !strings.Contains(err.Error(), "x.go:3") {
		t.Fatalf("types: err=%v", err)
	}
}

// The Go tool's tags for a platform that cannot be read are an error, never
// the host's tags, and Check stops on it.
func TestUnreadableToolTagsAreAnError(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "x.go", "package p\n")
	toolTagsMu.Lock()
	saved, savedFn := toolTagsCache, goListToolTags
	toolTagsCache = map[[2]string][]string{}
	goListToolTags = func(string, string) ([]byte, error) { return nil, errors.New("no go command") }
	toolTagsMu.Unlock()
	defer func() {
		toolTagsMu.Lock()
		toolTagsCache, goListToolTags = saved, savedFn
		toolTagsMu.Unlock()
	}()
	_, _, err := Check(dir)
	if err == nil || !strings.Contains(err.Error(), "no go command") || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("err=%v", err)
	}
}

// A root whose absolute path cannot be made is an error: the imports would
// otherwise be resolved from wherever the program runs.
func TestAnUnresolvableRootIsAnError(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "x.go", "package p\n")
	saved := absPath
	absPath = func(string) (string, error) { return "", errors.New("no working directory") }
	defer func() { absPath = saved }()
	if _, _, err := Check(dir); err == nil || !strings.Contains(err.Error(), "no working directory") {
		t.Fatalf("err=%v", err)
	}
}
