package reader

import (
	"bytes"
	"errors"
	"fmt"
)

// tellUndefined gives [ErrNoDefinition] to the reports on entries whose object
// is defined nowhere in the file. It looks through the file only when there is
// such a report to look for, and on an account of its own: where that does not
// see everything, the reports are left as they were.
func (d *Document) tellUndefined(out *sourceList) {
	var defined map[int]bool
	for i, s := range out.all {
		if !errors.Is(s.Err, ErrUnreadable) || errors.Is(s.Err, ErrNotUsed) {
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

// definedNumbers lists the numbers that an "N G obj" header in the file or the
// index of an object stream in the file names, replaced and unused ones
// included. sure is false when a definition may have gone unseen: an obj that
// cannot be read back to its numbers, a header on a line that has a comment
// sign, or what may be an object stream and cannot be read.
func (d *Document) definedNumbers() (defined map[int]bool, sure bool) {
	b, obj := d.buf, []byte("obj")
	defined = map[int]bool{}
	read, seen, percent, eol := 0, 0, -1, -1
	for i := 0; ; {
		j := bytes.Index(b[i:], obj)
		if j < 0 {
			return defined, true
		}
		at := i + j
		i = at + 3
		if (i < len(b) && isRegular(b[i])) || bytes.HasSuffix(b[:at], []byte("end")) {
			continue
		}
		h, ok := headerBefore(b, at)
		if ok {
			defined[h.num] = true
		}
		// Inside an object already read, it is that object's text.
		if at < read {
			continue
		}
		if !ok {
			return nil, false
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
		read = h.offset + n
		if d.decrypt != nil {
			value = d.decrypt.decryptObject(ref.Num, ref.Gen, value)
		}
		if s, ok := ToStream(value); ok && !d.addIndexed(s, defined) {
			return nil, false
		}
	}
}

// addIndexed adds the numbers the index of s names, if s is or may be an object
// stream. It is false when such a stream cannot be read.
func (d *Document) addIndexed(s *Stream, defined map[int]bool) bool {
	// A reference that cannot be followed leaves what is not a name, and no
	// offset.
	typ, _ := d.Resolve(s.Dict.Get("Type"))
	name, named := typ.(Name)
	if named && name != "ObjStm" {
		return true
	}
	if !named && (s.Dict.Get("N") == Object(Null{}) || s.Dict.Get("First") == Object(Null{})) {
		return true
	}
	o, _ := d.Resolve(s.Dict.Get("First"))
	first, ok := ToInt(o)
	if !ok {
		return false
	}
	dec := d.decodeRaw(s, d.Get)
	if dec.Recovered || dec.Image != "" || first < 0 || first > int64(len(dec.Data)) {
		return false
	}
	l := newLexer(dec.Data[:first], 0, d.account())
	for i := 0; ; i++ {
		t, err := l.next()
		if err != nil {
			return false
		}
		if t.kind == tokEOF {
			return i%2 == 0
		}
		if t.kind != tokInteger {
			return false
		}
		if i%2 == 0 {
			defined[int(t.i)] = true
		}
	}
}
