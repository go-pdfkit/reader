package budgetcheck

import (
	"errors"
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// r24dep plants a consumer that calls wrap.D, wrap being a local package under
// testdata (which the walk skips) made of the files given.
func r24dep(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := fixture(t)
	for name, src := range files {
		plant(t, dir, filepath.Join("testdata", "wrap", name), src)
	}
	plant(t, dir, "use.go", r23caller("example.com/consumer/testdata/wrap"))
	return dir
}

const (
	r24D     = "package wrap\n\nfunc D(raw []byte) { d(raw) }\n"
	r24Use   = "package wrap\n\nimport \"github.com/go-pdfkit/reader\"\n\nfunc d(raw []byte) { reader.Decode(nil, raw, nil) }\n"
	r24NoUse = "package wrap\n\nfunc d([]byte) {}\n"
)

// A local dependency is checked under every platform, whatever the files of the
// package that imports it: a platform's own file of the dependency is examined
// even when the importer's files are the same on every platform (round 23,
// finding 1).
func TestR24APlatformFileOfALocalDependencyIsExamined(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows", "plan9"} {
		t.Run(goos, func(t *testing.T) {
			dir := r24dep(t, map[string]string{
				"wrap.go":           r24D,
				"d_" + goos + ".go": r24Use,
				"d_other.go":        "//go:build !" + goos + "\n\n" + r24NoUse,
			})
			r23one(t, dir, "d_"+goos+".go")
		})
	}
}

// A custom tag that only the dependency mentions is enumerated (finding 2).
func TestR24ATagOnlyTheDependencyMentionsIsEnumerated(t *testing.T) {
	dir := r24dep(t, map[string]string{
		"wrap.go":    r24D,
		"d_tag.go":   "//go:build r24tag\n\n" + r24Use,
		"d_notag.go": "//go:build !r24tag\n\n" + r24NoUse,
	})
	r23one(t, dir, "d_tag.go")
}

// A cgo file of the dependency is examined, cgo on (finding 3).
func TestR24ACgoFileOfALocalDependencyIsExamined(t *testing.T) {
	dir := r24dep(t, map[string]string{
		"wrap.go": "package wrap\n\nfunc D([]byte) {}\n",
		"c.go":    "package wrap\n\nimport \"C\"\n\nimport \"github.com/go-pdfkit/reader\"\n\nfunc E(raw []byte) { reader.Decode(nil, raw, nil) }\n",
	})
	r23one(t, dir, "c.go")
}

// A dependency's file that no combination selects is refused, as a walked one.
func TestR24ADependencyFileNothingSelectsIsAnError(t *testing.T) {
	dir := r24dep(t, map[string]string{
		"wrap.go":  r24D + "\nfunc d([]byte) {}\n",
		"never.go": "//go:build linux && windows\n\n" + r24Use,
	})
	_, _, err := Check(dir)
	if err == nil || !strings.Contains(err.Error(), "never.go is selected by no platform") {
		t.Fatalf("err=%v", err)
	}
}

// A dependency of a dependency is checked in its turn.
func TestR24ALocalDependencyOfALocalDependencyIsChecked(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "testdata/inner/inner.go", "package inner\n\nimport \"github.com/go-pdfkit/reader\"\n\nfunc I(raw []byte) { reader.Decode(nil, raw, nil) }\n")
	plant(t, dir, "testdata/wrap/wrap.go", "package wrap\n\nimport \"example.com/consumer/testdata/inner\"\n\nfunc D(raw []byte) { inner.I(raw) }\n")
	plant(t, dir, "use.go", r23caller("example.com/consumer/testdata/wrap"))
	r23one(t, dir, "inner.go")
}

