package budgetcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture returns a directory that is a module requiring the reader through the
// local checkout (a replace in a go.mod that is never installed), so that the
// real types of the reader load from source.
func fixture(t *testing.T) string {
	t.Helper()
	reader, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(reader, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	plant(t, dir, "go.mod", "module example.com/consumer\n\ngo 1.27.4\n\nrequire github.com/go-pdfkit/reader v0.0.0\n\n"+
		"replace github.com/go-pdfkit/reader => "+reader+"\n")
	plant(t, dir, "go.sum", string(sum))
	return dir
}

// A struct that embeds a reader type and calls a promoted method through the
// outer value type-checks (the stub importer could not), and an unbounded call
// beside it is still found.
func TestR22PromotedMethodOfAnEmbeddedReaderTypeTypeChecks(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "use.go", r21head+`type Wrapped struct {
	*reader.Document
	name string
}

func F(w Wrapped, b []byte) int {
	n := w.PageCount() + len(w.name)
	_, _ = w.PageOperations(1)
	reader.Decode(nil, b, nil)
	return n
}
`)
	uses, files, err := Check(dir)
	// The position is the file's path, so on Windows it starts with a drive
	// letter and its colon: match the file and line, never split on ':'.
	want := filepath.Join(dir, "use.go") + ":13:9: reader.Decode"
	if err != nil || len(uses) != 1 || files != 1 || uses[0] != want {
		t.Fatalf("uses=%v files=%d err=%v", uses, files, err)
	}
}

// The same call reached through a promoted method's result, inside an
// expression with a reader operand, is found too.
func TestR22UseInsideAnExpressionWithReaderOperands(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "use.go", r21head+`type Wrapped struct{ reader.DecodeBudget }

func F(w Wrapped, raw []byte) int {
	return len(map[string]func(){"a": nil}) + int(w.Limit) + len(fn(reader.OperationsBudget))
}

func fn(any) []int { return nil }
`)
	uses, _, err := Check(dir)
	if err != nil || len(uses) != 1 {
		t.Fatalf("uses=%v err=%v", uses, err)
	}
}

// A deliberately broken file is refused, not skipped, and the error names it.
func TestR22BrokenFileIsRefused(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "ok.go", "package consumer\n")
	plant(t, dir, "broken.go", r21head+"func F() int { return reader.NoSuchThing }\n")
	_, _, err := Check(dir)
	if err == nil || !strings.Contains(err.Error(), "broken.go") || !strings.Contains(err.Error(), "NoSuchThing") {
		t.Fatalf("err=%v", err)
	}
}

// An import that cannot be loaded is refused: a tree with no module gives the
// source importer nothing to resolve the reader from. The test runs inside the
// reader's own module, so it also proves the imports are resolved from the
// checked tree and not from the working directory (go/build runs the go command
// in the caller's directory when Context.Dir is empty).
func TestR22UnloadableImportIsRefused(t *testing.T) {
	dir := t.TempDir()
	plant(t, dir, "use.go", r20consumer)
	_, _, err := Check(dir)
	if err == nil || !strings.Contains(err.Error(), "does not type-check") {
		t.Fatalf("err=%v", err)
	}
}

// The files of each platform are checked against that platform's own
// dependencies: a symbol only windows has type-checks in its file and is not
// held against the others.
func TestR22EachPlatformSeesItsOwnDependencies(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "doc.go", "package consumer\n")
	plant(t, dir, "w_windows.go", "package consumer\n\nimport \"syscall\"\n\nvar _ = syscall.CREATE_NEW_PROCESS_GROUP\n")
	uses, files, err := Check(dir)
	if err != nil || len(uses) != 0 || files != 2 {
		t.Fatalf("uses=%v files=%d err=%v", uses, files, err)
	}
}
