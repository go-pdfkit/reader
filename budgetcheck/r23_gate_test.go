package budgetcheck

import (
	"errors"
	"go/build/constraint"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A directory the walk cannot list is an error naming it, never a tree with
// fewer files: the use hidden inside it would otherwise go unseen, and the
// rest of the tree would answer "no use" (budgetcheck.go, the walk's guard).
func TestR23AnUnlistableDirectoryIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("file modes do not deny the reader here")
	}
	dir := fixture(t)
	plant(t, dir, "clean.go", "package p\n")
	plant(t, dir, "hidden/x.go", "package hidden\nimport \"github.com/go-pdfkit/reader\"\nvar _ = reader.Decode\n")
	hidden := filepath.Join(dir, "hidden")
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o755) })
	uses, _, err := Check(dir)
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "hidden") {
		t.Fatalf("uses=%v err=%v, want the walk's permission error naming hidden", uses, err)
	}
}

// r23wrap is a local package that hands the reader's raw decoder to whoever
// imports it: the use is in the wrapper, the caller only names wrap.D.
const r23wrap = `package wrap

import "github.com/go-pdfkit/reader"

func D(raw []byte) { reader.Decode(nil, raw, nil) }
`

func r23caller(path string) string {
	return "package consumer\n\nimport \"" + path + "\"\n\nfunc F(raw []byte) { wrap.D(raw) }\n"
}

// r23one asserts that Check finds exactly one use, in the file named want.
func r23one(t *testing.T, dir, want string) {
	t.Helper()
	uses, _, err := Check(dir)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(uses) != 1 || !strings.Contains(uses[0], want) || !strings.HasSuffix(uses[0], "reader.Decode") {
		t.Fatalf("uses=%v, want one reader.Decode in %s", uses, want)
	}
}

// A forbidden use in a local package the checked tree imports is found wherever
// that package lives: under testdata (which the walk skips), under a directory
// named vendor, behind a symlink.
func TestR23UsesInALocalDependencyAreFound(t *testing.T) {
	for name, c := range map[string][2]string{
		"testdata": {"testdata/wrap/wrap.go", "example.com/consumer/testdata/wrap"},
		"vendor":   {"internal/vendor/wrap/wrap.go", "example.com/consumer/internal/vendor/wrap"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := fixture(t)
			plant(t, dir, c[0], r23wrap)
			plant(t, dir, "use.go", r23caller(c[1]))
			r23one(t, dir, "wrap.go")
		})
	}
}

func TestR23UsesBehindASymlinkAreFound(t *testing.T) {
	dir := fixture(t)
	out := t.TempDir()
	plant(t, out, "wrap.go", r23wrap)
	if err := os.Symlink(out, filepath.Join(dir, "wrap")); err != nil {
		t.Skip(err)
	}
	plant(t, dir, "use.go", r23caller("example.com/consumer/wrap"))
	r23one(t, dir, "wrap.go")
}

// r23replaced plants a consumer that imports example.com/wrap, a module replaced
// by a directory outside the tree, and returns the tree and that directory.
func r23replaced(t *testing.T) (dir, out string) {
	t.Helper()
	dir = fixture(t)
	out = t.TempDir()
	reader, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	plant(t, out, "go.mod", "module example.com/wrap\n\ngo 1.27.4\n\nrequire github.com/go-pdfkit/reader v0.0.0\n\nreplace github.com/go-pdfkit/reader => "+reader+"\n")
	plant(t, out, "wrap.go", r23wrap)
	plant(t, dir, "go.mod", "module example.com/consumer\n\ngo 1.27.4\n\nrequire github.com/go-pdfkit/reader v0.0.0\n\nrequire example.com/wrap v0.0.0\n\n"+
		"replace github.com/go-pdfkit/reader => "+reader+"\n\nreplace example.com/wrap => "+out+"\n")
	plant(t, dir, "use.go", r23caller("example.com/wrap"))
	return dir, out
}

func TestR23UsesInAReplacedModuleAreFound(t *testing.T) {
	dir, _ := r23replaced(t)
	r23one(t, dir, "wrap.go")
}

