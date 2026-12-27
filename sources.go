package reader

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// An ObjectSource is the bytes one definition of an object was written with, or
// the report of something that was not seen.
type ObjectSource struct {
	// Ref names the object. An object held in an object stream has
	// generation 0 (ISO 32000-1 7.5.7).
	Ref Ref
	// Bytes is the source text. It is a view of the buffer given to [Open], or
	// of a decoded object stream: it must not be modified. It may be nil when
	// Err is not.
	Bytes []byte
	// InObjectStream says that Bytes is part of a decoded object stream rather
	// than of the file.
	InObjectStream bool
	// Err is nil for the definition the document reads, read as far as it goes.
	// Anything else says what was not seen or not used, and wraps one or more of
	// [ErrUnreadable], [ErrNotUsed], [ErrObjectStream] and [ErrCrossReference].
	Err error
}

// The reasons an [ObjectSource] is reported for.
var (
	// ErrUnreadable: the text of this definition cannot be read, in whole or
	// after its value. The document reads null where it cannot read the value.
	ErrUnreadable = errors.New("reader: the object cannot be read")
	// ErrNotUsed: another definition of this number, or none, is the one the
	// document reads.
	ErrNotUsed = errors.New("reader: not the definition the document reads")
	// ErrObjectStream: the object stream Ref names cannot be decoded or indexed
	// in full, so it may hold objects nobody has seen.
	ErrObjectStream = errors.New("reader: the object stream cannot be read in full")
	// ErrCrossReference: part of the cross-reference information cannot be read,
	// so it may name objects nobody has seen. Ref is zero.
	ErrCrossReference = errors.New("reader: the cross-reference information cannot be read in full")
)

// ObjectSources returns the source bytes of the objects of a document, for a
// caller that needs how a value is written, which [Document.Get] does not keep.
// Where the error is nil and every Err is nil, nothing listed below was left
// out.
//
// The result is in ascending object number. A number may appear several times,
// at most once with a nil Err, which then comes first: that one is what the
// document reads, after any incremental update or rebuild.
//
// Reported, with an Err:
//
//   - a cross-reference entry in use whose object cannot be read, in whole or
//     after its value ([ErrUnreadable]);
//   - every definition of a number that an object stream lists more than once,
//     other than the one read ([ErrNotUsed]);
//   - an object an object stream holds that no cross-reference section puts
//     there ([ErrNotUsed]);
//   - a second, different entry for a number within one cross-reference section
//     ([ErrNotUsed]);
//   - where the document was rebuilt, every "N G obj" header in the file that is
//     not the one read and is not inside an object that was read
//     ([ErrNotUsed]), and every entry of the discarded table whose number the
//     rebuild did not find ([ErrUnreadable]);
//   - an object stream that is not a stream or that cannot be decoded or indexed
//     in full ([ErrObjectStream]), and cross-reference information that cannot
//     be read in full ([ErrCrossReference]).
//
// An entry in use at offset 0, which some writers leave for an object they did
// not write, is reported like any other; the text of its Err gives the offset,
// "offset 0".
//
// Not covered, and not reported: the definitions an incremental update replaced,
// which are legitimate and not returned; freed objects; in a file that was not
// rebuilt, objects no cross-reference entry names; text between objects, after
// endobj; stream data, and anything after a stream keyword; the bytes of an
// object stream that no pair of its index leads to.
//
// For an object written in the file and read, Bytes starts at the offset its
// entry names, with the "N G obj" header, and ends just after the first endobj
// or stream keyword that follows the value: stream data is never included. An
// object with neither ends before the next object header, or with the file. For
// one reported, Bytes is not parsed: it runs from its offset to the next offset
// of another reported one, or to the end of the file; of several reported at one
// offset, one has the bytes. For an object held in an object stream, Bytes
// starts at the offset the stream's index gives and ends where the next object
// read from that stream starts, or with the stream; it is nil where nothing was
// parsed at that offset.
//
// In an encrypted file the strings in the bytes of an object written in the
// file are still encrypted; those in an object stream are plain, the stream
// having been decrypted as a whole.
//
// Every object is read first, as [Document.Get] does, so the document may be
// rebuilt by this call. The bytes are then located with the offsets and the
// object-stream index the document itself parses with, under a second account
// of the same size as the document's own, so the [DecodeBudget]'s Charge hook
// hears of somewhat more again. A refusal, or an object stream of which nothing
// can be decoded, is an error and nothing is returned. The lengths of the Bytes
// are bounded in total by those accounts and the size of the file, even in a
// file whose objects overlap.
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

	var out sourceList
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
				out.add(src)
			} else {
				out.addAt(unreadableAt(num, e), e.offset)
			}
			// Every object stream is looked into, whether or not an entry
			// points into it.
			if s, ok := ToStream(d.cache[num]); ok && s.Dict.Get("Type") == Object(Name("ObjStm")) {
				held[num] = held[num]
			}
		}
	}
	// So is a stream that only a passed-over entry names.
	for _, s := range d.shadowed {
		if s.e.kind == 'o' {
			held[s.e.strmNum] = append(held[s.e.strmNum], s.num)
		}
	}
	for _, num := range slices.Sorted(maps.Keys(held)) {
		slices.Sort(held[num])
		srcs, err := d.streamSources(num, slices.Compact(held[num]))
		if err != nil {
			return nil, err
		}
		out.all = append(out.all, srcs...)
	}
	d.passedOver(&out)
	if d.repaired {
		d.rebuiltAway(&out)
	}
	if d.xrefShort {
		out.add(ObjectSource{Err: ErrCrossReference})
	}
	if err := d.acct.flush(); err != nil {
		return nil, err
	}
	out.bound(d.buf)
	slices.SortStableFunc(out.all, func(a, b ObjectSource) int {
		return cmp.Or(cmp.Compare(a.Ref.Num, b.Ref.Num), cmp.Compare(rank(a), rank(b)))
	})
	return out.all, nil
}

