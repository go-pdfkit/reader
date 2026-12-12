package reader

import (
	"bytes"
	"fmt"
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
