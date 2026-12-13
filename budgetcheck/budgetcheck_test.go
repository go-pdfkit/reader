package budgetcheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func plant(t *testing.T, root, rel, src string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Every name the checker forbids is a package-level function of the reader, so
// a rename there cannot leave the checker watching nothing.
func TestForbiddenNamesExistInTheReader(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, "..", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, f := range pkgs["reader"].Files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.IsExported() {
				have[fd.Name.Name] = true
			}
		}
	}
	for _, n := range Forbidden {
		if !have[n] {
			t.Errorf("%s is not a package-level function of the reader", n)
		}
	}
}

// Each shape a text search misses is found: the call, the function value, the
// aliased import, the dot import, a use in a subpackage.
func TestEveryWayToUseAForbiddenFunctionIsFound(t *testing.T) {
	const imp = `import "github.com/go-pdfkit/reader"` + "\n"
	cases := map[string]string{
		"call":        "package p\n" + imp + "func f() { reader.Decode(nil, nil, nil) }\n",
		"operations":  "package p\n" + imp + "func f() { _, _ = reader.Operations(nil) }\n",
		"value":       "package p\n" + imp + "var f = reader.OperationsBudget\n",
		"alias":       "package p\nimport r \"github.com/go-pdfkit/reader\"\nfunc f() { r.DecodeStream(nil, nil) }\n",
		"dot":         "package p\nimport . \"github.com/go-pdfkit/reader\"\nvar f = NewContentScanner\n",
		"subpackage":  "package q\n" + imp + "func f() { _ = reader.DecodeBudgeted }\n",
		"passed on":   "package p\n" + imp + "func g(any) {}\nfunc f() { g(reader.DecodeRecovering) }\n",
		"other names": "package p\n" + imp + "func f() { _ = reader.DecodeRecoveringLimit; _ = reader.DecodeRecoveringBudget; _ = reader.DecodeStreamRecovering }\n",
	}
	for name, src := range cases {
		root := t.TempDir()
		rel := "x.go"
		if name == "subpackage" {
			rel = filepath.Join("a", "b", "x.go")
		}
		plant(t, root, rel, src)
		uses, files, err := Check(root)
		if err != nil || files != 1 || len(uses) == 0 {
			t.Errorf("%s: uses=%v files=%d err=%v", name, uses, files, err)
		}
	}
}

// What is not a use is not reported: a Document method of the same name, a
// local of the same name, tests, testdata, vendor and .git.
func TestWhatIsNotAUseIsNotReported(t *testing.T) {
	root := t.TempDir()
	plant(t, root, "ok.go", "package p\nimport \"github.com/go-pdfkit/reader\"\n"+
		"func f(d *reader.Document) { _, _ = d.PageOperations(1); Decode := 1; _ = Decode }\nfunc Operations() {}\n")
	bad := "package p\nimport \"github.com/go-pdfkit/reader\"\nvar f = reader.Decode\n"
	plant(t, root, "x_test.go", bad)
	plant(t, root, filepath.Join("testdata", "x.go"), bad)
	plant(t, root, filepath.Join("vendor", "x.go"), bad)
	plant(t, root, filepath.Join(".git", "x.go"), bad)
	plant(t, root, filepath.Join("a", "twice.go"), "package a\nimport \"github.com/go-pdfkit/reader\"\nvar _ *reader.Document\n")
	uses, files, err := Check(root)
	if err != nil || len(uses) != 0 || files != 2 {
		t.Fatalf("uses=%v files=%d err=%v", uses, files, err)
	}
}

// A package imported twice is the same package: the importer keeps what it made.
func TestTheImporterKeepsWhatItMade(t *testing.T) {
	imp := &stubImporter{pkgs: map[string]*types.Package{}}
	a, _ := imp.Import("example.com/x")
	b, _ := imp.Import("example.com/x")
	if a != b {
		t.Error("a second import built the package again")
	}
}

func TestAnUnreadableTreeOrSourceIsAnError(t *testing.T) {
	func() {
		// Without the walk's error guard the callback dereferences a nil entry;
		// report that as the failed assertion it is.
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a root that does not exist panicked: %v", r)
			}
		}()
		if _, _, err := Check(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Error("a root that does not exist was read")
		}
	}()
	root := t.TempDir()
	plant(t, root, "broken.go", "package p\nfunc (")
	if _, _, err := Check(root); err == nil {
		t.Error("a source that does not parse was read")
	}
}
