package reader

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Round 13. Two walks copied or kept a value once per page or once per leaf,
// uncharged: the cost was (pages or leaves) x (what they share), from a file a
// few hundred kilobytes long. Both are now drawn from the document's account.

// r13SigNames: one parent field whose /T is tlen bytes with n leaf signature
// fields as /Kids: every leaf's qualified name is a fresh copy of the parent's.
func r13SigNames(n, tlen int, indirectT bool) []byte {
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R/AcroForm<</Fields[8 0 R]>>>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n")
	if indirectT {
		f.WriteString("8 0 obj<</Kids[")
		f.WriteString(strings.Repeat("<</FT/Sig/T 9 0 R/V<<>>>>", n))
		f.WriteString("]>>endobj\n9 0 obj(" + strings.Repeat("A", tlen) + ")endobj\n")
	} else {
		f.WriteString("8 0 obj<</T(" + strings.Repeat("A", tlen) + ")/Kids[")
		f.WriteString(strings.Repeat("<</FT/Sig/T(a)/V<<>>>>", n))
		f.WriteString("]>>endobj\n")
	}
	f.WriteString("trailer<</Root 1 0 R>>\n")
	return f.Bytes()
}

// heapGrowth runs f and returns what it allocated in total.
func heapGrowth(f func()) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc) - int64(before.TotalAlloc)
}

func TestR13SignatureNamesAreCharged(t *testing.T) {
	for _, indirect := range []bool{false, true} {
		file := r13SigNames(2000, 100_000, indirect)
		d, err := Open(file)
		if err != nil {
			t.Fatal(err)
		}
		var err2 error
		alloc := heapGrowth(func() { _, err2 = d.Signatures() })
		if !errors.Is(err2, ErrOverBudget) {
			t.Errorf("indirect=%v: %v, want a refusal by the account", indirect, err2)
		}
		// The refusal comes before the copies: bounded by the file, not by
		// leaves x name (200 MB for these 200 KB).
		if limit := 300 * int64(len(file)); alloc > limit {
			t.Errorf("indirect=%v: allocated %d B for a %d B file (limit %d)", indirect, alloc, len(file), limit)
		}
	}
	// What an honest form costs is unchanged.
	if sigs, err := mustOpen(t, r13SigNames(50, 20, false)).Signatures(); err != nil || len(sigs) != 0 && len(sigs) != 50 {
		t.Fatalf("an honest form: %d signatures, %v", len(sigs), err)
	}
}

// Leaves WITHOUT a /T of their own still copy the inherited name into the
// de-duplication key, so that copy is charged too.
func TestR13SignatureKeysAreCharged(t *testing.T) {
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R/AcroForm<</Fields[8 0 R]>>>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n")
	f.WriteString("8 0 obj<</T(" + strings.Repeat("A", 100_000) + ")/Kids[")
	f.WriteString(strings.Repeat("<</FT/Sig/V 9 0 R>>", 2000))
	f.WriteString("]>>endobj\n9 0 obj<<>>endobj\ntrailer<</Root 1 0 R>>\n")
	d, err := Open(f.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	var err2 error
	alloc := heapGrowth(func() { _, err2 = d.Signatures() })
	if !errors.Is(err2, ErrOverBudget) {
		t.Fatalf("%v, want a refusal by the account", err2)
	}
	if limit := 300 * int64(f.Len()); alloc > limit {
		t.Fatalf("allocated %d B for a %d B file (limit %d)", alloc, f.Len(), limit)
	}
}

// r13SharedReach: p pages, each naming ONE shared /Resources array of m
// references to tiny objects. Every page's reach is m+1 objects.
func r13SharedReach(p, m int) []byte {
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Count ")
	fmt.Fprintf(&f, "%d/Kids[", p)
	base := 10
	for i := 0; i < p; i++ {
		fmt.Fprintf(&f, "%d 0 R ", base+i)
	}
	f.WriteString("]>>endobj\n3 0 obj[")
	obase := base + p
	for i := 0; i < m; i++ {
		fmt.Fprintf(&f, "%d 0 R ", obase+i)
	}
	f.WriteString("]endobj\n")
	for i := 0; i < p; i++ {
		fmt.Fprintf(&f, "%d 0 obj<</Type/Page/Parent 2 0 R/Resources 3 0 R>>endobj\n", base+i)
	}
	for i := 0; i < m; i++ {
		fmt.Fprintf(&f, "%d 0 obj 0 endobj\n", obase+i)
	}
	f.WriteString("trailer<</Root 1 0 R>>\n")
	return f.Bytes()
}

func TestR13PartitionIsChargedPerPage(t *testing.T) {
	file := r13SharedReach(3000, 3000)
	d, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	var err2 error
	start := time.Now()
	alloc := heapGrowth(func() { _, err2 = d.Partition() })
	if !errors.Is(err2, ErrOverBudget) {
		t.Fatalf("Partition: %v, want a refusal by the account", err2)
	}
	// Unbounded this is pages x shared = 9M entries, 1 GB and seconds.
	if limit := 1500 * int64(len(file)); alloc > limit || time.Since(start) > 20*time.Second {
		t.Fatalf("allocated %d B in %v for a %d B file (limit %d)", alloc, time.Since(start), len(file), limit)
	}
	// A small shared document still partitions.
	if _, err := mustOpen(t, r13SharedReach(20, 20)).Partition(); err != nil {
		t.Fatalf("a small document: %v", err)
	}
}

// Measuring hint-table spans is drawn from the account: overlapping spans make
// the sum of the counts independent of the file.
func TestR13SpanLengthIsCharged(t *testing.T) {
	build := func() (*Document, *Linearization) {
		d := bareDoc(nil, nil, nil)
		d.buf = []byte("%PDF-1.7\n1 0 obj\n<< >>\nendobj\n")
		d.xref[1] = xrefEntry{kind: 'n', offset: 9}
		d.xref[2] = xrefEntry{kind: 'n', offset: 9}
		return d, &Linearization{FirstPageObject: 1}
	}
	// Nothing left: refused at the first object.
	d, lin := build()
	d.account().left = 0
	// (an object the table does not list: the step is refused BEFORE it looks)
	if _, _, err := spanLength(d.buf, d, lin, 5, 2); !errors.Is(err, ErrOverBudget) {
		t.Errorf("an empty account: %v, want a refusal", err)
	}
	// Enough for the step but not for the bytes it measured.
	d, lin = build()
	d.account().left = costPartitionEntry
	if _, _, err := spanLength(d.buf, d, lin, 1, 1); !errors.Is(err, ErrOverBudget) {
		t.Errorf("an account that cannot pay for the bytes: %v, want a refusal", err)
	}
	// And an honest span still measures.
	d, lin = build()
	if _, ok, err := spanLength(d.buf, d, lin, 1, 2); err != nil || !ok {
		t.Errorf("an honest span: ok=%v err=%v", ok, err)
	}
}

// Linearize reaches Partition, so it has the same bound.
func TestR13LinearizeIsBoundedToo(t *testing.T) {
	d, err := Open(r13SharedReach(3000, 3000))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Linearize(); err == nil {
		t.Fatal("Linearize accepted a document whose partition the account refuses")
	}
}
