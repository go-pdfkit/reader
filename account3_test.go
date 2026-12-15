package reader

import (
	"errors"
	"strings"
	"testing"
)

// The property every charge site shares: when the account has refused, the
// caller was told. Walking the account's size up one byte at a time puts the
// refusal at every charge site in turn, so a site that swallows its error (and
// goes on building) is a red test here, whichever site it is.

func TestAParseOnAnAccountThatRefusedReturnsAnError(t *testing.T) {
	sources := []string{
		"[1 2 3 [4 5] 6]",
		"<</A 1/B[1 2]/C<</D(x)>>/E/F>>",
		"1 0 obj<</Length 3>>stream\nabc\nendstream endobj",
		"1 0 obj<</Length 99>>stream\nabcabcabcabc\nendstream endobj",
		"1 0 obj<</Length 99>>stream\nabcabcabcabc",
		"1 0 obj[true false null /N (s) <48>]endobj",
	}
	for _, src := range sources {
		refusedAt := 0
		for limit := int64(0); limit < int64(8*len(src))+64; limit++ {
			m := newParseMeter(limit, nil)
			_, _, _, err := parseIndirectWith([]byte(src), nil, m)
			if m.refused == nil {
				continue
			}
			refusedAt++
			if !errors.Is(err, ErrOverBudget) {
				t.Errorf("%q on a %d-byte account: the account refused and the parse returned %v", src, limit, err)
			}
		}
		if refusedAt == 0 {
			t.Errorf("%q never refused", src)
		}
	}
}

func TestAReferenceLookaheadOnARefusedAccountReturnsAnError(t *testing.T) {
	for _, src := range []string{"12 34 R", "12 34 56 78", "12"} {
		for limit := int64(0); limit < 40; limit++ {
			m := newParseMeter(limit, nil)
			_, _, err := parseObjectWith([]byte(src), m)
			if m.refused != nil && !errors.Is(err, ErrOverBudget) {
				t.Errorf("%q on a %d-byte account refused and returned %v", src, limit, err)
			}
		}
	}
}

func TestAnObjectStreamOnAnAccountThatRefusedReturnsAnError(t *testing.T) {
	file := pbSharedOffsets(t, 3, 6)
	d, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	refusedAt := 0
	for limit := int64(0); limit < 4000; limit++ {
		d.cache, d.objStms = map[int]Object{}, map[int]map[int]Object{}
		d.acct = newParseMeter(limit, nil)
		objs, err := d.objectStream(3)
		if d.acct.refused == nil {
			continue
		}
		refusedAt++
		if !errors.Is(err, ErrOverBudget) {
			t.Fatalf("a %d-byte account refused and objectStream returned %v", limit, err)
		}
		if len(objs) != 0 {
			t.Errorf("a refused stream left %d objects behind", len(objs))
		}
	}
	if refusedAt == 0 {
		t.Error("the account never refused")
	}
}

func TestAnObjectOverTheAccountDoesNotTriggerARebuild(t *testing.T) {
	refusedAt := 0
	for limit := int64(0); limit < 2*int64(len(acctPlainFile)); limit++ {
		d, err := Open([]byte(acctPlainFile))
		if err != nil {
			t.Fatal(err)
		}
		d.cache = map[int]Object{}
		d.repaired = false // the file has no table: Open rebuilt it once already
		d.acct = newParseMeter(limit, nil)
		_, err = d.Get(Ref{Num: 1})
		if !errors.Is(err, ErrOverBudget) {
			continue
		}
		refusedAt++
		if d.repaired {
			t.Fatalf("a %d-byte account refused and the document rebuilt its tables anyway", limit)
		}
	}
	if refusedAt == 0 {
		t.Error("the account never refused")
	}
}

func TestADictionaryKeyOverTheAccountIsRefusedBeforeItsValue(t *testing.T) {
	src := "<</Key " + strings.Repeat("1 ", 50) + ">>"
	m := newParseMeter(costDictBase+costDictEntry+3, nil) // the dictionary and the key, nothing more
	if _, _, err := parseObjectWith([]byte(src), m); !errors.Is(err, ErrOverBudget) {
		t.Errorf("parse = %v", err)
	}
}
