package reader

import (
	"errors"
	"fmt"
	"slices"
)

// An ObjectSource is the bytes one object of a document was written with.
type ObjectSource struct {
	// Ref names the object. An object held in an object stream has
	// generation 0 (ISO 32000-1 7.5.7).
	Ref Ref
	// Bytes is the source text the object is parsed from. It is a view of the
	// buffer given to [Open], or of a decoded object stream: it must not be
	// modified.
	Bytes []byte
	// InObjectStream says that Bytes is part of a decoded object stream rather
	// than of the file.
	InObjectStream bool
}

// ObjectSources returns, in ascending object number, the source bytes of every
// object the document resolves: those its live cross-reference entries name,
// after any incremental update or rebuild. It is for a caller that needs how a
// value is written, which [Document.Get] does not keep. An object the document
// resolves to null because its entry cannot be read has no bytes and is left
// out.
//
// For an object written in the file, Bytes starts at the offset its entry
// names, with the "N G obj" header, and ends just after the first endobj or
// stream keyword that follows the value: stream data is never included. A
// damaged object with neither ends before the next obj keyword, or where the
// text can no longer be read. For an object held in an object stream, Bytes
// starts at the offset the stream's index gives and ends where the next object
// read from that stream starts, or with the stream.
//
// In an encrypted file the strings in the bytes of an object written in the
// file are still encrypted; those in an object stream are plain, the stream
// having been decrypted as a whole.
//
// Every object is read first, as [Document.Get] does, so the document may be
// rebuilt by this call. The bytes are then located with the offsets and the
// object-stream index the document itself parses with, under a second account
// of the same size as the document's own, so the [DecodeBudget]'s Charge hook
// hears of about as much again. A refusal, or an object stream that cannot be
// decoded, is an error and nothing is returned. The lengths of the Bytes are
// bounded in total by those accounts, even in a file whose objects overlap.
func (d *Document) ObjectSources() ([]ObjectSource, error) {
	if err := d.readEveryObject(); err != nil {
		return nil, err
	}

	// The second reading has its own account and structure count, and its own
	// object streams, so that it costs the document nothing it had left and
	// leaves what was parsed as it was.
	acct, structural, memos := d.account(), d.structural, d.objStms
	defer func() {
		d.acct, d.structural, d.objStms, d.rec = acct, structural, memos, nil
	}()
	//budgetgate:ok the second reading's account, one per call, the same ceiling as the document's own
	d.acct, d.structural, d.objStms = newParseMeter(d.allowance(d.budget), d.budget.Charge), 0, map[int]map[int]Object{}

	var out []ObjectSource
	held := map[int][]int{} // object stream number to the objects it holds
	for _, num := range d.objectNumbers() {
		e := d.xref[num]
		switch e.kind {
		case 'o':
			held[e.strmNum] = append(held[e.strmNum], num)
		case 'n':
			src, ok, err := d.fileSource(num, e.offset)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, src)
			}
		}
	}
	streams := make([]int, 0, len(held))
	for num := range held {
		streams = append(streams, num)
	}
	slices.Sort(streams)
	for _, num := range streams {
		srcs, err := d.streamSources(num, held[num])
		if err != nil {
			return nil, err
		}
		out = append(out, srcs...)
	}
	if err := d.acct.flush(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b ObjectSource) int { return a.Ref.Num - b.Ref.Num })
	return out, nil
}

// objectNumbers lists the numbers the cross-reference information has an entry
// for, in order.
func (d *Document) objectNumbers() []int {
	nums := make([]int, 0, len(d.xref))
	for num := range d.xref {
		nums = append(nums, num)
	}
	slices.Sort(nums)
	return nums
}