// rank puts the definition the document reads before the reports on its number.
func rank(s ObjectSource) int {
	if s.Err == nil {
		return 0
	}
	return 1
}

// A sourceList gathers the result, and remembers where in the file the reported
// definitions start: their bytes are bounded once all of those are known.
type sourceList struct {
	all []ObjectSource
	at  []reportedAt
}

type reportedAt struct {
	i   int
	off int64
}

func (l *sourceList) add(s ObjectSource) {
	l.all = append(l.all, s)
}

// addAt adds a report on a definition written in the file at off.
func (l *sourceList) addAt(s ObjectSource, off int64) {
	l.at = append(l.at, reportedAt{len(l.all), off})
	l.add(s)
}

// bound gives each reported definition the file from its offset to the next
// one's. Nothing is parsed, and no two share a byte.
func (l *sourceList) bound(buf []byte) {
	slices.SortStableFunc(l.at, func(a, b reportedAt) int { return cmp.Compare(a.off, b.off) })
	end := int64(len(buf))
	for i := len(l.at) - 1; i >= 0; i-- {
		r := l.at[i]
		if r.off < 0 || r.off >= end || (i > 0 && l.at[i-1].off == r.off) {
			continue
		}
		l.all[r.i].Bytes = buf[r.off:end:end]
		end = r.off
	}
}

// passedOver reports the file offsets a cross-reference section gave beside the
// entry it gave first for the same number. An object-stream entry passed over is
// reported with its stream.
func (d *Document) passedOver(out *sourceList) {
	for _, s := range d.shadowed {
		used := d.xref[s.num]
		if s.e.kind == 'n' && (used.kind != 'n' || used.offset != s.e.offset) {
			out.addAt(ObjectSource{Ref: Ref{Num: s.num, Gen: s.e.gen}, Err: ErrNotUsed}, s.e.offset)
		}
	}
}

