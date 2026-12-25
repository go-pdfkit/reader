package reader

import (
	"bytes"
	"errors"
	"testing"
)

// More refusals of the single account, each pinned by one observable effect.

func TestALexerOnARefusedAccountDoesNoWork(t *testing.T) {
	m := newParseMeter(2, nil)
	_ = m.spend(100) // refused
	l := newLexer([]byte("   12345 678"), 0, m)
	if _, err := l.next(); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("next on a refused account = %v", err)
	}
	if l.pos != 0 {
		t.Errorf("the lexer scanned %d bytes for a refused account", l.pos)
	}
}

func TestATokenThatOverrunsTheAccountIsNotReturned(t *testing.T) {
	m := newParseMeter(1, nil)
	l := newLexer([]byte("12345"), 0, m)
	tok, err := l.next()
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("a 5-byte token on a 1-byte account = %v", err)
	}
	if tok.kind != 0 || tok.text != nil {
		t.Errorf("a refused token was returned: %+v", tok)
	}
}

func TestFlushOfARefusedAccountReturnsTheRefusal(t *testing.T) {
	called := 0
	m := newParseMeter(10, func(int64) error { called++; return nil })
	if err := m.spend(5); err != nil {
		t.Fatal(err)
	}
	_ = m.spend(100) // refused; 5 bytes are still pending
	if err := m.flush(); !errors.Is(err, ErrOverBudget) {
		t.Errorf("flush of a refused account = %v", err)
	}
	if called != 0 {
		t.Errorf("the hook was called %d times for a refused account", called)
	}
}

func TestADocumentParseReportsTheHookRefusingAtFlush(t *testing.T) {
	stop := errors.New("account full")
	armed := false
	d, err := OpenWithOptions([]byte(acctPlainFile), WithDecodeBudget(DecodeBudget{Charge: func(int64) error {
		if armed {
			return stop
		}
		return nil
	}}))
	if err != nil {
		t.Fatal(err)
	}
	_ = d.account().flush()
	d.cache = map[int]Object{}
	armed = true
	if _, err := d.Get(Ref{Num: 1}); !errors.Is(err, stop) {
		t.Errorf("the hook refused at flush and Get returned %v", err)
	}
}

func TestARebuiltFileSkipsAHeaderInsideAnObjectAlreadyRead(t *testing.T) {
	d, err := Open([]byte(acctPlainFile))
	if err != nil {
		t.Fatal(err)
	}
	d.repaired = true
	d.spans = nil // forget what the rebuild read
	d.noteRead(0, len(d.buf))
	// A header that parses as a whole object, inside the span of the first.
	two := bytes.Index(d.buf, []byte("2 0 obj"))
	d.spans = nil
	d.noteRead(0, two+3)
	obj, err := d.getAtOffset(2, xrefEntry{kind: 'n', offset: int64(two)})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := obj.(Null); !ok {
		t.Errorf("an offset inside a read object gave %T, want Null", obj)
	}
	d.repaired = false
	if obj, _ := d.getAtOffset(1, xrefEntry{kind: 'n', offset: 9}); obj == nil {
		t.Log("not repaired: the offset is parsed, not skipped")
	} else if _, ok := obj.(Null); ok {
		t.Errorf("a document that was not rebuilt skipped an offset")
	}
	// A rebuilt file, an offset outside every span read: it is parsed.
	d.repaired = true
	d.spans = nil
	if obj, err := d.getAtOffset(1, xrefEntry{kind: 'n', offset: 9}); err != nil {
		t.Fatal(err)
	} else if _, ok := ToDict(obj); !ok {
		t.Errorf("an offset outside every read span gave %T, want the object", obj)
	}
}