// readEveryObject loads every object, so that the tables are what they will
// stay (a wrong offset rebuilds them, once) and every refusal has been met.
func (d *Document) readEveryObject() error {
	for {
		repaired := d.repaired
		for _, num := range d.objectNumbers() {
			if _, err := d.Get(Ref{Num: num}); err != nil {
				return err
			}
		}
		if d.repaired == repaired {
			break
		}
	}
	// A refusal met earlier, by any caller, is remembered by the account and
	// the structure count; what it cut short reads as missing from then on, so
	// it is asked here rather than inferred from the objects.
	if err := d.account().refused; err != nil {
		return err
	}
	if d.structural > d.deliveryCeiling() {
		return d.structureRefusal()
	}
	return nil
}

// fileSource finds the bytes of object num, written in the file at off. ok is
// false when the document does not read an object there.
func (d *Document) fileSource(num int, off int64) (ObjectSource, bool, error) {
	if off < 0 || off >= int64(len(d.buf)) {
		return ObjectSource{}, false, nil
	}
	_, null := d.cache[num].(Null)
	// A header inside an object already read is that object's text: the
	// document did not parse it, and parsing it here would read the same bytes
	// once per header.
	if null && d.repaired && d.insideRead(int(off)) {
		return ObjectSource{}, false, nil
	}
	b := d.buf[off:]
	p := &parser{lex: newLexer(b, 0, d.acct)}
	got, errNum := p.expectUint("object number")
	gen, errGen := p.expectUint("generation number")
	errKw := p.expectKeyword("obj")
	var value Object = Null{}
	var errValue error
	end := 0
	if errNum == nil && errGen == nil && errKw == nil {
		if p.accept("endobj") {
			end = p.lex.pos
		} else if value, errValue = p.parseObject(); errValue == nil {
			end = objectEnd(&p.lex)
		}
	}
	if err := d.acct.refused; err != nil {
		return ObjectSource{}, false, err
	}
	// end stays zero when no object could be read. An object the document holds
	// as null while the text holds something else is one it could not read: a
	// stream with no end, say, or a header inside another object.
	if end == 0 || got != num || (null && value != Object(Null{})) {
		return ObjectSource{}, false, nil
	}
	return ObjectSource{Ref: Ref{Num: num, Gen: gen}, Bytes: b[:end:end]}, true, nil
}

// objectEnd reads on from the end of an object's value to where its text ends:
// after endobj or stream, before the next obj, or where nothing more can be
// read.
func objectEnd(l *lexer) int {
	for {
		t, err := l.next()
		if err != nil || t.kind == tokEOF {
			return l.pos
		}
		if t.kind != tokKeyword {
			continue
		}
		switch string(t.text) {
		case "endobj", "stream":
			return l.pos
		case "obj":
			return t.pos
		}
	}
}

// An objStmRecord is what [Document.objectStream] notes about one stream for
// [Document.ObjectSources].
type objStmRecord struct {
	dec    Decoded
	starts []int       // the offsets parsed, ascending
	at     map[int]int // object number to the offset it was read at
}

// streamSources finds the bytes of the objects nums, all held in the object
// stream strm, by reading that stream as the document does.
func (d *Document) streamSources(strm int, nums []int) ([]ObjectSource, error) {
	rec := &objStmRecord{at: map[int]int{}}
	d.rec = rec
	if _, err := d.objectStream(strm); err != nil {
		return nil, err
	}
	dec := rec.dec
	if dec.Image != "" || (dec.Recovered && (len(dec.Data) == 0 || errors.Is(dec.Cause, ErrOverBudget))) {
		cause := dec.Cause
		if cause == nil {
			cause = fmt.Errorf("it is filtered as an image (%s)", dec.Image)
		}
		return nil, fmt.Errorf("reader: object stream %d cannot be decoded: %w", strm, cause)
	}
	var out []ObjectSource
	for _, num := range nums {
		off, ok := rec.at[num]
		if !ok {
			continue
		}
		end := len(dec.Data)
		if i, _ := slices.BinarySearch(rec.starts, off+1); i < len(rec.starts) {
			end = rec.starts[i]
		}
		out = append(out, ObjectSource{Ref: Ref{Num: num}, Bytes: dec.Data[off:end:end], InObjectStream: true})
	}
	return out, nil
}