// rebuiltAway reports what a rebuild passed over: the headers that did not
// become an entry, and the numbers the discarded table had that no header or
// object stream gave back.
func (d *Document) rebuiltAway(out *sourceList) {
	for _, h := range scanObjectHeaders(d.buf) {
		e := d.xref[h.num]
		if (e.kind != 'n' || e.offset != int64(h.offset)) && !d.insideRead(h.offset) {
			out.addAt(ObjectSource{Ref: Ref{Num: h.num, Gen: h.gen}, Err: ErrNotUsed}, int64(h.offset))
		}
	}
	for _, num := range slices.Sorted(maps.Keys(d.tabled)) {
		e := d.tabled[num]
		if _, ok := d.xref[num]; ok || e.kind == 'f' {
			continue
		}
		src := ObjectSource{Ref: Ref{Num: num, Gen: e.gen}, Err: ErrUnreadable}
		if e.kind == 'o' {
			src.InObjectStream = true
			out.add(src)
		} else {
			src.Err = fmt.Errorf("%w: the rebuild found no object for its entry at offset %d", ErrUnreadable, e.offset)
			out.addAt(src, e.offset)
		}
	}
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

// unreadableAt reports the entry e, at whose offset object num cannot be read.
// Its bytes are bounded later.
func unreadableAt(num int, e xrefEntry) ObjectSource {
	return ObjectSource{
		Ref: Ref{Num: num, Gen: e.gen},
		Err: fmt.Errorf("%w: no object can be read whole at offset %d", ErrUnreadable, e.offset),
	}
}

// fileSource finds the bytes of object num, written in the file at off. ok is
// false when the document has no object there that it can read whole.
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
	var stopped error
	if errNum == nil && errGen == nil && errKw == nil {
		if p.accept("endobj") {
			end = p.lex.pos
		} else if value, errValue = p.parseObject(); errValue == nil {
			end = objectEnd(&p.lex, &stopped)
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
	// objectEnd says where the text stops, not that it stops well.
	if stopped != nil || headless(b, end) {
		return ObjectSource{}, false, nil
	}
	return ObjectSource{Ref: Ref{Num: num, Gen: gen}, Bytes: b[:end:end]}, true, nil
}

// objectEnd reads on from the end of an object's value to where its text ends:
// after endobj or stream, before the next obj, or where nothing more can be
// read. stopped is left holding why, when it is something other than the end.
func objectEnd(l *lexer, stopped *error) int {
	for {
		t, err := l.next()
		*stopped = err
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

// headless reports whether an obj keyword at at has no "N G" before it, so
// heads no object and ends none.
func headless(b []byte, at int) bool {
	if !bytes.HasPrefix(b[at:], []byte("obj")) {
		return false
	}
	_, ok := headerBefore(b, at)
	return !ok
}

// An objStmPair is one "number offset" of an object stream's index, the offset
// counted from the start of the data, or -1 when it is outside it.
type objStmPair struct{ num, off int }

// An objStmRecord is what [Document.objectStream] notes about one stream for
// [Document.ObjectSources].
type objStmRecord struct {
	dec      Decoded
	stream   bool
	declared int64 // /N, or -1 when it is not an integer
	more     bool  // the index goes on after /N pairs
	pairs    []objStmPair
	parsed   []Object    // by pair; nil where nothing was read
	walked   []bool      // by pair: parsing was tried at its offset
	starts   []int       // the offsets parsed, ascending
	used     map[int]int // object number to the pair it was read from
}

// streamSources finds the bytes of every definition in the object stream strm,
// by reading that stream as the document does. nums are the objects the
// cross-reference information puts there.
func (d *Document) streamSources(strm int, nums []int) ([]ObjectSource, error) {
	rec := &objStmRecord{used: map[int]int{}}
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
	if why := rec.shortcoming(); why != nil {
		out = append(out, ObjectSource{Ref: Ref{Num: strm}, Err: fmt.Errorf("%w: %w", ErrObjectStream, why)})
	}
	listed := map[int]int{} // object number to how often the index lists it
	for _, p := range rec.pairs {
		listed[p.num]++
	}
	for i, p := range rec.pairs {
		src := ObjectSource{Ref: Ref{Num: p.num}, InObjectStream: true}
		if rec.walked[i] {
			end := len(dec.Data)
			if j, _ := slices.BinarySearch(rec.starts, p.off+1); j < len(rec.starts) {
				end = rec.starts[j]
			}
			src.Bytes = dec.Data[p.off:end:end]
		}
		e := d.xref[p.num]
		here := e.kind == 'o' && e.strmNum == strm
		used, read := rec.used[p.num]
		if !here || !read || used != i {
			// The table puts the number here and nothing was read for it: this
			// is a definition it means.
			meant := here && !read
			// One definition of a number that a section did put here, and
			// another entry replaced, is an ordinary update.
			if !meant && listed[p.num] == 1 && (here || d.listed[xrefPlace{p.num, strm}]) {
				continue
			}
			if !meant {
				src.Err = ErrNotUsed
			}
			if rec.parsed[i] == nil {
				src.Err = errors.Join(src.Err, ErrUnreadable)
			}
		}
		out = append(out, src)
	}
	for _, num := range nums {
		if listed[num] == 0 {
			out = append(out, ObjectSource{Ref: Ref{Num: num}, InObjectStream: true, Err: fmt.Errorf("%w: its object stream does not list it", ErrUnreadable)})
		}
	}
	return out, nil
}

// shortcoming says why the stream may hold objects its index did not give.
func (r *objStmRecord) shortcoming() error {
	switch {
	case !r.stream:
		return errors.New("it is not a stream")
	case r.dec.Recovered:
		return r.dec.Cause
	case r.declared < 0 || r.declared > int64(len(r.pairs)) || r.more:
		return errors.New("its index does not list what /N says")
	}
	return nil
}
