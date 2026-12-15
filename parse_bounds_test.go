package reader

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// The parser builds structures out of bytes the file chooses, so two things
// about it must hold for any input: the STACK it uses is bounded (a Go stack
// overflow is fatal and no recover catches it), and the HEAP it builds is
// charged before it is built. These tests pin both, at every entry point.

func pbDeflate(t testing.TB, b []byte) []byte {
	t.Helper()
	var z bytes.Buffer
	w, _ := zlib.NewWriterLevel(&z, zlib.BestCompression)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return z.Bytes()
}

// pbObjStmFile is a file with no cross-reference table (Open rebuilds one)
// whose only payload is one Flate object stream holding decoded.
func pbObjStmFile(t testing.TB, n, first int, decoded []byte) []byte {
	z := pbDeflate(t, decoded)
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n")
	fmt.Fprintf(&f, "3 0 obj<</Type/ObjStm/N %d/First %d/Filter/FlateDecode/Length %d>>stream\n", n, first, len(z))
	f.Write(z)
	f.WriteString("\nendstream endobj\ntrailer<</Root 1 0 R>>\n")
	return f.Bytes()
}

// pbSharedOffsets: k index pairs, numbers 1000.., every one naming offset 0,
// where one array of m integers stands.
func pbSharedOffsets(t testing.TB, k, m int) []byte {
	var idx bytes.Buffer
	for i := 0; i < k; i++ {
		fmt.Fprintf(&idx, "%d 0 ", 1000+i)
	}
	body := "[" + strings.Repeat("1 ", m) + "]"
	return pbObjStmFile(t, k, idx.Len(), append(idx.Bytes(), body...))
}

func pbNest(open string, depth int) []byte {
	return []byte(strings.Repeat(open, depth))
}

const pbChild = "PARSE_BOUNDS_CHILD"

// TestParserNestingChild runs in a child process with a small maximum stack,
// so that a missing depth bound is a fatal error here and a failed exit status
// in the parent, never a crash of the test binary itself.
func TestParserNestingChild(t *testing.T) {
	if os.Getenv(pbChild) == "" {
		t.Skip("child only")
	}
	debug.SetMaxStack(16 << 20)
	const deep = 16_000_000 // the size of the review's 15 759-byte file

	for _, open := range []string{"[", "<</A "} {
		if _, _, err := ParseObject(pbNest(open, deep)); err == nil {
			t.Errorf("ParseObject accepted %q nested %d deep", open, deep)
		}
		s := NewContentScanner(pbNest(open, deep))
		for {
			if _, ok := s.Next(); !ok {
				break
			}
		}
		if s.Err() == nil {
			t.Errorf("ContentScanner accepted %q nested %d deep", open, deep)
		}
		if _, _, _, err := ParseIndirectObject(append([]byte("1 0 obj "), pbNest(open, deep)...), nil); err == nil {
			t.Errorf("ParseIndirectObject accepted %q nested %d deep", open, deep)
		}
	}

	// The same bytes through an object stream, at the default budget: Open
	// must return, not die.
	dec := append([]byte("1000 0 "), pbNest("[", deep)...)
	file := pbObjStmFile(t, 1, 7, dec)
	if len(file) > 20_000 {
		t.Fatalf("the file is %d bytes, the review's was 15 759", len(file))
	}
	if _, err := OpenWithOptions(file); err != nil {
		t.Logf("Open: %v", err)
	}
	fmt.Println("PARSE-BOUNDS-CHILD-DONE")
}

func TestParserNestingIsBoundedInEveryEntryPoint(t *testing.T) {
	if os.Getenv(pbChild) != "" {
		t.Skip("parent only")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestParserNestingChild$", "-test.v")
	cmd.Env = append(os.Environ(), pbChild+"=1", "GOMEMLIMIT=1GiB")
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("PARSE-BOUNDS-CHILD-DONE")) {
		o := string(out)
		if len(o) > 2000 {
			o = o[:2000]
		}
		t.Fatalf("child did not finish: %v\n%s", err, o)
	}
}

