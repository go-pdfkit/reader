package reader

import (
	"bytes"
	"fmt"
)

// An xrefEntry says where object N lives.
type xrefEntry struct {
	kind    byte  // 'n' at a byte offset, 'o' inside an object stream, 'f' free
	offset  int64 // kind 'n'
	gen     int   // kind 'n'
	strmNum int   // kind 'o': the object stream's own number
	strmIdx int   // kind 'o': the index within it
	sec     int   // the section that gave it, counted from the newest
}

// A shadowedEntry is one a section gave after another for the same number.
type shadowedEntry struct {
	num int
	e   xrefEntry
}

// An xrefPlace is a number a cross-reference entry put in an object stream.
type xrefPlace struct{ num, strm int }

// maxXrefSections bounds a /Prev chain, which a file is free to make a cycle.
const maxXrefSections = 1024

// startxrefWindow is how far back from the end the startxref keyword is looked
// for. The specification allows only a short tail; real files sometimes append
// junk, so the window is generous.
const startxrefWindow = 4096

// findStartxref reads the offset the file's last startxref names.
func (d *Document) findStartxref() (int64, error) {
	from := len(d.buf) - startxrefWindow
	if from < 0 {
		from = 0
	}
	i := bytes.LastIndex(d.buf[from:], []byte("startxref"))
	if i < 0 {
		return 0, fmt.Errorf("reader: no startxref in the last %d bytes", startxrefWindow)
	}
	l := newLexer(d.buf, from+i+len("startxref"), d.account())
	t, err := l.next()
	if err != nil {
		return 0, err
	}
	if t.kind != tokInteger || t.i < 0 || t.i >= int64(len(d.buf)) {
		return 0, &SyntaxError{t.pos, "startxref does not name an offset inside the file"}
	}
	return t.i, nil
}

// loadXref follows the chain of cross-reference sections from the last one
// back through /Prev, taking the newest definition of every object and of
// every trailer entry.
func (d *Document) loadXref() error {
	off, err := d.findStartxref()
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	n := 0
	for ; off > 0 && n < maxXrefSections; n++ {
		d.sec = n
		if seen[off] {
			return fmt.Errorf("reader: cross-reference sections form a cycle at offset %d", off)
		}
		seen[off] = true
		tr, err := d.readXrefSection(off)
		if err != nil {
			return err
		}
		d.linkPending = false
		d.mergeTrailer(tr)
		// A hybrid file keeps a second, stream-shaped section for the objects
		// its table deliberately hides from old readers.
		// One already visited is not followed again.
		if x, ok := ToInt(tr.Get("XRefStm")); ok && seen[x] {
			d.xrefShort = true
		}
		if x, ok := ToInt(tr.Get("XRefStm")); ok && x > 0 && !seen[x] {
			seen[x] = true
			if hy, err := d.readXrefSection(x); err == nil {
				d.mergeTrailer(hy)
			} else {
				d.xrefShort = true
			}
		}
		d.noteUnusableOffset(tr, "XRefStm")
		d.noteUnusableOffset(tr, "Prev")
		p, ok := ToInt(tr.Get("Prev"))
		if !ok || p <= 0 {
			break
		}
		off = p
		d.linkPending = true
	}
	d.noteLinks(seen)
	if n == maxXrefSections {
		d.xrefShort = true
	}
	if len(d.xref) == 0 {
		return fmt.Errorf("reader: the cross-reference table is empty")
	}
	return nil
}

// noteLinks notes every offset that a section, the stream an /XRefStm names
// included, gives for another section where no section was read. One that is
// not a number is noted by noteUnusableOffset; one that names a section read is
// followed already.
func (d *Document) noteLinks(seen map[int64]bool) {
	for _, tr := range d.links {
		for _, key := range []Name{"XRefStm", "Prev"} {
			d.noteUnusableOffset(tr, key)
			if x, ok := ToInt(tr.Get(key)); ok && !seen[x] {
				d.xrefShort = true
			}
		}
	}
	d.links = nil
}

// noteUnusableOffset notes a section offset a trailer gives that is not a
// number, so names a section nobody can follow.
func (d *Document) noteUnusableOffset(tr Dict, key Name) {
	v, has := tr[key]
	if _, ok := ToInt(v); has && !ok {
		d.xrefShort = true
	}
}

// mergeTrailer keeps the first value seen for each key, sections being read
// newest first.
func (d *Document) mergeTrailer(tr Dict) {
	d.links = append(d.links, tr)
	if d.trailer == nil {
		d.trailer = Dict{}
	}
	for k, v := range tr {
		if _, ok := d.trailer[k]; !ok {
			d.trailer[k] = v
		}
	}
}

