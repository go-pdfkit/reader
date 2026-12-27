package reader

import (
	"bytes"
	"errors"
	"fmt"
)

// tellUndefined gives [ErrNoDefinition] to the reports on entries that point
// at no byte of the file and whose object nothing in it could define. It looks
// through the file only when there is such a report to look for, and on an
// account of its own: any doubt leaves the reports as they were.
func (d *Document) tellUndefined(out *sourceList) {
	// The entries whose place is offset 0 or outside the file. An entry that
	// points at bytes is never one, whatever they look like, and neither is one
	// that puts its object in an object stream.
	nowhere := map[int]bool{}
	for _, r := range out.at {
		if r.off == 0 || r.off >= int64(len(d.buf)) {
			nowhere[r.i] = true
		}
	}
	var defined map[int]bool
	for i, s := range out.all {
		if !errors.Is(s.Err, ErrUnreadable) || errors.Is(s.Err, ErrNotUsed) {
			continue
		}
		if !nowhere[i] {
			continue
		}
		if defined == nil {
			acct, structural := d.acct, d.structural
			//budgetgate:ok one look through the file per call, the same ceiling as the document's own
			d.acct, d.structural = newParseMeter(d.allowance(d.budget), d.budget.Charge), 0
			var sure bool
			defined, sure = d.definedNumbers()
			d.acct, d.structural = acct, structural
			if !sure {
				return
			}
		}
		if !defined[s.Ref.Num] {
			out.all[i].Err = fmt.Errorf("%w; %v", ErrNoDefinition, s.Err)
		}
	}
}

// maxObjectNumber is the largest number an object may have (ISO 32000-1 Annex
// C). Readers disagree about what a larger one means.
const maxObjectNumber = 8388607

// definedNumbers lists the numbers that an "N G obj" header in the file or the
// index of a possible object stream in the file names, replaced and unused ones
// included. sure is false at any doubt that a definition may have gone unseen:
// an obj that is not the end of a plain header, or of endobj; a header with a
// comment sign before it on its line; obj spelt with escapes; an object that
// cannot be read and may hold a stream; a stream whose extent was guessed; or
// what may be an object stream and is not read and indexed in full.
func (d *Document) definedNumbers() (defined map[int]bool, sure bool) {
	b, obj := d.buf, []byte("obj")
	if escapedObj(b) {
		return nil, false
	}
	defined = map[int]bool{}
	read, seen, percent, eol, stream := 0, 0, -1, -1, -1
	for i := 0; ; {
		// Looked at here so that every way round the loop passes it.
		if d.acct.guessed {
			return nil, false
		}
		j := bytes.Index(b[i:], obj)
		if j < 0 {
			return defined, true
		}
		at := i + j
		i = at + 3
		if bytes.HasSuffix(b[:at], []byte("end")) {
			continue
		}
		h, ok := headerBefore(b, at)
		if !ok {
			return nil, false
		}
		if i < len(b) && isRegular(b[i]) {
			return nil, false
		}
		if !plainHeader(b, h) {
			return nil, false
		}
		defined[h.num] = true
		// The first stream keyword at or after this header.
		if stream < h.offset {
			stream = len(b)
			if k := bytes.Index(b[h.offset:], []byte("stream")); k >= 0 {
				stream = h.offset + k
			}
		}
		// Inside an object already read, it is that object's text, unless a
		// stream may start there: a wrong extent can hide a whole object stream.
		if at < read && stream >= read {
			continue
		}
		for ; seen < h.offset; seen++ {
			switch b[seen] {
			case '%':
				percent = seen
			case '\r', '\n':
				eol = seen
			}
		}
		if percent > eol {
			return nil, false
		}
		ref, value, n, err := d.parseIndirect(b[h.offset:], d.Get)
		if err != nil {
			end := len(b)
			if k := bytes.Index(b[i:], obj); k >= 0 {
				end = i + k
			}
			if errors.Is(err, ErrOverBudget) || bytes.Contains(b[h.offset:end], []byte("stream")) {
				return nil, false
			}
			continue
		}
		read = max(read, h.offset+n)
		if d.decrypt != nil {
			value = d.decrypt.decryptObject(ref.Num, ref.Gen, value)
		}
		if s, ok := ToStream(value); ok && !d.addIndexed(s, defined) {
			return nil, false
		}
	}
}

