package reader

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// streamSpent parses one stream whose /Length stops short of endstream by pad
// bytes of white-space, and returns what the parse charged.
func streamSpent(t *testing.T, pad int) int64 {
	t.Helper()
	const limit = 1 << 30
	m := newParseMeter(limit, nil)
	src := "1 0 obj<</Length 3>>stream\nabc" + strings.Repeat(" ", pad) + "endstream endobj"
	if _, _, _, err := parseIndirectWith([]byte(src), nil, m); err != nil {
		t.Fatal(err)
	}
	return limit - m.left
}

// The white-space skipped to reach endstream is work, so it is charged byte for
// byte. The test counts the charge, not the time.
func TestWhiteSpaceBeforeEndstreamIsCharged(t *testing.T) {
	const pad = 100000
	if got := streamSpent(t, pad) - streamSpent(t, 0); got < pad {
		t.Errorf("%d bytes of white-space were charged %d", pad, got)
	}
}

func TestWhiteSpaceBeforeEndstreamCanBeRefused(t *testing.T) {
	const pad = 100000
	m := newParseMeter(pad/2, nil)
	src := "1 0 obj<</Length 3>>stream\nabc" + strings.Repeat(" ", pad) + "endstream endobj"
	if _, _, _, err := parseIndirectWith([]byte(src), nil, m); !errors.Is(err, ErrOverBudget) {
		t.Errorf("err = %v, want ErrOverBudget", err)
	}
	// The refusal is heard where it is made: nothing is read or built after it.
	if m.asked != 0 {
		t.Errorf("the account was asked %d more times after refusing", m.asked)
	}
}

// nestedPadded is n streams, each inside the previous one, whose lengths all end
// at the start of one long run of white-space before the only endstream.
func nestedPadded(n, pad int) []byte {
	const w = len("0000003 0 obj<</Length 000000000>>stream\n")
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	for i := n; i > 2; i-- {
		fmt.Fprintf(&b, "%07d 0 obj<</Length %09d>>stream\n", i, w*(i-3)+1)
	}
	b.WriteString("x\n" + strings.Repeat(" ", pad))
	b.WriteString("endstream endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\ntrailer<</Root 1 0 R>>\n")
	return b.Bytes()
}

// Streams sharing one run of white-space draw it from the document's account
// each time, so the account ends them: the work stays linear in the file.
func TestNestedStreamsSharingWhiteSpaceExhaustTheAccount(t *testing.T) {
	const n = 2000
	d, err := Open(nestedPadded(n, 41*n))
	if err != nil {
		if !errors.Is(err, ErrOverBudget) {
			t.Fatal(err)
		}
		return
	}
	if err := d.account().spend(0); !errors.Is(err, ErrOverBudget) {
		t.Errorf("%d streams skipped %d bytes each and the account was not exhausted: %v", n, 41*n, err)
	}
}

// afterStreamSpent parses one stream with pad spaces and tabs between the stream
// keyword and its end-of-line, and returns what the parse charged.
func afterStreamSpent(t *testing.T, pad int) int64 {
	t.Helper()
	const limit = 1 << 30
	m := newParseMeter(limit, nil)
	src := "1 0 obj<</Length 3>>stream" + strings.Repeat(" \t", pad/2) + "\nabc\nendstream endobj"
	if _, _, _, err := parseIndirectWith([]byte(src), nil, m); err != nil {
		t.Fatal(err)
	}
	return limit - m.left
}

// The spaces and tabs skipped after the stream keyword are work too.
func TestWhiteSpaceAfterStreamIsCharged(t *testing.T) {
	const pad = 100000
	if got := afterStreamSpent(t, pad) - afterStreamSpent(t, 0); got < pad {
		t.Errorf("%d bytes of white-space were charged %d", pad, got)
	}
}

func TestWhiteSpaceAfterStreamCanBeRefused(t *testing.T) {
	const pad = 100000
	m := newParseMeter(pad/2, nil)
	src := "1 0 obj<</Length 3>>stream" + strings.Repeat(" ", pad) + "\nabc\nendstream endobj"
	if _, _, _, err := parseIndirectWith([]byte(src), nil, m); !errors.Is(err, ErrOverBudget) {
		t.Errorf("err = %v, want ErrOverBudget", err)
	}
	if m.asked != 0 {
		t.Errorf("the account was asked %d more times after refusing", m.asked)
	}
}

// sharedHeaders is n object headers on one line, each commenting out the ones
// after it, so that all of them are the same stream: the keyword, pad spaces,
// one byte of data.
func sharedHeaders(n, pad int) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	for i := n + 2; i > 2; i-- {
		fmt.Fprintf(&b, "%d 0 obj%%", i)
	}
	b.WriteString("\n<</Length 1>>stream" + strings.Repeat(" ", pad))
	b.WriteString("\nx\nendstream endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\ntrailer<</Root 1 0 R>>\n")
	return b.Bytes()
}

// Objects that share one run of white-space after their stream keyword draw it
// from the document's account each time, so the account ends them.
func TestStreamsSharingWhiteSpaceAfterTheKeywordExhaustTheAccount(t *testing.T) {
	const n, pad = 200, 1 << 20
	d, err := OpenWithOptions(sharedHeaders(n, pad), WithDecodeBudget(DecodeBudget{Limit: 1 << 20}))
	if err != nil {
		if !errors.Is(err, ErrOverBudget) {
			t.Fatal(err)
		}
		return
	}
	if err := d.account().spend(0); !errors.Is(err, ErrOverBudget) {
		t.Errorf("%d streams skipped %d bytes each and the account was not exhausted: %v", n, pad, err)
	}
}