// setEntry records an entry unless a newer section already defined the object.
func (d *Document) setEntry(num int, e xrefEntry) {
	if num < 0 {
		return
	}
	e.sec = d.sec
	old, ok := d.xref[num]
	if !ok {
		if d.recordXref() {
			d.xref[num] = e
		}
		return
	}
	// What loses is of use to [Document.ObjectSources] alone, which reads the
	// sections again for it: a file of many updates costs Open nothing here.
	if !d.noting {
		d.passed = true
		return
	}
	// It is charged like any other entry.
	if old.sec != e.sec {
		// An older section's entry: an ordinary update replaced it.
		if e.kind == 'o' && d.recordXref() {
			if d.listed == nil {
				d.listed = map[xrefPlace]bool{}
			}
			d.listed[xrefPlace{num, e.strmNum}] = true
		}
	} else if old != e && e.kind != 'f' && d.recordXref() {
		d.shadowed = append(d.shadowed, shadowedEntry{num, e})
	}
	// A free entry after one in use, in the same section, disagrees with it too.
	if old.sec == e.sec && old.kind != 'f' && e.kind == 'f' && d.recordXref() {
		d.shadowed = append(d.shadowed, shadowedEntry{num, e})
	}
}

// readXrefSection reads whichever of the two forms is at off and returns its
// trailer dictionary.
func (d *Document) readXrefSection(off int64) (Dict, error) {
	if off < 0 || off >= int64(len(d.buf)) {
		return nil, fmt.Errorf("reader: cross-reference offset %d is outside the file", off)
	}
	l := newLexer(d.buf, int(off), d.account())
	t, err := l.next()
	if err != nil {
		return nil, err
	}
	if t.kind == tokKeyword && string(t.text) == "xref" {
		return d.readXrefTable(&l)
	}
	_, obj, _, err := d.parseIndirect(d.buf[off:], nil)
	if err != nil {
		return nil, err
	}
	s, ok := ToStream(obj)
	if !ok {
		return nil, &SyntaxError{int(off), "neither an xref table nor an xref stream"}
	}
	return d.readXrefStream(s)
}

// readXrefTable reads the classic subsection form, the xref keyword already
// consumed, up to and including its trailer dictionary.
func (d *Document) readXrefTable(l *lexer) (Dict, error) {
	p := &parser{lex: *l}
	defer func() { d.acct.flush() }() //nolint:errcheck // the account keeps its own refusal; the loop's errors carry it
	for {
		save := p.lex.pos
		t, err := p.lex.next()
		if err != nil {
			return nil, err
		}
		if t.kind == tokKeyword && string(t.text) == "trailer" {
			o, err := p.parseObject()
			if err != nil {
				return nil, err
			}
			tr, ok := ToDict(o)
			if !ok {
				return nil, &SyntaxError{save, "the trailer is not a dictionary"}
			}
			return tr, nil
		}
		if t.kind != tokInteger {
			return nil, &SyntaxError{t.pos, "a cross-reference subsection header was expected"}
		}
		start, ok := fitInt(t.i)
		if !ok {
			return nil, &SyntaxError{t.pos, "a cross-reference subsection starts past what an int holds"}
		}
		count, err := p.expectUint("a subsection entry count")
		if err != nil {
			return nil, err
		}
		d.noteSubsection(start, count)
		for i := 0; i < count; i++ {
			if err := d.readXrefTableEntry(p, start+i); err != nil {
				return nil, err
			}
		}
	}
}

// readXrefTableEntry reads one "offset generation n|f" line.
func (d *Document) readXrefTableEntry(p *parser, num int) error {
	t1, err := p.lex.next()
	if err != nil {
		return err
	}
	if t1.kind != tokInteger {
		return &SyntaxError{t1.pos, "a cross-reference entry offset was expected"}
	}
	t2, err := p.lex.next()
	if err != nil {
		return err
	}
	if t2.kind != tokInteger {
		return &SyntaxError{t2.pos, "a cross-reference entry generation was expected"}
	}
	t3, err := p.lex.next()
	if err != nil {
		return err
	}
	if t3.kind != tokKeyword || len(t3.text) != 1 || (t3.text[0] != 'n' && t3.text[0] != 'f') {
		return &SyntaxError{t3.pos, "a cross-reference entry must end in n or f"}
	}
	if gen, ok := fitInt(t2.i); t3.text[0] == 'n' && ok {
		d.setEntry(num, xrefEntry{kind: 'n', offset: t1.i, gen: gen})
		return nil
	} else if t3.text[0] == 'n' {
		d.xrefShort = true
	}
	d.setEntry(num, xrefEntry{kind: 'f'})
	return nil
}

// readXrefStream reads the /Type /XRef stream form. Its own data is never
// encrypted, so it is decoded without the document's decryptor.
func (d *Document) readXrefStream(s *Stream) (Dict, error) {
	dec := d.decodeRaw(s, nil)
	if dec.Recovered {
		return nil, dec.Cause
	}
	data, img := dec.Data, dec.Image
	if img != "" {
		return nil, fmt.Errorf("reader: the cross-reference stream is filtered as an image")
	}
	widths, err := xrefWidths(s.Dict)
	if err != nil {
		return nil, err
	}
	index, err := xrefIndex(s.Dict)
	if err != nil {
		return nil, err
	}
	row := widths[0] + widths[1] + widths[2]
	if row == 0 {
		return nil, fmt.Errorf("reader: the cross-reference stream's /W entries are all zero")
	}
	d.noteDeclared(index, len(data)/row)
	d.noteWidths(s.Dict)
	pos := 0
	for i := 0; i+1 < len(index); i += 2 {
		for k := 0; k < index[i+1]; k++ {
			if pos+row > len(data) {
				// A section that claims more rows than it carries still
				// contributes the rows it does carry.
				return s.Dict, nil
			}
			f1 := xrefField(data[pos:], widths[0], 1)
			f2 := xrefField(data[pos+widths[0]:], widths[1], 0)
			f3 := xrefField(data[pos+widths[0]+widths[1]:], widths[2], 0)
			pos += row
			d.storeXrefStreamEntry(index[i]+k, f1, f2, f3)
		}
	}
	return s.Dict, nil
}

