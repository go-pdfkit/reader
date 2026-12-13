package reader

import (
	"go/ast"
	goparser "go/parser"
	gotoken "go/token"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The oracle only guards what it drives. This file derives the exported API
// from the package's own source (not from a list somebody keeps) and fails when
// an exported function or method is neither exercised by oracleExercise (which
// calls touch) nor exempted below with a reason. A new exported entry point is
// therefore RED until the oracle runs it.

var (
	touchMu sync.Mutex
	touched = map[string]bool{}
)

// touch records that the oracle exercised the named entry point ("Func" or
// "Type.Method").
func touch(name string) {
	touchMu.Lock()
	touched[name] = true
	touchMu.Unlock()
}

// oracleExempt: exported names that take no input from the file, with why.
var oracleExempt = map[string]string{
	"Document.BeginOperation": "resets the delivery counter and reads nothing from the file; TestR17CeilingIsPerOperation drives it",
	"Document.ContentScanner": "binds a scanner to the document's budget and ceiling and reads nothing itself; TestDocumentScannerChargesInlineTrialsToTheCeiling drives it over inline-image bombs",
	"Document.HoldOperation":  "resets the delivery counter and reads nothing from the file; TestR17HoldOperationSpansItsPages drives it",
}

// exportedAPI lists every exported function and method of the package's
// non-test files, by parsing them.
func exportedAPI(tb testing.TB) []string {
	tb.Helper()
	fset := gotoken.NewFileSet()
	pkgs, err := goparser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		tb.Fatal(err)
	}
	var out []string
	for _, p := range pkgs {
		for _, f := range p.Files {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || !fd.Name.IsExported() {
					continue
				}
				if fd.Recv == nil {
					out = append(out, fd.Name.Name)
					continue
				}
				t := fd.Recv.List[0].Type
				if s, ok := t.(*ast.StarExpr); ok {
					t = s.X
				}
				if id, ok := t.(*ast.Ident); ok && id.IsExported() {
					out = append(out, id.Name+"."+fd.Name.Name)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestOracleCoversTheExportedAPI(t *testing.T) {
	oracleExercise([]byte(oracleSeed))
	// Open and OpenWithPassword are one-line wrappers of OpenWithOptions (the
	// call oracleExercise measures); they are run on the seed only, because an
	// unhooked Open of a hostile file would double its allocation against an
	// unchanged charge.
	touch("Open")
	touch("OpenWithPassword")
	if d, err := Open([]byte(oracleSeed)); err != nil || d.PageCount() != 1 {
		t.Fatalf("Open(seed) = %v, %v", d, err)
	}
	if _, err := OpenWithPassword([]byte(oracleSeed), ""); err != nil {
		t.Fatal(err)
	}
	// The decode wrappers over a default budget, on the seed's content stream.
	d, _ := Open([]byte(oracleSeed))
	o, _ := d.Get(Ref{Num: 4})
	s, ok := ToStream(o)
	if !ok {
		t.Fatal("seed object 4 is not a stream")
	}
	res := d.Resolver()
	touch("DecodeStream")
	touch("DecodeStreamRecovering")
	touch("Decode")
	touch("DecodeRecovering")
	touch("DecodeRecoveringLimit")
	if _, _, err := DecodeStream(s, res); err != nil {
		t.Fatal(err)
	}
	_ = DecodeStreamRecovering(s, res)
	_, _, _ = Decode(s.Dict, s.Raw, res)
	_ = DecodeRecovering(s.Dict, s.Raw, res)
	_ = DecodeRecoveringLimit(s.Dict, s.Raw, res, oracleLimit)
	var missing []string
	for _, name := range exportedAPI(t) {
		if touched[name] {
			continue
		}
		if _, ok := oracleExempt[name]; ok {
			continue
		}
		missing = append(missing, name)
	}
	for name := range oracleExempt {
		if touched[name] {
			t.Errorf("%s is exempted but the oracle exercises it: drop the exemption", name)
		}
	}
	if len(missing) > 0 {
		t.Errorf("exported entry points the oracle does not exercise (%d): %v", len(missing), missing)
	}
}