// A module nested in the tree is part of what is checked: its use is found or
// the tree is refused, never passed in silence.
func TestR23ANestedModuleIsNotPassedInSilence(t *testing.T) {
	dir := fixture(t)
	reader, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	plant(t, dir, "sub/go.mod", "module example.com/wrap\n\ngo 1.27.4\n\nrequire github.com/go-pdfkit/reader v0.0.0\n\nreplace github.com/go-pdfkit/reader => "+reader+"\n")
	plant(t, dir, "sub/wrap.go", r23wrap)
	plant(t, dir, "doc.go", "package consumer\n")
	uses, _, err := Check(dir)
	if err == nil && len(uses) == 0 {
		t.Fatal("a nested module's use passed in silence")
	}
	t.Logf("uses=%v err=%v", uses, err)
}

// setModCache points the module cache at root for one test.
func setModCache(t *testing.T, root string) {
	t.Helper()
	saved := goEnvModCache
	goEnvModCache = func(string) ([]byte, error) { return []byte(root + "\n"), nil }
	t.Cleanup(func() { goEnvModCache = saved })
}

// A package in the module cache is a published dependency: its uses are not the
// checked tree's, whether the cache is the package's directory or holds it.
func TestR23UsesInTheModuleCacheAreNotReported(t *testing.T) {
	t.Run("the directory", func(t *testing.T) {
		dir, out := r23replaced(t)
		setModCache(t, out)
		if uses, _, err := Check(dir); err != nil || len(uses) != 0 {
			t.Fatalf("uses=%v err=%v", uses, err)
		}
	})
	t.Run("a parent", func(t *testing.T) {
		dir := fixture(t)
		plant(t, dir, "testdata/wrap/wrap.go", r23wrap)
		plant(t, dir, "use.go", r23caller("example.com/consumer/testdata/wrap"))
		setModCache(t, filepath.Join(dir, "testdata"))
		if uses, _, err := Check(dir); err != nil || len(uses) != 0 {
			t.Fatalf("uses=%v err=%v", uses, err)
		}
	})
}

// A module cache that cannot be named is an error: every dependency would
// otherwise be local, or none.
func TestR23AnUnreadableModuleCacheIsAnError(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "use.go", r20consumer)
	saved := goEnvModCache
	goEnvModCache = func(string) ([]byte, error) { return nil, errors.New("no go command") }
	t.Cleanup(func() { goEnvModCache = saved })
	_, _, err := Check(dir)
	if err == nil || !strings.Contains(err.Error(), "GOMODCACHE") || !strings.Contains(err.Error(), "no go command") {
		t.Fatalf("err=%v", err)
	}
}

func TestR23UnderNamesTheRootAndWhatItHolds(t *testing.T) {
	for _, c := range []struct {
		dir, root string
		want      bool
	}{
		{"/a/b", "", false},
		// An empty root holds nothing, not even the directory "" cleans to.
		{".", "", false},
		{"/a/b", "/a/b", true},
		{"/a/b/c", "/a/b", true},
		{"/a/bc", "/a/b", false},
		{"/a", "/a/b", false},
	} {
		if got := under(filepath.FromSlash(c.dir), filepath.FromSlash(c.root)); got != c.want {
			t.Errorf("under(%q, %q)=%v, want %v", c.dir, c.root, got, c.want)
		}
	}
}

func r23linkname(pkg, target string) string {
	return "package " + pkg + `

import (
	_ "unsafe"

	"github.com/go-pdfkit/reader"
)

//go:linkname dec ` + target + `
func dec(d reader.Dict, raw []byte, resolve reader.Resolver) ([]byte, reader.Name, error)

func F(raw []byte) { dec(nil, raw, nil) }
`
}

// A //go:linkname to a forbidden function is a use of it, in the checked tree
// and in a local dependency; one to any other symbol of the reader reaches its
// internals past every check and is refused.
func TestR23LinknameToTheDecoderIsAUse(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "use.go", r23linkname("consumer", ReaderPath+".Decode"))
	plant(t, dir, "stub.s", "")
	r23one(t, dir, "use.go")

	dir = fixture(t)
	plant(t, dir, "testdata/wrap/wrap.go", r23linkname("wrap", ReaderPath+".Decode"))
	plant(t, dir, "testdata/wrap/stub.s", "")
	plant(t, dir, "use.go", "package consumer\n\nimport \"example.com/consumer/testdata/wrap\"\n\nfunc G(raw []byte) { wrap.F(raw) }\n")
	r23one(t, dir, "wrap.go")
}

