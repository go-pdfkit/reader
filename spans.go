package reader

// inside records which offsets of a file lie strictly inside the text of a
// plain object that has been read, one bit for each byte of the file.
//
// Recording a read costs the bytes of it that no earlier read covered, plus a
// little, whatever order the reads come in and however they lie on one another:
// a word that has filled up is jumped over, never written again. That matters
// in both directions. Reads that go backwards through the file once copied a
// list of everything read before them; reads nested in one another, each
// reaching the same far end by a /Length that costs nothing to follow, would
// write the whole of the inner ones again for each outer one.
type inside []insideWord

type insideWord struct {
	bits uint64
	// next is 0 while the word has a clear bit. Once it is full, it names a
	// later word: every word from this one up to that one is full.
	next int
}

// open returns the first word at or after w that is not full, len(s) when there
// is none, and how many jumps it took to get there.
func (s inside) open(w int) (int, int) {
	jumps := 0
	for w < len(s) && s[w].next != 0 {
		// Point past the next word while going by, so chains stay short.
		if n := s[w].next; n < len(s) && s[n].next != 0 {
			s[w].next = s[n].next
		}
		w = s[w].next
		jumps++
	}
	return w, jumps
}

// add records the bytes strictly inside [start, end), end being no further
// than the file, and returns the number of words it visited.
func (s inside) add(start, end int) (visited int) {
	for off := start + 1; off < end; {
		w, jumps := s.open(off / 64)
		visited += jumps + 1
		if off = max(off, w*64); off >= end {
			break
		}
		bit := off % 64
		n := min(64-bit, end-off)
		s[w].bits |= ^uint64(0) >> (64 - n) << bit
		if s[w].bits == ^uint64(0) {
			s[w].next = w + 1
		}
		off += n
	}
	return visited
}

// has reports whether off was recorded.
func (s inside) has(off int) bool {
	return off/64 < len(s) && s[off/64].bits&(1<<(off%64)) != 0
}

// noteRead records that [start, end) of the file was read as one plain object.
func (d *Document) noteRead(start, end int) {
	if d.spans == nil {
		d.spans = make(inside, len(d.buf)/64+1)
	}
	d.spanWork += d.spans.add(start, end)
}

// insideRead reports whether off lies strictly inside the text of a plain
// object this document has already read. ⛔ The rebuild registers every
// "N G obj" in the file, including those a string or a stream carries as data,
// and each of them parses to the end of the text that holds it: K of them
// nested in one another is K reads of up to the whole file, each retained.
// Objects of a file do not overlap, so a header inside one is not a second
// object. This is the cheap half: it catches the nesting that is read outside
// in. The account every read draws on is the half that holds whatever order the
// reads come in.
func (d *Document) insideRead(off int) bool { return d.spans.has(off) }