// plainHeader reports a header every reader takes the same way: a number some
// object can have, not stuck to a sign, a slash or a word before it.
func plainHeader(b []byte, h objectHeader) bool {
	if h.num < 0 || h.num > maxObjectNumber {
		return false
	}
	if h.offset == 0 {
		return true
	}
	c := b[h.offset-1]
	return isSpace(c) || c == '>' || c == ']' || c == ')'
}

// escapedObj reports the word obj with one of its letters written as #xx, which
// some readers take for the keyword.
func escapedObj(b []byte) bool {
	for i := 0; ; i++ {
		k := bytes.IndexByte(b[i:], '#')
		if k < 0 {
			return false
		}
		i += k
		// The word holds this sign as its first, second or third letter, each
		// letter before it taking one byte or three.
		for from := max(0, i-6); from <= i; from++ {
			if spellsObj(b[from:]) {
				return true
			}
		}
	}
}

// spellsObj reports that b starts with obj with at least one letter escaped. A
// plain obj is left to the scan for that word.
func spellsObj(b []byte) bool {
	escaped := false
	for _, want := range []byte("obj") {
		if len(b) >= 3 && b[0] == '#' && hexVal(b[1]) >= 0 && hexVal(b[2]) >= 0 {
			if byte(hexVal(b[1])<<4|hexVal(b[2])) != want {
				return false
			}
			b, escaped = b[3:], true
			continue
		}
		if len(b) == 0 || b[0] != want {
			return false
		}
		b = b[1:]
	}
	return escaped
}

// addIndexed adds the numbers the index of s names, if s may be an object
// stream: it says it is one, its type is unknown, or it has an /N or a /First.
// It is false when such a stream is not read and indexed in full, or its index
// is not plainly formed.
func (d *Document) addIndexed(s *Stream, defined map[int]bool) bool {
	possible := s.Dict.Get("N") != Object(Null{}) || s.Dict.Get("First") != Object(Null{})
	// A reference that cannot be followed leaves what is not a name, and no
	// offset.
	typ, _ := d.Resolve(s.Dict.Get("Type"))
	name, named := typ.(Name)
	// Only a stream with neither /N nor /First can be set aside.
	if !possible {
		if named && name != "ObjStm" {
			return true
		}
		if !named && (s.Dict.Get("N") == Object(Null{}) || s.Dict.Get("First") == Object(Null{})) {
			return true
		}
	}
	o, _ := d.Resolve(s.Dict.Get("First"))
	first, ok := ToInt(o)
	if !ok {
		return false
	}
	o, _ = d.Resolve(s.Dict.Get("N"))
	count, ok := ToInt(o)
	if !ok {
		return false
	}
	dec := d.decodeRaw(s, d.Get)
	if dec.Recovered || dec.Image != "" || first < 0 || first > int64(len(dec.Data)) {
		return false
	}
	for _, c := range dec.Data[:first] {
		if !isSpace(c) && (c < '0' || c > '9') {
			return false
		}
	}
	l := newLexer(dec.Data[:first], 0, d.account())
	for i := 0; ; i++ {
		t, err := l.next()
		if err != nil {
			return false
		}
		if t.kind == tokEOF && int64(i/2) != int64(count) {
			return false
		}
		if t.kind == tokEOF {
			return i%2 == 0
		}
		if t.kind != tokInteger {
			return false
		}
		if i%2 == 0 {
			if t.i > maxObjectNumber {
				return false
			}
			defined[int(t.i)] = true
		}
	}
}
