package reader

import (
	"bytes"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
)

// Read-pass findings of round 16 (ported from the reviewer's repros, which only
// logged): each of these goes red without its fix.

func readPassPanics(f func()) (crash any) {
	defer func() { crash = recover() }()
	f()
	return nil
}

// A /Length near MaxInt64 wraps start+n negative.
func TestR16RStreamLengthOverflow(t *testing.T) {
	obj := []byte("1 0 obj\n<</Length 9223372036854775807>>\nstream\nx\nendstream\nendobj\n")
	if crash := readPassPanics(func() { _, _, _, _ = ParseIndirectObject(obj, nil) }); crash != nil {
		t.Fatalf("ParseIndirectObject panicked: %v", crash)
	}

	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	o1 := b.Len()
	b.WriteString("1 0 obj\n<</Type/Catalog/Pages 2 0 R>>\nendobj\n")
	o2 := b.Len()
	b.WriteString("2 0 obj\n<</Type/Pages/Kids[3 0 R]/Count 1>>\nendobj\n")
	o3 := b.Len()
	b.WriteString("3 0 obj\n<</Type/Page/Parent 2 0 R/Contents 4 0 R>>\nendobj\n")
	o4 := b.Len()
	b.WriteString("4 0 obj\n<</Length 9223372036854775807>>\nstream\nx\nendstream\nendobj\n")
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 5\n0000000000 65535 f \n%010d 00000 n \n%010d 00000 n \n%010d 00000 n \n%010d 00000 n \n", o1, o2, o3, o4)
	fmt.Fprintf(&b, "trailer\n<</Size 5/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", x)
	file := b.Bytes()
	if crash := readPassPanics(func() {
		d, err := Open(file)
		if err != nil {
			return
		}
		_, _ = d.Get(Ref{Num: 4})
	}); crash != nil {
		t.Fatalf("Open+Get panicked: %v", crash)
	}
}

