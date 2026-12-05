package reader

import "testing"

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
