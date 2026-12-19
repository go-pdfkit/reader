package budgetcheck

import (
	"errors"
	"go/build"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// r25vendor runs go mod vendor in dir. A failure is a failed test: skipping
// would leave the vendored cases unmeasured beside a green suite.
func r25vendor(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("go", "mod", "vendor")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod vendor: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "vendor", "github.com", "go-pdfkit", "reader")); err != nil {
		t.Fatalf("the reader is not vendored: %v", err)
	}
}

// Under vendor the reader's directory has no go.mod: the nearest one above it
// is the consumer's own, and reading the module from it exempted every local
// package (round 24, finding 1).
func TestR25AWrapperInAVendoredTreeIsFound(t *testing.T) {
	dir := r24dep(t, map[string]string{"wrap.go": r23wrap})
	r25vendor(t, dir)
	r23one(t, dir, filepath.Join("testdata", "wrap", "wrap.go"))
}

// A use in a walked package of a vendored tree is found, and the vendored
// reader's own calls are not reported.
func TestR25AUseInAVendoredTreeIsFound(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "use.go", strings.Replace(r23wrap, "package wrap", "package consumer", 1))
	r25vendor(t, dir)
	r23one(t, dir, "use.go")
}

// The module of a package is the go command's answer, asked once per package in
// the checked tree; the standard library and the module cache ask nothing.
func TestR25TheModuleOfAPackageIsAskedOnce(t *testing.T) {
	saved := goListModule
	t.Cleanup(func() { goListModule = saved })
	var asked []string
	goListModule = func(dir, path string) ([]byte, error) {
		asked = append(asked, dir+" "+path)
		switch path {
		case "r/sub":
			return []byte(ReaderPath + "\n"), nil
		case "r/evil":
			return []byte(ReaderPath + "/evil\n"), nil
		}
		return nil, nil
	}
	cache := newTypedCache(nil, "/cache")
	cache.modDir = "/tree"
	for _, c := range []struct {
		bp   build.Package
		want bool
	}{
		{build.Package{ImportPath: "fmt", Dir: "/go/src/fmt", Goroot: true}, false},
		{build.Package{ImportPath: "pub", Dir: "/cache/pub@v1.0.0"}, false},
		{build.Package{ImportPath: "r/sub", Dir: "/r/sub"}, false},
		{build.Package{ImportPath: "r/evil", Dir: "/r/evil"}, true},
		// A package of no module is not the reader's (round 24, finding 3).
		{build.Package{ImportPath: "none", Dir: "/none"}, true},
	} {
		for i := 0; i < 2; i++ {
			if got, err := cache.local(&c.bp); err != nil || got != c.want {
				t.Errorf("%s: local=%v err=%v, want %v", c.bp.ImportPath, got, err, c.want)
			}
		}
	}
	if got := strings.Join(asked, ","); got != "/tree r/sub,/tree r/evil,/tree none" {
		t.Errorf("asked %q", got)
	}
}

// The go command itself, not the stand-in above: the reader of the fixture is
// in the reader's module, a package of the consumer is in the consumer's, and a
// package that does not exist is in none.
func TestR25TheGoCommandNamesTheModule(t *testing.T) {
	dir := r24dep(t, map[string]string{"wrap_plan9.go": r23wrap})
	for path, want := range map[string]string{
		ReaderPath:                           ReaderPath,
		"example.com/consumer/testdata/wrap": "example.com/consumer",
		"nosuchpackage":                      "",
	} {
		out, err := goListModule(dir, path)
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("%s: module=%q err=%v, want %q", path, got, err, want)
		}
	}
}

// A module that cannot be read is an error naming the package and why.
func TestR25AnUnreadableModuleIsAnError(t *testing.T) {
	dir := r24dep(t, map[string]string{"wrap.go": r23wrap})
	saved := goListModule
	goListModule = func(string, string) ([]byte, error) { return nil, errors.New("r25 no go command") }
	t.Cleanup(func() { goListModule = saved })
	_, _, err := Check(dir)
	if err == nil || !strings.Contains(err.Error(), "r25 no go command") || !strings.Contains(err.Error(), "the module of ") {
		t.Fatalf("err=%v", err)
	}
}

// With cgo off the go command leaves out a file that imports "C" even when no
// constraint says so: beside a !cgo fallback that declares the same names the
// package builds both ways, and both files are examined (round 24, finding 2).
func TestR25AnUnconstrainedCgoFileBesideItsFallbackIsAccepted(t *testing.T) {
	const decl = "\n\nimport \"github.com/go-pdfkit/reader\"\n\nfunc D(raw []byte) { reader.Decode(nil, raw, nil) }\n"
	for name, imp := range map[string]string{"quoted": `import "C"`, "raw": "import `C`"} {
		t.Run(name, func(t *testing.T) {
			dir := fixture(t)
			plant(t, dir, "a_c.go", "package consumer\n\n"+imp+decl)
			plant(t, dir, "a_pure.go", "//go:build !cgo\n\npackage consumer"+decl)
			uses, files, err := Check(dir)
			if err != nil || files != 2 || len(uses) != 2 || !strings.Contains(uses[0], "a_c.go") || !strings.Contains(uses[1], "a_pure.go") {
				t.Fatalf("uses=%v files=%d err=%v", uses, files, err)
			}
		})
	}
}