func TestParserDepthLimitIsExactAndLegitimateNestingPasses(t *testing.T) {
	for _, c := range []struct{ open, close string }{{"[", "]"}, {"<</A ", ">>"}} {
		ok := strings.Repeat(c.open, maxParseDepth) + "1 " + strings.Repeat(c.close, maxParseDepth)
		if _, _, err := ParseObject([]byte(ok)); err != nil {
			t.Errorf("%q nested %d (the limit) refused: %v", c.open, maxParseDepth, err)
		}
		over := strings.Repeat(c.open, maxParseDepth+1) + "1 " + strings.Repeat(c.close, maxParseDepth+1)
		if _, _, err := ParseObject([]byte(over)); err == nil {
			t.Errorf("%q nested %d (one over) accepted", c.open, maxParseDepth+1)
		}
	}
	// The depth is of nesting, not of length: a long flat array is fine, and a
	// parser reused after a refusal starts from zero again.
	flat := "[" + strings.Repeat("[] ", 10_000) + "]"
	if _, _, err := ParseObject([]byte(flat)); err != nil {
		t.Errorf("a flat array of 10 000 arrays refused: %v", err)
	}
}

// Every index pair naming the same offset parsed the same array again and kept
// each copy: 100 pairs of a 400 000-element array were a 1 210-byte file, 0.8 MB
// charged and 726 MB retained.
func TestObjectStreamPairsNamingOneOffsetParseOnce(t *testing.T) {
	const k, m = 100, 40_000
	file := pbSharedOffsets(t, k, m)
	var charged int64
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	d, err := OpenWithOptions(file, WithDecodeBudget(DecodeBudget{Charge: func(n int64) error { charged += n; return nil }}))
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// One copy costs about m*(costScalar+costSlot) = 2.5 MB; a hundred would
	// cost 250 MB, and so would be allocated.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 60<<20 {
		t.Errorf("Open allocated %d bytes for one array of %d elements named %d times", alloc, m, k)
	}
	found := 0
	for i := 0; i < k; i++ {
		o, err := d.Get(Ref{Num: 1000 + i})
		if err != nil {
			t.Fatal(err)
		}
		if a, ok := o.(Array); ok && len(a) == m {
			found++
		}
	}
	if found != 1 {
		t.Errorf("%d of the %d pairs yielded the array, want exactly the first", found, k)
	}
	if want := int64(m) * (costScalar + costSlot); charged < want {
		t.Errorf("charged %d bytes, the graph is at least %d", charged, want)
	}
	if charged > 2*int64(m)*(costScalar+costSlot) {
		t.Errorf("charged %d bytes: the array was charged more than once", charged)
	}
	runtime.KeepAlive(d)
}

func TestObjectStreamOverlappingPairsAreRefusedAndLaterNumberWins(t *testing.T) {
	// 5 0 at offset 0, 6 0 at offset 3 (inside 5's array), 7 0 at offset 8.
	idx := "5 0 6 3 7 8 "
	body := "[1 2 3] 42"
	file := pbObjStmFile(t, 3, len(idx), []byte(idx+body))
	d, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := d.Get(Ref{Num: 5}); fmt.Sprint(o) != "[1 2 3]" {
		t.Errorf("object 5 = %v", o)
	}
	if o, _ := d.Get(Ref{Num: 6}); o != nil && o != (Null{}) {
		t.Errorf("object 6 overlaps object 5 and was kept: %v", o)
	}
	if o, _ := d.Get(Ref{Num: 7}); fmt.Sprint(o) != "42" {
		t.Errorf("object 7 = %v, want 42", o)
	}
}