func readPassSharedDirectArray(pages, elems int) []byte {
	var b bytes.Buffer
	offs := make([]int, pages+4)
	b.WriteString("%PDF-1.7\n")
	offs[1] = b.Len()
	b.WriteString("1 0 obj\n<</Type/Catalog/Pages 2 0 R>>\nendobj\n")
	offs[2] = b.Len()
	fmt.Fprintf(&b, "2 0 obj\n<</Type/Pages/Count %d/Kids[", pages)
	for i := 0; i < pages; i++ {
		fmt.Fprintf(&b, "%d 0 R ", i+4)
	}
	b.WriteString("]>>\nendobj\n")
	offs[3] = b.Len()
	b.WriteString("3 0 obj\n[")
	b.WriteString(strings.Repeat("0 ", elems))
	b.WriteString("]\nendobj\n")
	for i := 0; i < pages; i++ {
		offs[i+4] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n<</Type/Page/Parent 2 0 R/Resources<</X 3 0 R>>>>\nendobj\n", i+4)
	}
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", pages+4)
	for i := 1; i < pages+4; i++ {
		fmt.Fprintf(&b, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&b, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", pages+4, x)
	return b.Bytes()
}

// A shared object's direct elements are walked once, not once per page: the
// allocation is exact under load, unlike the time.
func TestR16RPartitionRewalksSharedDirectElements(t *testing.T) {
	file := readPassSharedDirectArray(1000, 50000)
	d, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	_, err = d.Partition()
	runtime.ReadMemStats(&m1)
	got := int64(m1.TotalAlloc - m0.TotalAlloc)
	t.Logf("%d-byte file: Partition err=%v, %d MiB allocated", len(file), err, got>>20)
	if got > 64<<20 {
		t.Errorf("Partition allocated %d MiB for a %d-byte file: the shared array is re-walked per page", got>>20, len(file))
	}
}

func readPassSigLeaves(kids, gapBytes int) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	o1 := b.Len()
	b.WriteString("1 0 obj\n<</Type/Catalog/Pages 2 0 R/AcroForm<</Fields[3 0 R]>>>>\nendobj\n")
	o2 := b.Len()
	b.WriteString("2 0 obj\n<</Type/Pages/Kids[]/Count 0>>\nendobj\n")
	o3 := b.Len()
	b.WriteString("3 0 obj\n<</FT/Sig/T(s)/V<</ByteRange[0 ")
	brAt := b.Len()
	b.WriteString("0000000000 0000000000 0000000000]/Contents")
	gapStart := b.Len()
	b.WriteString("<")
	b.WriteString(strings.Repeat("ab", gapBytes))
	b.WriteString(">")
	gapEnd := b.Len()
	b.WriteString(">>/Kids[")
	b.WriteString(strings.Repeat("<<>>", kids))
	b.WriteString("]>>\nendobj\n")
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 4\n0000000000 65535 f \n%010d 00000 n \n%010d 00000 n \n%010d 00000 n \n", o1, o2, o3)
	fmt.Fprintf(&b, "trailer\n<</Size 4/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", x)
	out := b.Bytes()
	copy(out[brAt:], fmt.Sprintf("%010d %010d %010d", gapStart, gapEnd, len(out)-gapEnd))
	return out
}

// A direct /V inherited by N direct kids is judged once.
func TestR16RSignatureGapComparedPerLeaf(t *testing.T) {
	d, err := Open(readPassSigLeaves(2000, 1<<10))
	if err != nil {
		t.Fatal(err)
	}
	before := contentsCompared.Load()
	sigs, err := d.Signatures()
	if err != nil {
		t.Fatal(err)
	}
	if len(sigs) < 2000 {
		t.Fatalf("%d signatures, want a field per kid", len(sigs))
	}
	if n := contentsCompared.Load() - before; n > 2 {
		t.Errorf("the gap was compared %d times for one /V dictionary", n)
	}
}

// A declared length that runs past the buffer is not believed, and nothing is
// sliced with it: the stream is found by its endstream keyword.
func TestADeclaredLengthPastTheBufferIsNotSliced(t *testing.T) {
	for _, l := range []string{"7", "8", "100", "2147483647"} {
		src := []byte("1 0 obj\n<</Length " + l + ">>\nstream\nabc\nendstream\nendobj\n")
		var raw []byte
		if crash := readPassPanics(func() {
			_, o, _, err := ParseIndirectObject(src, nil)
			if err != nil {
				t.Errorf("/Length %s: %v", l, err)
				return
			}
			raw = o.(*Stream).Raw
		}); crash != nil {
			t.Fatalf("/Length %s panicked: %v", l, crash)
		}
		if string(raw) != "abc" {
			t.Errorf("/Length %s: raw %q, want abc", l, raw)
		}
	}
	// A length that fits and is followed by endstream is believed over the first
	// endstream the data spells.
	_, in, _, err := ParseIndirectObject([]byte("1 0 obj\n<</Length 20>>\nstream\nabc endstream xyz 12\nendstream\nendobj\n"), nil)
	if err != nil || string(in.(*Stream).Raw) != "abc endstream xyz 12" {
		t.Errorf("a believed /Length: %v %v", in, err)
	}
	// The exact length is believed.
	_, o, _, err := ParseIndirectObject([]byte("1 0 obj\n<</Length 3>>\nstream\nabc\nendstream\nendobj\n"), nil)
	if err != nil || string(o.(*Stream).Raw) != "abc" {
		t.Errorf("exact /Length: %v %v", o, err)
	}
}

// An inline image whose dictionary promises more bytes than the content holds
// is searched for its EI, and no slice is cut at the promised length.
func TestAnInlineImageLongerThanItsContentIsNotSliced(t *testing.T) {
	d := Dict{"W": Integer(10), "H": Integer(10), "BPC": Integer(8), "CS": Name("G")}
	var end int
	var err error
	if crash := readPassPanics(func() { end, err = inlineImageEnd([]byte("abc EI"), 0, d) }); crash != nil {
		t.Fatalf("inlineImageEnd panicked: %v", crash)
	}
	if err != nil || end != 3 {
		t.Errorf("end = %d, %v; the scan for EI should find 3", end, err)
	}
	// The promised length, when an EI follows it, is believed over an EI the
	// data spells earlier.
	one := Dict{"W": Integer(10), "H": Integer(1), "BPC": Integer(8), "CS": Name("G")}
	if end, err := inlineImageEnd([]byte("ab EI cdef EI"), 0, one); err != nil || end != 10 {
		t.Errorf("end = %d, %v; want 10", end, err)
	}
	// The promised length, when an EI follows it, is believed.
	data := append(bytes.Repeat([]byte{'a'}, 100), " EI"...)
	if end, err := inlineImageEnd(data, 0, d); err != nil || end != 100 {
		t.Errorf("end = %d, %v; want 100", end, err)
	}
}

// A promise near the int ceiling must not be added to the start: the sum wraps
// negative and indexes the content with it. Without the fix (start+n <= len(b))
// this panics.
func TestR17AnInlinePromisePastTheIntCeilingIsNotAdded(t *testing.T) {
	b := []byte("0123456789 EI")
	for _, n := range []int{math.MaxInt, math.MaxInt - 5, math.MaxInt32} {
		var end int
		var ok bool
		if crash := readPassPanics(func() { end, ok = promisedEnd(b, 3, n) }); crash != nil {
			t.Fatalf("promisedEnd(n=%d) panicked: %v", n, crash)
		}
		if ok {
			t.Errorf("promisedEnd(n=%d) = %d, true; the content does not hold it", n, end)
		}
	}
	if end, ok := promisedEnd(b, 3, 7); !ok || end != 10 {
		t.Errorf("promisedEnd(3, 7) = %d, %v; want 10, true", end, ok)
	}
}

// The meter hands its charge to the hook once a chunk is pending, exactly at
// the chunk and not a byte later.
func TestParseMeterChargesAtTheChunkBoundary(t *testing.T) {
	var charged int64
	m := newParseMeter(1<<30, func(n int64) error { charged += n; return nil })
	if err := m.spend(parseChargeChunk - 1); err != nil {
		t.Fatal(err)
	}
	if charged != 0 {
		t.Fatalf("one byte under the chunk, %d bytes were charged", charged)
	}
	if err := m.spend(1); err != nil {
		t.Fatal(err)
	}
	if charged != parseChargeChunk {
		t.Errorf("at the chunk, %d bytes were charged, want %d", charged, parseChargeChunk)
	}
}

// On a 32-bit build int(4294967297) is 1: an object number, a generation or a
// reference that large named another object. The ceiling is lowered here to what
// a 32-bit int holds, so the 64-bit test run takes the same branch.
func TestR16RIntegerTokensPastIntAreRefused(t *testing.T) {
	restore := intCeiling
	defer func() { intCeiling = restore }()
	intCeiling = 99

	for _, src := range []string{
		"100 0 obj\n<<>>\nendobj\n",
		"7 100 obj\n<<>>\nendobj\n",
		"7 0 obj\n[100 0 R]\nendobj\n",
		"7 0 obj\n[1 100 R]\nendobj\n",
	} {
		if _, _, _, err := ParseIndirectObject([]byte(src), nil); err == nil {
			t.Errorf("%q was accepted with a number past int", src)
		}
	}
	if _, _, _, err := ParseIndirectObject([]byte("7 0 obj\n[99 0 R]\nendobj\n"), nil); err != nil {
		t.Errorf("a reference at the ceiling was refused: %v", err)
	}
}
