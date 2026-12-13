package reader

import (
	"errors"
	"testing"
)

// Round 17. The delivery ceiling bounds one operation, not the life of the
// Document: a viewer that reads the same page again and again must not run out.

// Without BeginOperation the ninth read of one honest page was refused (a
// 2,335 byte file, a 1 MiB page). With it each scope gets the same bound as the
// first: the same number of pages, no more.
func TestR17CeilingIsPerOperation(t *testing.T) {
	const pages = 400
	doc, err := Open(sharedContentFile(pages, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	first := pagesUntilRefused(t, doc, pages)
	if first < 1 {
		t.Fatalf("the first scope delivered %d pages; want some, then a refusal", first)
	}
	if _, err := doc.PageContent(1); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("past the ceiling, before a new scope: %v, want ErrOverBudget", err)
	}
	for scope := 0; scope < 20; scope++ {
		doc.BeginOperation()
		if got := pagesUntilRefused(t, doc, pages); got != first {
			t.Fatalf("scope %d delivered %d pages, the first delivered %d: the bound is not the same per operation", scope, got, first)
		}
	}
}

// A consumer that reads every page of a document in one operation holds the
// scope: a per-page BeginOperation inside it (a renderer's, an extractor's) does
// not reset the count, so the bound is the operation's, not the page count times
// the ceiling. Red without the `holds == 0` test in BeginOperation: every
// scope would then deliver `first` pages again.
func TestR17HoldOperationSpansItsPages(t *testing.T) {
	const pages = 400
	doc, err := Open(sharedContentFile(pages, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	first := pagesUntilRefused(t, doc, pages)
	if first < 1 {
		t.Fatalf("the first scope delivered %d pages", first)
	}

	end := doc.HoldOperation()
	inner := doc.HoldOperation() // nests: only the outermost resets
	delivered := 0
	for p := 1; p <= pages; p++ {
		doc.BeginOperation() // what a per-page renderer does
		if _, err := doc.PageContent(p); err != nil {
			if !errors.Is(err, ErrOverBudget) {
				t.Fatal(err)
			}
			break
		}
		delivered++
	}
	if delivered < 1 || delivered > first {
		t.Fatalf("a held scope delivered %d pages across per-page scopes, one scope allows %d", delivered, first)
	}
	inner()
	inner() // idempotent
	doc.BeginOperation()
	if _, err := doc.PageContent(1); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("an inner release ended the outer hold: %v", err)
	}
	end()
	doc.BeginOperation()
	if _, err := doc.PageContent(1); err != nil {
		t.Fatalf("after the last release a new scope: %v", err)
	}
}

// DecodeStream and its recovering forms hand out decoded bytes too, and are
// charged to the same ceiling: a stream decoded again and again is refused.
func TestR17DecodeStreamIsCharged(t *testing.T) {
	doc, err := Open(sharedContentFile(1, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	o, err := doc.Get(Ref{Num: 5})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := ToStream(o)
	if !ok {
		t.Fatal("object 5 is not a stream")
	}
	var refused error
	n := 0
	for ; n < 100000 && refused == nil; n++ {
		_, _, refused = doc.DecodeStream(s)
	}
	if !errors.Is(refused, ErrOverBudget) {
		t.Fatalf("%d decodes of a 1 MiB stream were never refused: %v", n, refused)
	}
	if n < 2 {
		t.Fatalf("refused at the first decode (%d): the ceiling is no use to an honest file", n)
	}
	dec := doc.DecodeStreamRecovering(s)
	if !dec.Recovered || !errors.Is(dec.Cause, ErrOverBudget) || len(dec.Data) != 0 {
		t.Fatalf("DecodeStreamRecovering past the ceiling: recovered=%v cause=%v data=%d", dec.Recovered, dec.Cause, len(dec.Data))
	}
	if dec := doc.DecodeStreamRecoveringLimit(s, 10); !dec.Recovered || !errors.Is(dec.Cause, ErrOverBudget) {
		t.Fatalf("DecodeStreamRecoveringLimit past the ceiling: recovered=%v cause=%v", dec.Recovered, dec.Cause)
	}
	doc.BeginOperation()
	if _, _, err := doc.DecodeStream(s); err != nil {
		t.Fatalf("a new scope: %v", err)
	}
}

// A cross-reference number wider than an int is not wrapped into another
// object's number. intCeiling stands for the 32-bit int on a 64-bit machine.
func TestR17XrefNumbersPastIntAreNotWrapped(t *testing.T) {
	restore := intCeiling
	defer func() { intCeiling = restore }()

	doc, err := Open(sharedContentFile(1, 10))
	if err != nil {
		t.Fatal(err)
	}
	intCeiling = 99
	doc.storeXrefStreamEntry(9001, 1, 10, 100) // generation past the ceiling
	doc.storeXrefStreamEntry(9002, 2, 100, 3)  // object stream number past it
	doc.storeXrefStreamEntry(9003, 2, 5, 100)  // index in the stream past it
	doc.storeXrefStreamEntry(9004, 1, 10, 99)  // at the ceiling: kept
	doc.storeXrefStreamEntry(9005, 2, 99, 3)   // at the ceiling: kept
	for num, want := range map[int]byte{9001: 'f', 9002: 'f', 9003: 'f', 9004: 'n', 9005: 'o'} {
		if got := doc.xref[num].kind; got != want {
			t.Errorf("entry %d is %q, want %q", num, got, want)
		}
	}

	if _, err := xrefIndex(Dict{"Size": Integer(100)}); err == nil {
		t.Error("/Size past the ceiling was accepted")
	}
	if _, err := xrefIndex(Dict{"Index": Array{Integer(0), Integer(100)}}); err == nil {
		t.Error("/Index past the ceiling was accepted")
	}
	if idx, err := xrefIndex(Dict{"Index": Array{Integer(0), Integer(99)}}); err != nil || len(idx) != 2 {
		t.Errorf("/Index at the ceiling: %v %v", idx, err)
	}
	table := func(start, gen string) error {
		doc.buf = []byte("xref\n" + start + " 1\n0000000010 " + gen + " n \ntrailer<<>>\n")
		_, err := doc.readXrefSection(0)
		return err
	}
	if err := table("100", "00000"); err == nil {
		t.Error("a subsection starting past the ceiling was accepted")
	}
	if err := table("99", "00000"); err != nil {
		t.Errorf("a subsection starting at the ceiling: %v", err)
	}
	if err := table("1", "00100"); err != nil {
		t.Errorf("a generation past the ceiling makes the entry free, not the table bad: %v", err)
	}
	if got := doc.xref[1].kind; got == 'n' && doc.xref[1].gen != 0 {
		t.Errorf("entry 1 kept a wrapped generation %d", doc.xref[1].gen)
	}
}
