package budgetcheck

import (
	"os"
	"path/filepath"
	"testing"
)

func r20write(t *testing.T, dir, name, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

const r20consumer = `package consumer

import "github.com/go-pdfkit/reader"

func F(raw []byte) { reader.Decode(nil, raw, nil) }
`

// Control: the consumer alone is caught.
func TestR20ProbeControl(t *testing.T) {
	dir := t.TempDir()
	r20write(t, dir, "use.go", r20consumer)
	uses, files, err := Check(dir)
	t.Logf("uses=%v files=%d err=%v", uses, files, err)
	if len(uses) != 1 {
		t.Fatalf("control: want 1 use, got %v", uses)
	}
}

// A lexically-first file of another package (a generator behind a build tag)
// names the package go/types checks; the real files are then ignored.
func TestR20ProbeFirstFileNamesThePackage(t *testing.T) {
	dir := t.TempDir()
	r20write(t, dir, "aaa_gen.go", "//go:build ignore\n\npackage main\n\nfunc main() {}\n")
	r20write(t, dir, "use.go", r20consumer)
	uses, files, err := Check(dir)
	t.Logf("uses=%v files=%d err=%v", uses, files, err)
	if len(uses) != 1 {
		t.Errorf("gate passed with the use present: uses=%v files=%d err=%v", uses, files, err)
	}
}

// Two platform files declare the same function; both use the decoder.
func TestR20ProbeDuplicateDecl(t *testing.T) {
	dir := t.TempDir()
	r20write(t, dir, "a_linux.go", r20consumer)
	r20write(t, dir, "b_windows.go", r20consumer)
	uses, files, err := Check(dir)
	t.Logf("uses=%v files=%d err=%v", uses, files, err)
	if len(uses) != 2 {
		t.Errorf("want 2 uses, got %v", uses)
	}
}

// A use inside a method value / embedded alias chain and a symlinked dir.
func TestR20ProbeVarAlias(t *testing.T) {
	dir := t.TempDir()
	r20write(t, dir, "use.go", `package consumer

import r "github.com/go-pdfkit/reader"

var dec = r.DecodeRecovering

func F(raw []byte) { dec(nil, raw, nil) }
`)
	uses, _, err := Check(dir)
	t.Logf("uses=%v err=%v", uses, err)
	if len(uses) != 1 {
		t.Errorf("want 1 use, got %v", uses)
	}
}

// A scanner from the document whose budget is replaced by the consumer is not
// a use: the reader keeps a document's scanner bound to its ceiling at run time
// (TestR21DocumentScannerCannotShedItsBinding), so no spelling needs a pattern.
func TestR20ProbeScannerRebudget(t *testing.T) {
	dir := t.TempDir()
	r20write(t, dir, "use.go", `package consumer

import "github.com/go-pdfkit/reader"

func F(d *reader.Document, data []byte) {
	s := d.ContentScanner(data)
	s.SetDecodeBudget(reader.DecodeBudget{})
	for {
		if _, ok := s.Next(); !ok {
			break
		}
	}
}
`)
	uses, _, err := Check(dir)
	if err != nil || len(uses) != 0 {
		t.Errorf("uses=%v err=%v", uses, err)
	}
}