// A module of its own declared under the reader's import path is not the reader:
// its uses are found (finding 4).
func TestR24AModuleUnderTheReadersPathIsNotTheReader(t *testing.T) {
	dir := fixture(t)
	out := t.TempDir()
	reader, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	evil := ReaderPath + "/evil"
	plant(t, out, "go.mod", "module "+evil+"\n\ngo 1.27.4\n\nrequire github.com/go-pdfkit/reader v0.0.0\n\nreplace github.com/go-pdfkit/reader => "+reader+"\n")
	plant(t, out, "wrap.go", r23wrap)
	plant(t, dir, "go.mod", "module example.com/consumer\n\ngo 1.27.4\n\nrequire github.com/go-pdfkit/reader v0.0.0\n\nrequire "+evil+" v0.0.0\n\n"+
		"replace github.com/go-pdfkit/reader => "+reader+"\n\nreplace "+evil+" => "+out+"\n")
	plant(t, dir, "use.go", r23caller(evil))
	r23one(t, dir, "wrap.go")
}

// A dependency's directory that cannot be listed is an error naming why.
func TestR24AnUnlistableDependencyIsAnError(t *testing.T) {
	dir := r24dep(t, map[string]string{"wrap.go": r23wrap})
	saved := readDir
	readDir = func(d string) ([]os.DirEntry, error) {
		if filepath.Base(d) == "wrap" {
			return nil, errors.New("r24 unlistable")
		}
		return saved(d)
	}
	t.Cleanup(func() { readDir = saved })
	if _, _, err := Check(dir); err == nil || !strings.Contains(err.Error(), "r24 unlistable") {
		t.Fatalf("err=%v", err)
	}
}

func TestR24GoFilesListsTheNonTestGoFiles(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a.go", "a_test.go", "b.txt", "sub.go/x.go"} {
		plant(t, dir, n, "package a\n")
	}
	got, err := goFiles(dir)
	if err != nil || len(got) != 1 || got[0] != filepath.Join(dir, "a.go") {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestR24ModuleRootIsTheNearestGoModFile(t *testing.T) {
	dir := t.TempDir()
	plant(t, dir, "m/go.mod", "module m\n")
	plant(t, dir, "m/a/b/x.go", "package b\n")
	if got := moduleRoot(filepath.Join(dir, "m", "a", "b")); got != filepath.Join(dir, "m") {
		t.Errorf("moduleRoot=%q", got)
	}
	// A directory named go.mod is not a module, and a tree with none has no root.
	plant(t, dir, "n/go.mod/x", "")
	if got := moduleRoot(filepath.Join(dir, "n")); got != "" {
		t.Errorf("moduleRoot=%q, want none", got)
	}
}

// A tree that resolves no reader exempts nothing.
func TestR24ATreeWithoutTheReaderHasNoReaderRoot(t *testing.T) {
	dir := t.TempDir()
	plant(t, dir, "go.mod", "module example.com/alone\n\ngo 1.27.4\n")
	if got := readerRoot(dir); got != "" {
		t.Fatalf("readerRoot=%q", got)
	}
	reader, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if got := readerRoot(fixture(t)); got != reader {
		t.Fatalf("readerRoot=%q, want %q", got, reader)
	}
}

// go/build returns a partly filled package with its error: a resolution that
// failed is never read for a directory, even one that holds a module.
func TestR24AFailedResolutionWithADirectoryHasNoReaderRoot(t *testing.T) {
	dir := t.TempDir()
	plant(t, dir, "go.mod", "module github.com/go-pdfkit/reader\n")
	saved := importReader
	importReader = func(*build.Context, string) (*build.Package, error) {
		return &build.Package{Dir: dir}, errors.New("partly resolved")
	}
	t.Cleanup(func() { importReader = saved })
	if got := readerRoot(dir); got != "" {
		t.Fatalf("readerRoot=%q, want none", got)
	}
}

// An empty directory names no directory: it is not the process's own.
func TestR24AnEmptyDirectoryHasNoModuleRoot(t *testing.T) {
	if got := moduleRoot(""); got != "" {
		t.Fatalf("moduleRoot(\"\")=%q, want none", got)
	}
}
