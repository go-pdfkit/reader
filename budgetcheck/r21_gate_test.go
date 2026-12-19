package budgetcheck

import (
	"errors"
	"strings"
	"testing"
)

const r21head = "package consumer\n\nimport \"github.com/go-pdfkit/reader\"\n\n"

func r21run(t *testing.T, files map[string]string) (uses []string, n int, err error) {
	t.Helper()
	dir := fixture(t)
	for name, src := range files {
		plant(t, dir, name, src)
	}
	return Check(dir)
}

// No spelling of a scanner's budget is a use: the reader keeps a document's
// scanner bound to its ceiling at run time, so the gate needs no pattern for any
// of them (a reader.Open-built scanner, a zero variable, a parenthesised or
// limit-only literal, a method value).
func TestR21ScannerBudgetSpellingsAreNotUses(t *testing.T) {
	bodies := map[string]string{
		"open":     "doc, _ := reader.Open(b)\n\ts := doc.ContentScanner(data)\n\ts.SetDecodeBudget(reader.DecodeBudget{})",
		"zero var": "var z reader.DecodeBudget\n\ts := d.ContentScanner(data)\n\ts.SetDecodeBudget(z)",
		"limit":    "s := d.ContentScanner(data)\n\ts.SetDecodeBudget(reader.DecodeBudget{Limit: 1 << 40})",
		"method":   "s := d.ContentScanner(data)\n\tf := s.SetDecodeBudget\n\tf(reader.DecodeBudget{})",
		"paren":    "s := d.ContentScanner(data)\n\ts.SetDecodeBudget((reader.DecodeBudget{}))",
	}
	for name, body := range bodies {
		uses, _, err := r21run(t, map[string]string{"use.go": r21head +
			"func F(d *reader.Document, b, data []byte) {\n\t" + body + "\n}\n"})
		if err != nil || len(uses) != 0 {
			t.Errorf("%s: uses=%v err=%v", name, uses, err)
		}
	}
}

// A use behind a custom build tag, or in a file of a platform no hand list
// named, is found.
func TestR21UsesBehindTagsAndPlatformsAreFound(t *testing.T) {
	cases := map[string]map[string]string{
		"custom tag": {"doc.go": "package consumer\n", "use.go": "//go:build prod\n\n" + r20consumer},
		"openbsd":    {"doc.go": "package consumer\n", "use_openbsd.go": r20consumer},
		"plus build": {"doc.go": "package consumer\n", "use.go": "// +build prod\n\n" + r20consumer},
		"not a tag":  {"doc.go": "package consumer\n", "use.go": "//go:build !prod\n\n" + r20consumer},
	}
	for name, files := range cases {
		uses, _, err := r21run(t, files)
		if err != nil || len(uses) != 1 {
			t.Errorf("%s: uses=%v err=%v", name, uses, err)
		}
	}
}

// Only the constraints before the package clause count: an "ignore" written
// after it does not exempt the file, and a doc comment in between is skipped.
func TestR21OnlyConstraintsBeforeThePackageClauseCount(t *testing.T) {
	uses, files, err := r21run(t, map[string]string{
		"use.go": "//go:build prod\n\n// Package consumer is documented.\npackage consumer\n\nimport \"github.com/go-pdfkit/reader\"\n\n//go:build ignore\n\nfunc F(raw []byte) { reader.Decode(nil, raw, nil) }\n",
	})
	if err != nil || len(uses) != 1 || files != 1 {
		t.Fatalf("uses=%v files=%d err=%v", uses, files, err)
	}
}

// The tags the Go tool itself defines are not counted as custom, and a file
// that needs one custom tag among them is still examined.
func TestR21ToolTagsAreNotCustomTags(t *testing.T) {
	uses, _, err := r21run(t, map[string]string{
		"use.go": "//go:build (unix || cgo || gc || gccgo || go1.1 || linux || amd64) && (t1 || t2 || t3 || t4 || t5 || t6)\n\n" + r20consumer,
	})
	if err != nil || len(uses) != 1 {
		t.Fatalf("uses=%v err=%v", uses, err)
	}
}