// noteDeclared notes what a cross-reference stream's /Index declares that will
// not become entries: more rows than the carried ones it has, or numbers
// nothing can be kept for.
func (d *Document) noteDeclared(index []int, carried int) {
	for i := 0; i+1 < len(index); i += 2 {
		d.noteSubsection(index[i], index[i+1])
		if index[i+1] > carried {
			d.xrefShort = true
		}
		carried -= index[i+1]
	}
	// Rows past the ones /Index declares are not read.
	if carried > 0 {
		d.xrefShort = true
	}
}

// noteWidths notes a /W that has, after the three widths that are read, one
// that is not zero.
func (d *Document) noteWidths(dict Dict) {
	w, _ := ToArray(dict.Get("W"))
	for i := 3; i < len(w); i++ {
		if w[i] != Object(Integer(0)) {
			d.xrefShort = true
		}
	}
}

// noteSubsection notes a subsection that numbers objects below zero, or past
// what an int holds: [Document.setEntry] keeps no entry for those.
func (d *Document) noteSubsection(first, count int) {
	if count > 0 && min(first, first+count-1) < 0 {
		d.xrefShort = true
	}
}

// storeXrefStreamEntry turns one decoded row into an entry.
func (d *Document) storeXrefStreamEntry(num int, f1, f2, f3 int64) {
	// A field wider than an int on this platform names nothing it could hold:
	// the entry is free, not a wrapped number.
	gen, genOK := fitInt(f3)
	strm, strmOK := fitInt(f2)
	switch {
	case f1 == 1 && genOK:
		d.setEntry(num, xrefEntry{kind: 'n', offset: f2, gen: gen})
	case f1 == 2 && genOK && strmOK:
		d.setEntry(num, xrefEntry{kind: 'o', strmNum: strm, strmIdx: gen})
	case f1 == 1 || f1 == 2:
		d.xrefShort = true
		d.setEntry(num, xrefEntry{kind: 'f'})
	default:
		d.setEntry(num, xrefEntry{kind: 'f'})
	}
}

// xrefWidths reads /W, which says how many bytes each of the three fields
// occupies.
func xrefWidths(d Dict) ([3]int, error) {
	var w [3]int
	arr, ok := ToArray(d.Get("W"))
	if !ok || len(arr) < 3 {
		return w, fmt.Errorf("reader: the cross-reference stream has no usable /W")
	}
	for i := 0; i < 3; i++ {
		n, ok := ToInt(arr[i])
		if !ok || n < 0 || n > 8 {
			return w, fmt.Errorf("reader: /W[%d] is not a byte width", i)
		}
		w[i] = int(n)
	}
	return w, nil
}

// xrefIndex reads /Index, defaulting to the whole range /Size describes.
func xrefIndex(d Dict) ([]int, error) {
	arr, ok := ToArray(d.Get("Index"))
	if !ok {
		size, ok := ToInt(d.Get("Size"))
		if !ok || size < 0 {
			return nil, fmt.Errorf("reader: the cross-reference stream has neither /Index nor /Size")
		}
		n, ok := fitInt(size)
		if !ok {
			return nil, fmt.Errorf("reader: /Size is past what an int holds")
		}
		return []int{0, n}, nil
	}
	out := make([]int, 0, len(arr))
	for _, e := range arr {
		n, ok := ToInt(e)
		if !ok || n < 0 {
			return nil, fmt.Errorf("reader: /Index holds a value that is not a count")
		}
		v, ok := fitInt(n)
		if !ok {
			return nil, fmt.Errorf("reader: /Index holds a value past what an int holds")
		}
		out = append(out, v)
	}
	return out, nil
}

// fitInt converts n to an int, or says that it does not fit: on a 32-bit
// platform int(n) of a larger value wraps, and a wrapped number is another
// object's number. intCeiling is a variable so a 64-bit test can lower it.
func fitInt(n int64) (int, bool) {
	if n > intCeiling || n < -intCeiling-1 {
		return 0, false
	}
	return int(n), true
}

// xrefField reads one big-endian field of the given width, or its default when
// the width is zero.
func xrefField(b []byte, width int, def int64) int64 {
	if width == 0 {
		return def
	}
	v := int64(0)
	for i := 0; i < width; i++ {
		v = v<<8 | int64(b[i])
	}
	return v
}
