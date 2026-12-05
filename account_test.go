package reader

import (
	"errors"
	"testing"
)

// Tests of the single account: the refusals every path must carry, one at a
// time, so that no branch of them is held up by luck.

const acctPlainFile = "%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\ntrailer<</Root 1 0 R>>\n"

func TestAccountRefusalIsSticky(t *testing.T) {
	m := newParseMeter(10, nil)
	if err := m.spend(100); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("spend over the limit = %v", err)
	}
	if err := m.spend(1); !errors.Is(err, ErrOverBudget) {
		t.Errorf("a refused account accepted 1 more byte: %v", err)
	}
	l := newLexer([]byte("1 2 3"), 0, m)
	if _, err := l.next(); !errors.Is(err, ErrOverBudget) {
		t.Errorf("a lexer on a refused account produced a token: %v", err)
	}
}

func TestStreamReadsAreChargedAtEveryStep(t *testing.T) {
	for _, src := range []string{
		"1 0 obj<</Length 3>>stream\nabc\nendstream endobj",
		"1 0 obj<</Length 99>>stream\nabc\nendstream endobj",
		"1 0 obj<</Length 99>>stream\nabcabcabcabcabcabcabcabcabcabcabcabcabcabc",
	} {
		refused := 0
		for limit := int64(0); limit < 400; limit++ {
			_, _, _, err := parseIndirectWith([]byte(src), nil, newParseMeter(limit, nil))
			if errors.Is(err, ErrOverBudget) {
				refused++
			}
		}
		if refused == 0 {
			t.Errorf("%q was never refused", src)
		}
		if _, _, _, err := parseIndirectWith([]byte(src), nil, newParseMeter(1<<20, nil)); errors.Is(err, ErrOverBudget) {
			t.Errorf("%q refused under a large account", src)
		}
	}
}

func TestNoteReadMergesOverlappingSpans(t *testing.T) {
	d := &Document{}
	d.noteRead(10, 20)
	d.noteRead(30, 40)
	d.noteRead(15, 25) // starts inside the first: keeps its start
	d.noteRead(12, 15) // ends inside the merged one: keeps its end
	want := []span{{10, 25}, {30, 40}}
	if len(d.spans) != len(want) || d.spans[0] != want[0] || d.spans[1] != want[1] {
		t.Fatalf("spans = %v, want %v", d.spans, want)
	}
	d.noteRead(5, 35)
	if len(d.spans) != 1 || d.spans[0] != (span{5, 40}) {
		t.Fatalf("spans after a covering read = %v", d.spans)
	}
	if !d.insideRead(6) || d.insideRead(5) || d.insideRead(40) {
		t.Errorf("insideRead disagrees with %v", d.spans)
	}
}

func TestRecordXrefIsRefusedByAFullAccount(t *testing.T) {
	d := &Document{acct: newParseMeter(costXrefEntry, nil)}
	if !d.recordXref() {
		t.Fatal("the first entry was refused")
	}
	if d.recordXref() || d.xrefErr == nil {
		t.Fatalf("a full account recorded another entry (err %v)", d.xrefErr)
	}
	first := d.xrefErr
	if d.recordXref() || d.xrefErr != first {
		t.Errorf("the first refusal was not kept")
	}
}

func TestRepairIsRefusedByAFullAccount(t *testing.T) {
	d, err := Open([]byte(acctPlainFile))
	if err != nil {
		t.Fatal(err)
	}
	d.acct = newParseMeter(costXrefEntry, nil)
	if err := d.repair(); !errors.Is(err, ErrOverBudget) {
		t.Errorf("repair on a full account = %v", err)
	}
}

func TestRetryAfterRepairIsRefusedByAFullAccount(t *testing.T) {
	// The room left after the rebuild's own charges is found by walking the
	// limit up: some room refuses the object's parse itself.
	for room := int64(2 * costXrefEntry); room < 4000; room += 4 {
		d, err := Open([]byte(acctPlainFile))
		if err != nil {
			t.Fatal(err)
		}
		d.repaired = false
		d.acct = newParseMeter(room, nil)
		if _, err := d.retryAfterRepair(1, errors.New("cause")); errors.Is(err, ErrOverBudget) {
			return
		}
	}
	t.Error("no account size made retryAfterRepair refuse the object's parse")
}

func TestObjectStreamFlushRefusalIsReturned(t *testing.T) {
	stop := errors.New("account full")
	file := pbSharedOffsets(t, 1, 10)
	open := func(failAt int) (*Document, *int) {
		calls := new(int)
		d, err := OpenWithOptions(file, WithDecodeBudget(DecodeBudget{Charge: func(int64) error {
			if *calls > 0 {
				*calls++
				if *calls == failAt {
					return stop
				}
			}
			return nil
		}}))
		if err != nil {
			t.Fatal(err)
		}
		d.objStms, d.cache = map[int]map[int]Object{}, map[int]Object{}
		_ = d.account().flush()
		*calls = 1
		return d, calls
	}
	d, calls := open(0)
	if _, err := d.objectStream(3); err != nil {
		t.Fatal(err)
	}
	last := *calls
	d, _ = open(last)
	if _, err := d.objectStream(3); !errors.Is(err, stop) {
		t.Errorf("the hook refused the last charge (call %d) and objectStream returned %v", last, err)
	}
}
