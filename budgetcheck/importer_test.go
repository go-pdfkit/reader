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
	tags, err := toolTags(dir, [2]string{goos, goarch})
	if err != nil {
		t.Fatal(err)
	}
	ctxt := build.Default
	ctxt.Dir = dir
	ctxt.GOOS, ctxt.GOARCH, ctxt.ToolTags = goos, goarch, tags
	return newDepImporter(ctxt, newTypedCache(token.NewFileSet(), ""))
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
	toolTagsCache = map[[3]string][]string{}
	goListToolTags = func(string, string, string) ([]byte, error) { return nil, errors.New("no go command") }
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

// noPanic runs f and turns a panic into a failed assertion, so a guard whose
// deletion would crash the code after it is held by what the test asserts, not
// by the crash.
func noPanic(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panicked instead of returning an error: %v", r)
		}
	}()
	f()
}

// The tags of one platform are asked of the Go tool once per process: every
// later Check reads them from the cache.
func TestToolTagsAreAskedOncePerPlatform(t *testing.T) {
	toolTagsMu.Lock()
	saved, savedFn := toolTagsCache, goListToolTags
	toolTagsCache = map[[3]string][]string{}
	calls := 0
	goListToolTags = func(string, string, string) ([]byte, error) { calls++; return []byte("a b"), nil }
	toolTagsMu.Unlock()
	defer func() {
		toolTagsMu.Lock()
		toolTagsCache, goListToolTags = saved, savedFn
		toolTagsMu.Unlock()
	}()
	p := [2]string{"linux", "amd64"}
	for i := 0; i < 2; i++ {
		tags, err := toolTags("x", p)
		if err != nil || strings.Join(tags, " ") != "a b" {
			t.Fatalf("call %d: tags=%v err=%v", i, tags, err)
		}
	}
	if calls != 1 {
		t.Fatalf("go list ran %d times for one platform, want 1", calls)
	}
}

// A package found once is not read again: the second lookup returns the same
// *build.Package.
func TestImporterFindsAPackageOnce(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{"dep/x.go": "package dep\n"})
	a, err := d.find("m/dep", "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.find("m/dep", "")
	if err != nil || a != b {
		t.Fatalf("second find: same=%v err=%v", a == b, err)
	}
}

// A package the go command cannot locate is refused with the locating error,
// before any platform's files are read, and no directory is remembered for it.
func TestImporterRefusesAPackageItCannotLocate(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{"dep/x.go": "package dep\n"})
	var err error
	noPanic(t, func() { _, _, err = d.load("m/missing", "") })
	if err == nil || !strings.Contains(err.Error(), "m/missing") || strings.Contains(err.Error(), "under linux/amd64") {
		t.Fatalf("err=%v", err)
	}
	if len(d.cache.dirs) != 0 {
		t.Fatalf("a package that was not found has a directory: %v", d.cache.dirs)
	}
}

// The error of a dependency's dependency reaches the importing package intact:
// the go/build error is still what errors.As finds, not a type checker's
// "could not import" message.
func TestImporterKeepsTheErrorOfADeepDependency(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{
		"a/a.go":         "package a\n\nimport _ \"m/b\"\n",
		"b/b.go":         "package b\n\nimport _ \"m/c\"\n",
		"c/c_windows.go": "package c\n",
	})
	_, err := d.Import("m/a")
	var nogo *build.NoGoError
	if !errors.As(err, &nogo) || !strings.Contains(err.Error(), `type-checking package "m/a" failed`) {
		t.Fatalf("err=%v", err)
	}
}

// Two platforms that select the same files of the same dependency share one
// *types.Package: the cache is keyed by what makes a package, not by platform.
func TestImporterSharesAPackageAcrossPlatforms(t *testing.T) {
	d := depModule(t, "linux", "amd64", map[string]string{"dep/x.go": "package dep\n\nconst N = 1\n"})
	d2 := newDepImporter(d.ctxt, d.cache)
	a, err := d.Import("m/dep")
	if err != nil {
		t.Fatal(err)
	}
	b, err := d2.Import("m/dep")
	if err != nil || a != b {
		t.Fatalf("second importer: same=%v err=%v", a == b, err)
	}
}

// A file that cannot be read, or does not parse, is an error from fileTags,
// not a crash and not a file with no constraint.
func TestFileTagsOfAnUnreadableFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	plant(t, dir, "bad.go", "not go\n")
	for _, f := range []string{dir + "/missing.go", dir + "/bad.go"} {
		var (
			tags   []string
			ignore bool
			err    error
		)
		noPanic(t, func() { tags, ignore, err = fileTags(f) })
		if err == nil || tags != nil || ignore {
			t.Fatalf("%s: tags=%v ignore=%v err=%v", f, tags, ignore, err)
		}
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
