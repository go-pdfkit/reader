package reader

import (
	"errors"
	"testing"
)

// The account remembers a refusal, so a caller that ignores one is refused again
// by the very next request and ends with the same error: the check looks dead.
// What it saves is the request, and the account counts those. Each test below
// stops the account at one named charge and asserts that nothing was asked of it
// afterwards.

func TestAParserStopsAtTheFirstRefusal(t *testing.T) {
	cases := []struct {
		name  string
		src   string
		limit int64 // exactly what the bytes before the charge cost
		run   func(p *parser) error
	}{
		{"collection base", "[]", 1, func(p *parser) error {
			tok, err := p.lex.next()
			if err != nil {
				return err
			}
			_, err = p.parseFrom(tok)
			return err
		}},
		{"array slot", "1]", 1, func(p *parser) error { _, err := p.parseArray(); return err }},
		{"dictionary entry", "/A 1>>", 2, func(p *parser) error { _, err := p.parseDict(); return err }},
		{"stream node", "\nabc\nendstream", costDictBase - 1, func(p *parser) error {
			_, err := p.readStream(Dict{"Length": Integer(3)}, 0)
			return err
		}},
	}
	for _, c := range cases {
		m := newParseMeter(c.limit, nil)
		p := &parser{lex: newLexer([]byte(c.src), 0, m)}
		if err := c.run(p); !errors.Is(err, ErrOverBudget) {
			t.Errorf("%s: err = %v", c.name, err)
		}
		if m.asked != 0 {
			t.Errorf("%s: %d requests made after the refusal", c.name, m.asked)
		}
	}
}

// The account's balance after a parse is the one observable that tells a
// missing charge from a present one when a later call would refuse anyway: a
// node that was built must have been paid for, whatever happens next.

func TestEachNodeIsChargedAtLeastItsCostModel(t *testing.T) {
	cases := []struct {
		name string
		src  string
		min  int64 // the nodes alone; the lexer's bytes come on top
		ind  bool
	}{
		{"empty array", "[]", costArrayBase, false},
		{"empty dictionary", "<<>>", costDictBase, false},
		{"array slot and scalar", "[1]", costArrayBase + costSlot + costScalar, false},
		{"dictionary entry", "<</A 1>>", costDictBase + costDictEntry + 1 + costScalar, false},
		{"stream by its length", "1 0 obj<</Length 3>>stream\nabc\nendstream endobj",
			2*costDictBase + costDictEntry + int64(len("Length")) + costScalar, true},
		{"stream by a scan", "1 0 obj<</Length 99>>stream\nabc\nendstream endobj",
			2*costDictBase + costDictEntry + int64(len("Length")) + costScalar, true},
	}
	const limit = 1 << 20
	for _, c := range cases {
		m := newParseMeter(limit, nil)
		var err error
		if c.ind {
			_, _, _, err = parseIndirectWith([]byte(c.src), nil, m)
		} else {
			_, _, err = parseObjectWith([]byte(c.src), m)
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if spent := limit - m.left; spent < c.min {
			t.Errorf("%s: %d bytes charged for nodes costing at least %d", c.name, spent, c.min)
		}
	}
}