// What an object stream builds is charged to the budget's hook and bounded:
// a decoded stream just under the ceiling must not build a graph of a hundred
// times its size.
func TestObjectStreamGraphIsChargedAndBounded(t *testing.T) {
	const limit = 1 << 20
	m := limit/2 - 16 // "1 " x m is just under the ceiling
	file := pbSharedOffsets(t, 1, m)
	var charged int64
	d, err := OpenWithOptions(file, WithDecodeBudget(DecodeBudget{Limit: limit, Charge: func(n int64) error { charged += n; return nil }}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Get(Ref{Num: 1000})
	if !errors.Is(err, ErrOverBudget) {
		// Open may already have refused the stream; then the object is absent.
		if o, _ := d.Get(Ref{Num: 1000}); o != nil && o != (Null{}) {
			t.Fatalf("a graph of %d elements was built under a %d-byte ceiling: err=%v", m, limit, err)
		}
	}
	// The hook also hears the stream's own decoded bytes, up to limit.
	if max := d.allowance(d.budget) + parseChargeChunk + limit; charged > max {
		t.Errorf("charged %d bytes, more than the bound %d", charged, max)
	}

	// A hook that refuses stops the parse in flight.
	stop := errors.New("account full")
	var seen int64
	d2, err := OpenWithOptions(pbSharedOffsets(t, 1, 100_000), WithDecodeBudget(DecodeBudget{Charge: func(n int64) error {
		seen += n
		if seen > 1<<20 {
			return stop
		}
		return nil
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := d2.Get(Ref{Num: 1000}); o != nil && o != (Null{}) {
		t.Errorf("the hook refused, yet the object was built")
	}
	if seen > 1<<20+parseChargeChunk+(1<<20) {
		t.Errorf("the parse went on to %d bytes after the hook refused at 1 MiB", seen)
	}
}

// Every kind of node is charged before it is built, so a meter with room for
// less than the node refuses at that node and not later.
func TestParserRefusesEachKindOfNodeBeforeBuildingIt(t *testing.T) {
	for _, c := range []struct {
		src  string
		room int64
	}{
		{"1", costScalar - 1},
		{"1.5", costScalar - 1},
		{"(abc)", costScalar + 2},
		{"/Name", costScalar + 3},
		{"true", costScalar - 1},
		{"[1]", costArrayBase - 1},
		{"[1]", costArrayBase + costSlot - 1},
		{"<</A 1>>", costDictBase - 1},
		{"<</A 1>>", costDictBase + costDictEntry},
	} {
		p := &parser{lex: newLexer([]byte(c.src), 0, newParseMeter(c.room, nil))}
		if _, err := p.parseObject(); !errors.Is(err, ErrOverBudget) {
			t.Errorf("%q with room for %d bytes: err %v, want ErrOverBudget", c.src, c.room, err)
		}
	}
	// And the same inputs with room to spare parse.
	p := &parser{lex: newLexer([]byte("<</A [1 1.5 (abc) /N true]>>"), 0, newParseMeter(1<<20, nil))}
	if _, err := p.parseObject(); err != nil {
		t.Errorf("with room to spare: %v", err)
	}
}

// A hook that refuses at the end of a small stream, below the chunk size, still
// refuses: the remainder is flushed.
func TestObjectStreamHookRefusingAtTheEndIsHonoured(t *testing.T) {
	stop := errors.New("account full")
	file := pbSharedOffsets(t, 1, 10)
	armed := false
	d, err := OpenWithOptions(file, WithDecodeBudget(DecodeBudget{Charge: func(n int64) error {
		if armed && n >= costScalar*10 {
			return stop
		}
		return nil
	}}))
	if err != nil {
		t.Fatal(err)
	}
	armed = true
	// Open may have parsed the stream already; make it do so again, armed.
	d.objStms, d.cache = map[int]map[int]Object{}, map[int]Object{}
	if _, err := d.Get(Ref{Num: 1000}); !errors.Is(err, stop) {
		if o, _ := d.Get(Ref{Num: 1000}); o != nil && o != (Null{}) {
			t.Errorf("the hook refused the stream's graph, yet it was built: %v", err)
		}
	}
}

// A container is refused at its opening even when nothing follows that would
// be charged (an empty one), and the unmetered parser never touches a meter.
func TestParserChargesEmptyContainersAndUnmeteredParsesFreely(t *testing.T) {
	for _, c := range []struct {
		src  string
		room int64
	}{
		{"[]", costArrayBase - 1},
		{"<<>>", costDictBase - 1},
	} {
		p := &parser{lex: newLexer([]byte(c.src), 0, newParseMeter(c.room, nil))}
		if _, err := p.parseObject(); !errors.Is(err, ErrOverBudget) {
			t.Errorf("%q with room for %d bytes: err %v, want ErrOverBudget", c.src, c.room, err)
		}
		p = &parser{lex: newLexer([]byte(c.src), 0, newParseMeter(c.room+1+int64(len(c.src)), nil))}
		if _, err := p.parseObject(); err != nil {
			t.Errorf("%q with exact room: %v", c.src, err)
		}
	}
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("an unmetered parse panicked: %v", r)
		}
	}()
	if o, n, err := ParseObject([]byte("[1 <</A (x)>>]")); err != nil || n != 14 || o == nil {
		t.Errorf("ParseObject = %v, %d, %v", o, n, err)
	}
}

// A stream whose first object exceeds the parse bound is refused as a whole,
// with the error, even though a later object would fit.
func TestObjectStreamRefusalIsReturnedNotSkipped(t *testing.T) {
	big := "[" + strings.Repeat("1 ", 400) + "]"
	idx := fmt.Sprintf("1000 0 1001 %d ", len(big)+1)
	file := pbObjStmFile(t, 2, len(idx), []byte(idx+big+" 5"))
	d, err := OpenWithOptions(file, WithDecodeBudget(DecodeBudget{Limit: 1 << 10}))
	if err != nil {
		t.Fatal(err)
	}
	delete(d.objStms, 3) // Open already parsed it once and cached the refusal
	objs, err := d.objectStream(3)
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("err = %v, want ErrOverBudget", err)
	}
	if len(objs) != 0 {
		t.Errorf("a refused stream yielded %d objects", len(objs))
	}
}

// The bound is the document's, not each object stream's: two streams that each
// fit under it, but not together, are not both built.
func TestObjectStreamsShareOneParseAccount(t *testing.T) {
	body := "[" + strings.Repeat("1 ", 300) + "]" // ~19 KB of parsed objects
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n")
	for i, num := range []int{3, 4} {
		z := pbDeflate(t, []byte(fmt.Sprintf("%d 0 ", 1000+i)+body))
		fmt.Fprintf(&f, "%d 0 obj<</Type/ObjStm/N 1/First %d/Filter/FlateDecode/Length %d>>stream\n", num, len(fmt.Sprintf("%d 0 ", 1000+i)), len(z))
		f.Write(z)
		f.WriteString("\nendstream endobj\n")
	}
	f.WriteString("trailer<</Root 1 0 R>>\n")
	d, err := OpenWithOptions(f.Bytes(), WithDecodeBudget(DecodeBudget{Limit: 1 << 10}))
	if err != nil {
		t.Fatal(err)
	}
	delete(d.objStms, 3)
	delete(d.objStms, 4)
	d.acct = nil
	first, err1 := d.objectStream(3)
	second, err2 := d.objectStream(4)
	if err1 != nil || len(first) != 1 {
		t.Errorf("first stream: %d objects, %v", len(first), err1)
	}
	if !errors.Is(err2, ErrOverBudget) || len(second) != 0 {
		t.Errorf("second stream: %d objects, %v; want it refused by the shared account", len(second), err2)
	}
}

func TestContentOperandsAreBoundedPerOperation(t *testing.T) {
	// 3 million numbers in one TJ array: 6 MB of text, ~190 MB of objects.
	data := []byte("[" + strings.Repeat("1 ", 3_000_000) + "] TJ\n0 0 m\n")
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ops, err := Operations(data)
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatalf("a %d-byte operand was kept whole: %d operations", len(data), len(ops))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 200<<20 {
		t.Errorf("scanning allocated %d bytes before refusing", alloc)
	}
	// A refused operand ends the scan: the account is the lexer's, and stepping
	// a byte past it to look for a next operation would rescan the stream once
	// per byte. The error says so; the operations before it are kept.
	for _, op := range ops {
		if op.Operator == "m" {
			t.Errorf("the scan went on past a refused operand: %v", ops)
		}
	}

	// A long but ordinary TJ is untouched.
	ok := []byte("[" + strings.Repeat("(a) -20 ", 5_000) + "] TJ")
	ops, err = Operations(ok)
	if err != nil || len(ops) != 1 || len(ops[0].Operands[0].(Array)) != 10_000 {
		t.Errorf("an ordinary TJ of 10 000 elements: %d ops, err %v", len(ops), err)
	}
}

func TestOperationsListIsBoundedByTheBudget(t *testing.T) {
	data := []byte(strings.Repeat("1 0 m\n", 40_000))
	// Limit 4 KiB: the list may hold 16 * 4096 bytes' worth of operations.
	ops, err := OperationsBudget(data, DecodeBudget{Limit: 4 << 10})
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("40 000 operations under a 4 KiB ceiling: %d kept, err %v", len(ops), err)
	}
	if len(ops) > 16*4096/costOperation {
		t.Errorf("%d operations kept, more than the bound allows", len(ops))
	}
}
