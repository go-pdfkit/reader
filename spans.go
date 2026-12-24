package reader

// inside records which offsets of a file lie strictly inside the text of a
// plain object that has been read: one bit for each byte of the file.
//
// It was a sorted list of spans, rebuilt on every record. A file whose objects
// are written from the highest number to the lowest is read backwards, each
// record then copying everything read before it: 191 GiB allocated for a file
// of 3.3 MiB. A bit costs nothing that the read itself does not already cost,
// in whatever order the reads come.
type inside []uint64

// add records the bytes strictly inside [start, end).
func (s inside) add(start, end int) {
	for off := start + 1; off < end; {
		bit := off % 64
		n := min(64-bit, end-off)
		s[off/64] |= ^uint64(0) >> (64 - n) << bit
		off += n
	}
}

// has reports whether off was recorded.
func (s inside) has(off int) bool {
	return off/64 < len(s) && s[off/64]&(1<<(off%64)) != 0
}

// noteRead records that [start, end) of the file was read as one plain object.
func (d *Document) noteRead(start, end int) {
	if d.spans == nil {
		d.spans = make(inside, len(d.buf)/64+1)
	}
	d.spans.add(start, end)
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
