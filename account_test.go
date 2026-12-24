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

// An offset is inside what was read when it is strictly inside one of the
// reads, whatever order they came in and however they overlap.
func TestInsideReadIsStrictlyInsideSomeRead(t *testing.T) {
	d := &Document{buf: make([]byte, 400)}
	if d.insideRead(6) {
		t.Fatal("inside a read before anything was read")
	}
	reads := [][2]int{
		{300, 400}, {10, 20}, {30, 40}, {15, 25}, {12, 15}, {25, 30}, // out of order, overlapping, touching
		{63, 64}, {64, 66}, {100, 100}, {127, 260}, // around the words the bits are kept in
	}
	for _, r := range reads {
		d.noteRead(r[0], r[1])
	}
	for off := 0; off <= len(d.buf); off++ {
		want := false
		for _, r := range reads {
			want = want || (r[0] < off && off < r[1])
		}
		if got := d.insideRead(off); got != want {
			t.Errorf("insideRead(%d) = %v, want %v", off, got, want)
		}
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
