package budgetcheck

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const r20imp = "package p\nimport \"github.com/go-pdfkit/reader\"\n"

// A gate that cannot read refuses, naming the file: a type error of the tree's
// own, an import nothing uses, an unqualified name with no dot import.
func TestR20TypeErrorsRefuseAndNameTheFile(t *testing.T) {
	cases := map[string]string{
		"own type error":    "package p\nfunc f() { var x int = \"s\"; _ = x }\n",
		"unused import":     r20imp + "func f() {}\n",
		"undefined local":   "package p\nfunc f() { g() }\n",
		"bad const":         "package p\nconst c int = \"s\"\n",
		"not in a stub use": r20imp + "var _ = reader.Decode\nfunc f() { var x int = \"s\"; _ = x }\n",
	}
	for name, src := range cases {
		dir := fixture(t)
		plant(t, dir, "bad.go", src)
		uses, _, err := Check(dir)
		if err == nil || !strings.Contains(err.Error(), "bad.go") {
			t.Errorf("%s: uses=%v err=%v", name, uses, err)
		}
	}
}

// A file that no platform selects is not read; one that a single platform
// selects is; a package main beside the real package does not hide it.
func TestR20BuildConstraintsAreHonoured(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "aaa.go", "//go:build ignore\n\npackage main\nthis is not go\n")
	plant(t, dir, "use_windows.go", r20imp+"var _ = reader.Decode\n")
	plant(t, dir, "gen.go", "package main\nfunc main() {}\n")
	uses, files, err := Check(dir)
	if err != nil || len(uses) != 1 || files != 2 {
		t.Fatalf("uses=%v files=%d err=%v", uses, files, err)
	}
}

// A cgo file is examined: C is one more stubbed import.
func TestR20CgoFileIsExamined(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "c.go", "package p\nimport \"C\"\nimport \"github.com/go-pdfkit/reader\"\nfunc f() { C.puts(nil); reader.Decode(nil, nil, nil) }\n")
	uses, _, err := Check(dir)
	if err != nil || len(uses) != 1 {
		t.Fatalf("uses=%v err=%v", uses, err)
	}
}

// A stubbed error in the second file of a package is found in that file.
func TestR20StubbedErrorInASecondFile(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "a.go", "package p\nvar a = 1\n")
	plant(t, dir, "b.go", r20imp+"var _ = reader.Decode\nfunc f() { reader.Operations(nil) }\n")
	plant(t, dir, "c.go", "package p\nvar c = 1\n")
	uses, _, err := Check(dir)
	if err != nil || len(uses) != 2 {
		t.Fatalf("uses=%v err=%v", uses, err)
	}
}

// A dot import resolves its names against the reader's real scope: a name the
// reader has is a use, a name it does not have is refused.
func TestR20DotImportNamesAreTheReaders(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "d.go", "package p\nimport . \"github.com/go-pdfkit/reader\"\nvar _ = Decode\n")
	uses, _, err := Check(dir)
	if err != nil || len(uses) != 1 {
		t.Fatalf("uses=%v err=%v", uses, err)
	}
	plant(t, dir, "e.go", "package p\nvar _ = Unknown\n")
	if _, _, err := Check(dir); err == nil || !strings.Contains(err.Error(), "e.go") {
		t.Fatalf("err=%v", err)
	}
}

// A file that does not parse is refused with the parser's own error, not with a
// type-check of whatever tree the parser could recover from it.
func TestR20SyntaxErrorIsTheParsersOwn(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "syn.go", "package p\nfunc f( {\n")
	_, _, err := Check(dir)
	if err == nil || !strings.Contains(err.Error(), "syn.go") || strings.Contains(err.Error(), "type-check") {
		t.Fatalf("err=%v", err)
	}
}

func TestR20UnreadableFileIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("file modes do not deny the reader here")
	}
	dir := fixture(t)
	plant(t, dir, "x.go", r20imp+"var _ = reader.Decode\n")
	if err := os.Chmod(filepath.Join(dir, "x.go"), 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Check(dir); err == nil || !strings.Contains(err.Error(), "x.go") {
		t.Fatalf("err=%v", err)
	}
}