// More custom tags than the combinations can be enumerated for is refused, every
// operator of the expression counted.
func TestR21TooManyCustomTagsAreRefused(t *testing.T) {
	_, _, err := r21run(t, map[string]string{
		"use.go": "//go:build !t1 && (t2 || !t3) && (t4 || t5 && t6) && t7\n\n" + r20consumer,
	})
	if err == nil || !strings.Contains(err.Error(), "custom build tags") {
		t.Fatalf("err=%v", err)
	}
}

// A file no platform and no combination of tags selects cannot be examined, so
// it is refused; one that says ignore is exempt.
func TestR21UnselectableFileIsRefused(t *testing.T) {
	_, _, err := r21run(t, map[string]string{
		"doc.go":   "package consumer\n",
		"never.go": "//go:build linux && windows\n\n" + r20consumer,
	})
	if err == nil || !strings.Contains(err.Error(), "never.go") {
		t.Fatalf("err=%v", err)
	}
	uses, files, err := r21run(t, map[string]string{
		"doc.go": "package consumer\n",
		"gen.go": "//go:build ignore && linux\n\npackage main\n",
	})
	if err != nil || len(uses) != 0 || files != 1 {
		t.Fatalf("ignored: uses=%v files=%d err=%v", uses, files, err)
	}
}

// A constraint that does not parse, a package clause that does not parse and a
// file the build context cannot read are each an error naming the file.
func TestR21UnreadableConstraintsAreRefused(t *testing.T) {
	for name, c := range map[string][2]string{
		"bad constraint": {"//go:build (\n\npackage p\n", "missing close paren"},
		"bad clause":     {"package\n", "expected 'IDENT'"},
		"bad import":     {"package p\nimport (\n", "x.go"},
	} {
		_, _, err := r21run(t, map[string]string{"x.go": c[0]})
		// The error is the reader's own, not the later "selected by no
		// platform" a file that was not understood would end in.
		if err == nil || !strings.Contains(err.Error(), "x.go") || !strings.Contains(err.Error(), c[1]) ||
			strings.Contains(err.Error(), "selected by no platform") {
			t.Errorf("%s: err=%v", name, err)
		}
	}
}

// The platform list is the Go tool's: one it cannot read, cannot parse or that is
// empty is an error, never a smaller set of platforms.
func TestR21PlatformListFailuresAreErrors(t *testing.T) {
	saved := distList
	t.Cleanup(func() { distList = saved })
	type c struct {
		f    func(string) ([]byte, error)
		want string
	}
	cases := map[string]c{
		"unreadable": {func(string) ([]byte, error) { return nil, errors.New("no go tool") }, "cannot be read"},
		"malformed":  {func(string) ([]byte, error) { return []byte("linux/amd64\nplan9\n"), nil }, `"plan9", not os/arch`},
		"empty":      {func(string) ([]byte, error) { return []byte("\n"), nil }, "names no platform"},
	}
	for name, k := range cases {
		distList = k.f
		_, _, err := r21run(t, map[string]string{"use.go": r20consumer})
		if err == nil || !strings.Contains(err.Error(), k.want) {
			t.Errorf("%s: err=%v", name, err)
		}
		if _, perr := platforms("."); perr == nil || !strings.Contains(perr.Error(), k.want) {
			t.Errorf("%s: platforms err=%v", name, perr)
		}
	}
	distList = saved
	ps, err := platforms(".")
	if err != nil || len(ps) < 20 {
		t.Fatalf("platforms=%d err=%v", len(ps), err)
	}
}

// The default list is the real one: the platforms the toolchain builds for.
func TestR21PlatformListIsTheToolchains(t *testing.T) {
	ps, err := platforms(".")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"openbsd": false, "aix": false, "wasip1": false, "js": false, "plan9": false}
	for _, p := range ps {
		if _, ok := want[p[0]]; ok {
			want[p[0]] = true
		}
	}
	for os, ok := range want {
		if !ok {
			t.Errorf("no %s platform", os)
		}
	}
}