func TestR23LinknameToAnotherReaderSymbolIsRefused(t *testing.T) {
	t.Run("checked", func(t *testing.T) {
		dir := fixture(t)
		plant(t, dir, "use.go", r23linkname("consumer", ReaderPath+".decodeOne"))
		plant(t, dir, "stub.s", "")
		_, _, err := Check(dir)
		if err == nil || !strings.Contains(err.Error(), "//go:linkname to "+ReaderPath+".decodeOne") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("dependency", func(t *testing.T) {
		dir := fixture(t)
		plant(t, dir, "testdata/wrap/wrap.go", r23linkname("wrap", ReaderPath+".decodeOne"))
		plant(t, dir, "testdata/wrap/stub.s", "")
		plant(t, dir, "use.go", "package consumer\n\nimport \"example.com/consumer/testdata/wrap\"\n\nfunc G(raw []byte) { wrap.F(raw) }\n")
		_, _, err := Check(dir)
		if err == nil || !strings.Contains(err.Error(), "//go:linkname to "+ReaderPath+".decodeOne") {
			t.Fatalf("err=%v", err)
		}
	})
}

// A //go:linkname that names nothing of the reader, or names too little, is not
// a use and not refused.
func TestR23OtherLinknamesAreNeitherUsesNorRefused(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "use.go", "package consumer\n\nimport _ \"unsafe\"\n\n//go:linkname now runtime.nanotime\nfunc now() int64\n\n//go:linkname half\nfunc half()\n\n// go:linkname spaced "+ReaderPath+".Decode\nfunc F() {}\n")
	plant(t, dir, "stub.s", "")
	if uses, _, err := Check(dir); err != nil || len(uses) != 0 {
		t.Fatalf("uses=%v err=%v", uses, err)
	}
}

// A build expression that only mentions ignore does not exempt a file: one that
// some release or compiler could select, or that no platform selects, is
// refused or read, never skipped.
func TestR23IgnoreMustBeRequiredToExempt(t *testing.T) {
	for name, c := range map[string]string{
		"future":     "//go:build ignore || go1.99\n\n",
		"gccgo":      "//go:build ignore || gccgo\n\n",
		"not-ignore": "//go:build !ignore && go1.99\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := fixture(t)
			plant(t, dir, "doc.go", "package consumer\n")
			plant(t, dir, "use.go", c+r20consumer)
			uses, _, err := Check(dir)
			if err == nil && len(uses) == 0 {
				t.Fatalf("%q exempted the file", strings.TrimSpace(c))
			}
		})
	}
}

func TestR23RequiresIgnore(t *testing.T) {
	for line, want := range map[string]bool{
		"//go:build ignore":              true,
		"//go:build ignore && linux":     true,
		"//go:build linux && ignore":     true,
		"//go:build ignore || ignore":    true,
		"//go:build ignore || linux":     false,
		"//go:build linux || ignore":     false,
		"//go:build !ignore":             false,
		"//go:build (ignore) && !darwin": true,
		"//go:build linux":               false,
	} {
		e, err := constraint.Parse(line)
		if err != nil {
			t.Fatal(err)
		}
		if got := requiresIgnore(e); got != want {
			t.Errorf("%s: requiresIgnore=%v, want %v", line, got, want)
		}
	}
}

// The go command runs in the checked tree: a working directory whose go.mod
// the go command cannot read does not reach Check.
func TestR23TheWorkingDirectoryIsNotConsulted(t *testing.T) {
	dir := fixture(t)
	plant(t, dir, "use.go", r20consumer)
	cwd := t.TempDir()
	plant(t, cwd, "go.mod", "this is not a go.mod\n")
	toolTagsMu.Lock()
	saved := toolTagsCache
	toolTagsCache = map[[3]string][]string{}
	toolTagsMu.Unlock()
	t.Cleanup(func() {
		toolTagsMu.Lock()
		toolTagsCache = saved
		toolTagsMu.Unlock()
	})
	t.Chdir(cwd)
	uses, _, err := Check(dir)
	if err != nil || len(uses) != 1 {
		t.Fatalf("uses=%v err=%v", uses, err)
	}
}
