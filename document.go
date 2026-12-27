package reader

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
)

// objStmParseFactor is how many times the decoded ceiling the objects parsed
// from one object stream may retain. A typical page dictionary costs about 15
// times its text; the smallest tokens ("1 ") about 30 times.
const objStmParseFactor = 16

// maxPageTreeNodes bounds a page tree walk. /Count is a claim, not a fact, and
// /Kids can be made to point back at an ancestor.
const maxPageTreeNodes = 1 << 20

// inheritable lists the page attributes a node may take from an ancestor.
var inheritable = []Name{"Resources", "MediaBox", "CropBox", "Rotate"}

// A Document is a parsed PDF file: its cross-reference information, its
// trailer, and lazy access to every object in it.
type Document struct {
	buf           []byte
	xref          map[int]xrefEntry
	trailer       Dict
	cache         map[int]Object
	loading       map[int]bool
	objStms       map[int]map[int]Object
	pages         []Ref
	password      string
	decrypt       *decryptor
	encryptNum    int
	encryptKnown  bool
	repaired      bool
	budget        DecodeBudget
	acct          *parseMeter         // THE account: everything this document scans or builds from the file, together
	spans         inside              // the offsets inside a plain object already read, for a rebuilt file
	rec           *objStmRecord       // set only while ObjectSources reads an object stream
	spanWork      int                 // words of spans visited to record them, which a test holds linear
	listed        map[xrefPlace]bool  // object-stream places a section named, though another entry won
	shadowed      []shadowedEntry     // entries a section gave beside its first for a number
	tabled        map[int]xrefEntry   // the table a rebuild discarded
	sec           int                 // the cross-reference section being read
	xrefShort     bool                // part of the cross-reference information could not be read
	linkPending   bool                // a section was named and has not been read
	links         []Dict              // the section dictionaries, while the chain is followed
	xrefErr       error               // the account's refusal while entries were being recorded
	noting        bool                // keep what loses to another entry, for ObjectSources
	passed        bool                // an entry lost to another and was not kept
	content       contentMemo         // the last large content stream decoded, for pages that share it
	childRefsMemo map[int][]Ref       // partition: the references each object names directly
	pictures      map[pictureKey]bool // pictures already decoded at the discount in this scope; a repeat is charged in full
	holds         int                 // HoldOperation scopes open; BeginOperation is a no-op while any is
	delivered     int64               // decoded content handed to consumers, hit or miss, against deliveryCeiling
	structural    int64               // decoded structure (xref and object streams, hint tables), for the life of the Document, against deliveryCeiling
}

// pictureKey names a picture by where its raw bytes are held.
type pictureKey struct {
	first *byte
	n     int
}

// costXrefEntry is what one cross-reference entry holds: a map slot and its
// key, with growth slack, from as little as nine bytes of file.
const costXrefEntry = 96

// account returns the document's single account, making it on first use from
// the budget in force. Every parse a document makes — a plain object, an
// object stream, a table, the rebuild's scans — draws from it, and so does
// every byte the lexers behind them consume.
func (d *Document) account() *parseMeter {
	if d.acct == nil {
		//budgetgate:ok made once per Document (nil check above) and shared by every parse it makes
		d.acct = newParseMeter(d.allowance(d.budget), d.budget.Charge)
	}
	return d.acct
}

// allowance is the account's ceiling under budget b: objStmParseFactor times
// the decoded ceiling, plus what reading the file itself a few times over costs
// (so that a small decode ceiling does not make the file unreadable), plus a
// 4 KiB floor.
func (d *Document) allowance(b DecodeBudget) int64 {
	work := objStmParseFactor * b.limit()
	// The work the account allows is also bounded by the FILE: an 87 KB file
	// of unterminated "N 0 obj(" was charged 705 MB (7.3 s) under a ceiling
	// that knew only the decode limit. A legitimate file parses to at most
	// ~100 charged bytes per file byte (a flate object stream at 10:1, a node
	// costing <= 10 bytes per text byte); fileWorkFactor leaves 2.5x on that.
	if f := fileWorkFactor*int64(len(d.buf)) + fileWorkFloor; f < work {
		work = f
	}
	return work + 4*int64(len(d.buf)) + 4<<10
}

const (
	fileWorkFactor = 256     // charged bytes allowed per byte of file
	fileWorkFloor  = 4 << 20 // so that a small file may still be read whole
)

// parseIndirect parses the plain object at the start of b on the document's
// account and hands what was not yet reported to the hook.
func (d *Document) parseIndirect(b []byte, resolve Resolver) (Ref, Object, int, error) {
	ref, obj, n, err := parseIndirectWith(b, resolve, d.account())
	if ferr := d.acct.flush(); ferr != nil && err == nil {
		return Ref{}, nil, 0, ferr
	}
	return ref, obj, n, err
}

// recordXref notes one cross-reference entry on the account; a refusal is
// kept for the caller that is reading the table and the entry is dropped.
func (d *Document) recordXref() bool {
	if err := d.account().spend(costXrefEntry); err != nil {
		if d.xrefErr == nil {
			d.xrefErr = err
		}
		return false
	}
	return true
}

// Open parses the cross-reference information of a PDF file held in memory,
// using the empty password. A file whose tables are damaged is rebuilt by
// scanning it, so Open fails only when there is no usable document structure
// at all, or when the file is encrypted and the empty password does not open
// it — [OpenWithPassword] then does.
func Open(b []byte) (*Document, error) { return OpenWithPassword(b, "") }

// OpenWithPassword is Open with a password to try. The password is tried both
// as the user password and as the owner password, the empty one as well.
func OpenWithPassword(b []byte, password string) (*Document, error) {
	return openDoc(b, openConfig{password: password})
}

func openDoc(b []byte, c openConfig) (*Document, error) {
	password := c.password
	d := &Document{
		buf:      b,
		xref:     map[int]xrefEntry{},
		cache:    map[int]Object{},
		loading:  map[int]bool{},
		objStms:  map[int]map[int]Object{},
		password: password,
		budget:   c.budget,
	}
	err := d.loadXref()
	if err == nil {
		if derr := d.setUpDecryption(password); derr != nil {
			return nil, derr
		}
		d.cache = map[int]Object{}
		cerr := error(nil)
		if _, cerr = d.Catalog(); cerr == nil {
			return d, nil
		}
		// Tables that parse but lead nowhere are worse than none: rebuild.
		// What the catalogue lookup actually said is kept: "no page tree" and
		// "/Root is a null" send a reader to different places.
		err = fmt.Errorf("reader: the cross-reference tables do not lead to a catalogue: %w", cerr)
	}
	if rerr := d.repair(); rerr != nil {
		// Both diagnoses matter, and the rebuild's is the one about the file
		// as it really is: it has read every object header in it, where the
		// tables only failed to be read. Returning the tables' error alone
		// reported "no startxref" for a file that turned out to hold no
		// objects at all, or an encrypted one whose catalogue could not be
		// reached — a different problem with a different answer.
		return nil, fmt.Errorf("%w (the cross-reference information was unusable too: %v)", rerr, err)
	}
	// Setting the key up again here used to be necessary, because the rebuild
	// ran before anything knew the file was encrypted. repair() establishes it
	// itself now, so by this point it is either known or not needed.
	return d, nil
}

// Trailer returns the file's trailer dictionary, the newest value of every key
// across the chain of cross-reference sections.
func (d *Document) Trailer() Dict { return d.trailer }

// Repaired reports whether the document's structure was rebuilt by scanning
// the file rather than read from its cross-reference tables.
func (d *Document) Repaired() bool { return d.repaired }

// Resolver returns the function that turns this document's indirect references
// into objects, for [Resolve] and [Decode].
func (d *Document) Resolver() Resolver { return d.Get }

// Resolve follows indirect references until it reaches a direct object.
func (d *Document) Resolve(o Object) (Object, error) { return Resolve(o, d.Get) }

// GetDict resolves an entry of a dictionary to a dictionary.
func (d *Document) GetDict(from Dict, key Name) (Dict, bool) {
	o, err := d.Resolve(from.Get(key))
	if err != nil {
		return nil, false
	}
	return ToDict(o)
}

// maxLoadDepth bounds how many objects may be loading at once, each inside
// the parse of the previous (a /Length that is a reference to a stream whose
// /Length is a reference...). Real files nest 1 or 2 deep.
const maxLoadDepth = 64

// ErrNestingTooDeep is returned by [Document.Get] when loading an object
// needs more than 64 other objects loaded first. It wraps [ErrOverBudget], so
// no repair is attempted for it.
var ErrNestingTooDeep = fmt.Errorf("reader: objects load inside one another more than %d deep: %w", maxLoadDepth, ErrOverBudget)

// Get returns the object an indirect reference names, or [Null] when the file
// does not define it.
func (d *Document) Get(ref Ref) (Object, error) {
	if o, ok := d.cache[ref.Num]; ok {
		return o, nil
	}
	e, ok := d.xref[ref.Num]
	if !ok || e.kind == 'f' {
		return Null{}, nil
	}
	if d.loading[ref.Num] {
		// An object stream whose own /Length or /Filter points back at an
		// object inside itself would otherwise recurse forever.
		return Null{}, nil
	}
	if len(d.loading) >= maxLoadDepth {
		// A stream whose /Length is the next stream, whose /Length is the
		// next, loads one object per link inside the previous one's parse.
		// d.loading stops cycles, not chains: this bounds the Go stack.
		return nil, ErrNestingTooDeep
	}
	d.loading[ref.Num] = true
	defer delete(d.loading, ref.Num)

	var obj Object
	var err error
	if e.kind == 'o' {
		obj, err = d.getFromObjectStream(ref.Num, e)
	} else {
		obj, err = d.getAtOffset(ref.Num, e)
	}
	if err != nil {
		return nil, err
	}
	d.cache[ref.Num] = obj
	return obj, nil
}

// getAtOffset reads an object written directly in the file. An offset that
// does not hold the expected object number means the tables are wrong, which
// is common enough that it triggers a rebuild rather than an error.
func (d *Document) getAtOffset(num int, e xrefEntry) (Object, error) {
	if e.offset < 0 || e.offset >= int64(len(d.buf)) {
		return d.retryAfterRepair(num, fmt.Errorf("reader: object %d is at offset %d, outside the file", num, e.offset))
	}
	if d.repaired && d.insideRead(int(e.offset)) {
		// A rebuilt file's headers include every "N G obj" inside a string or a
		// stream; one that starts inside an object already read is that
		// object's text, not an object (see [Document.insideRead]).
		return Null{}, nil
	}
	got, obj, n, err := d.parseIndirect(d.buf[e.offset:], d.Get)
	if err != nil {
		if errors.Is(err, ErrOverBudget) {
			return nil, err
		}
		return d.retryAfterRepair(num, err)
	}
	if d.repaired {
		d.noteRead(int(e.offset), int(e.offset)+n)
	}
	if got.Num != num {
		return d.retryAfterRepair(num, fmt.Errorf("reader: offset %d holds object %d, not %d", e.offset, got.Num, num))
	}
	if d.decrypt != nil {
		obj = d.decrypt.decryptObject(num, got.Gen, obj)
	}
	return obj, nil
}

// retryAfterRepair rebuilds the tables once and looks the object up again.
func (d *Document) retryAfterRepair(num int, cause error) (Object, error) {
	if d.repaired {
		return Null{}, nil
	}
	if err := d.repair(); err != nil {
		return nil, cause
	}
	e, ok := d.xref[num]
	if !ok || e.kind != 'n' || e.offset >= int64(len(d.buf)) {
		return Null{}, nil
	}
	got, obj, n, err := d.parseIndirect(d.buf[e.offset:], d.Get)
	if errors.Is(err, ErrOverBudget) {
		return nil, err
	}
	if err != nil || got.Num != num {
		return Null{}, nil
	}
	d.noteRead(int(e.offset), int(e.offset)+n)
	if d.decrypt != nil {
		obj = d.decrypt.decryptObject(num, got.Gen, obj)
	}
	return obj, nil
}

// getFromObjectStream reads an object held inside a /Type /ObjStm stream.
func (d *Document) getFromObjectStream(num int, e xrefEntry) (Object, error) {
	objs, err := d.objectStream(e.strmNum)
	if err != nil {
		return nil, err
	}
	if o, ok := objs[num]; ok {
		return o, nil
	}
	// The index is a hint; a stream that does not hold the object simply
	// does not define it.
	return Null{}, nil
}

// objectStream parses an object stream once and keeps its contents.
func (d *Document) objectStream(num int) (map[int]Object, error) {
	if objs, ok := d.objStms[num]; ok {
		return objs, nil
	}
	objs := map[int]Object{}
	d.objStms[num] = objs

	o, err := d.Get(Ref{Num: num})
	if err != nil {
		return objs, err
	}
	s, ok := ToStream(o)
	if !ok {
		return objs, nil
	}
	// An object stream that stops in the middle still holds whole objects in
	// the part that did decode, and losing them loses pages.
	dec := d.decodeRaw(s, d.Get)
	if d.rec != nil {
		d.rec.dec, d.rec.stream, d.rec.declared = dec, true, intOr(s.Dict.Get("N"), -1)
	}
	if dec.Recovered && errors.Is(dec.Cause, ErrOverBudget) && len(dec.Data) == 0 {
		// Not remembered as empty: the next lookup is refused the same way.
		delete(d.objStms, num)
		return objs, dec.Cause
	}
	if dec.Image != "" {
		return objs, nil
	}
	data := dec.Data
	// ⛔⛔⛔ /N IS A COUNT THE FILE CHOSE, AND IT WAS A SLICE CAPACITY.
	// `2 0 obj<</Type/ObjStm///N 10000000000000/First 10>>` — fifty-one bytes —
	// made this ask for a 160 000 001 441 792-byte block, and an out-of-memory
	// is a FATAL ERROR, not a panic: a caller that wraps Open in recover(),
	// which is the reasonable defence against a malformed file, is not
	// protected. The old guard bounded `first` against len(data) and said
	// NOTHING about `n`. #73, found by fuzzing in the review of #72.
	//
	// ⭐ THE CEILING COSTS NOTHING BECAUSE THE DATA ALREADY HOLDS IT: the index
	// is data[:first], and a pair is two integers and their separators, so at
	// its very smallest it is four bytes. At most ceil(first/4) pairs can
	// exist, whatever /N claims. The salvage is unchanged — a file declaring
	// more objects than its index can hold still yields the ones really there,
	// because the loop below already stops when the lexer dries up. What
	// changes is that the claim no longer sizes the allocation.
	//
	// ⛔⛔ AND IT IS ceil, NOT first/4, WHICH IS A REGRESSION THIS ALMOST
	// SHIPPED. The LAST pair needs no trailing separator: `0 0` is THREE bytes
	// and lexes as two integers, end-of-input terminating the second. A
	// floored first/4 gives zero for an index of one to three bytes, so a
	// stream holding exactly one object would have yielded NOTHING where it
	// used to yield its object — a bound quietly eating a document, which is
	// worse than the bomb it was added for. Caught in review; the witness is
	// TestAnIndexTooShortToRoundUpStillYieldsItsObject.
	//
	// ⛔ AND THE CLAMP HAPPENS IN int64, BEFORE NARROWING. int(1e13) on a
	// 32-bit build is a truncation that can land anywhere, including on a
	// positive number that passes `n <= 0` — the same mistake the predictor's
	// rowBytes was rewritten for in #71. first is narrowed only once len(data)
	// has bounded it, and n only once first has.
	n64 := intOr(s.Dict.Get("N"), 0)
	first64 := intOr(s.Dict.Get("First"), 0)
	// A count of none beside an index that holds something is wrong too.
	if d.rec != nil && n64 == 0 && first64 > 0 && first64 <= int64(len(data)) {
		l := newLexer(data[:first64], 0, d.account())
		t, err := l.next()
		d.rec.more = err != nil || t.kind != tokEOF
	}
	if n64 <= 0 || first64 <= 0 || first64 > int64(len(data)) {
		return objs, nil
	}
	first := int(first64)
	if ceiling := int64((first + 3) / 4); n64 > ceiling {
		n64 = ceiling
	}
	n := int(n64)
	acct := d.account()
	l := newLexer(data[:first], 0, acct)
	pairs := make([]objStmPair, 0, n)
	for i := 0; i < n; i++ {
		t1, err1 := l.next()
		t2, err2 := l.next()
		// A refusal ends the loop here like any other lexer error, and is
		// returned once, by the flush below: the account remembers it.
		if err1 != nil || err2 != nil || t1.kind != tokInteger || t2.kind != tokInteger {
			break
		}
		// ⛔ first + offset is added in int64 and bounded BEFORE narrowing: on a
		// 32-bit build first + int(t2.i) can wrap to a small positive offset.
		// An offset outside the data is kept as -1: the pair still names its
		// object number and is never parsed (see order below).
		off := int64(first) + t2.i
		if off < 0 || off > int64(len(data)) {
			off = -1
		}
		pairs = append(pairs, objStmPair{int(t1.i), int(off)})
	}
	if d.rec != nil {
		d.rec.pairs, d.rec.walked = pairs, make([]bool, len(pairs))
		if len(pairs) == n {
			t, err := l.next()
			d.rec.more = err != nil || t.kind != tokEOF
		}
	}
	// ⛔⛔ EACH BYTE OF THE DECODED STREAM IS PARSED AT MOST ONCE, AND WHAT IS
	// BUILT FROM IT IS CHARGED. Every index pair used to name its own offset,
	// so K pairs naming the same offset parsed one 400 000-element array K
	// times and kept every copy: a 1 210-byte file, 0.8 MB charged, 726 MB
	// retained. Objects of a stream are consecutive and do not overlap
	// (7.5.7), so a pair whose offset falls inside the span an earlier one
	// consumed is refused; pairs are parsed in offset order and the later
	// pair of a duplicated number still wins.
	//
	// The graph is charged to the document's account, through the parser
	// itself and BEFORE each node is built, and is bounded at
	// objStmParseFactor times the decoded ceiling: a parsed object is larger
	// than its text (an interface word and a box per number), by up to ~30x
	// for the smallest ones.
	order := make([]int, 0, len(pairs))
	for i, p := range pairs {
		if p.off >= 0 && p.off <= len(data) {
			order = append(order, i)
		}
	}
	sort.SliceStable(order, func(a, b int) bool { return pairs[order[a]].off < pairs[order[b]].off })
	parsed := make([]Object, len(pairs))
	// One account for the whole document, not one per stream: a file of K
	// streams would otherwise be allowed K times the bound. It is the SAME one
	// the plain objects and the tables draw on, and its lexers charge every
	// byte they read.
	end := 0
	for _, i := range order {
		p := pairs[i]
		if p.off < end {
			continue
		}
		if d.rec != nil {
			d.rec.starts = append(d.rec.starts, p.off)
			d.rec.walked[i] = true
		}
		ps := &parser{lex: newLexer(data[p.off:], 0, acct)}
		obj, err := ps.parseObject()
		// ⛔ A PAIR THAT FAILS HAS STILL READ ITS BYTES: the span moves past
		// them whether or not an object came out, so the next pair that names an
		// offset inside is refused instead of reading the same bytes again. K
		// pairs naming one unterminated string used to read it K times (a
		// 714-byte file, 22.5 s). At least one byte, so the walk always advances.
		end = p.off + max(ps.lex.pos, 1)
		if err != nil {
			// A refusal is remembered by the account, whose every later parse
			// fails before any work; the flush below returns it once.
			continue
		}
		parsed[i] = obj
	}
	// Free what was built: a refused stream is refused as a whole.
	if err := acct.flush(); err != nil {
		return map[int]Object{}, err
	}
	for i, p := range pairs {
		if parsed[i] != nil {
			objs[p.num] = parsed[i]
			if d.rec != nil {
				d.rec.used[p.num] = i
			}
		}
	}
	if d.rec != nil {
		d.rec.parsed = parsed
	}
	return objs, nil
}

// intOr resolves nothing; it reads a direct integer or returns a default.
func intOr(o Object, def int64) int64 {
	if n, ok := ToInt(o); ok {
		return n
	}
	return def
}

// DecodeStream applies a stream's filter chain, resolving any indirect decode
// parameters against this document. A chain that cannot be run to the end is
// an error; [Document.DecodeStreamRecovering] salvages instead.
//
// What it returns is charged to the document's delivery ceiling like a page's
// content (see [Document.BeginOperation]); past it the refusal wraps
// [ErrOverBudget].
func (d *Document) DecodeStream(s *Stream) ([]byte, Name, error) {
	r, err := d.decodeCharged(s, 0)
	if err != nil {
		return nil, "", err
	}
	if r.Recovered {
		return nil, "", r.Cause
	}
	return r.Data, r.Image, nil
}

// DecodeStreamRecovering applies a stream's filter chain, salvaging what it can
// from a chain that cannot be run to the end and saying that it did so. What it
// returns is charged to the delivery ceiling; a refusal comes back as
// [Decoded.Recovered] with a [Decoded.Cause] that wraps [ErrOverBudget] and no
// data.
func (d *Document) DecodeStreamRecovering(s *Stream) Decoded {
	return d.DecodeStreamRecoveringLimit(s, 0)
}

// DecodeStreamRecoveringLimit is [Document.DecodeStreamRecovering] refusing to
// produce more than limit bytes from any one filter; see
// [DecodeRecoveringLimit].
func (d *Document) DecodeStreamRecoveringLimit(s *Stream, limit int64) Decoded {
	dec, err := d.decodeCharged(s, limit)
	if err != nil {
		return Decoded{Recovered: true, Cause: err}
	}
	return dec
}

// decodeRaw decodes a stream for the document's own structure (cross-reference
// streams, object streams, hint tables) and charges what it yields to the
// document's structure account, bounded by the same ceiling as the content it
// delivers: a file of N bytes costs at most deliveryFactor*N+deliveryFloor
// decoded bytes of structure, however many sections or object streams it
// chains. It is the ONE place a reader-internal decode happens (a test fails on
// any other call of the package-level decoders), so no structure escapes it.
// The decode that crosses the ceiling is cut one byte past it and comes back
// Recovered, its Cause the ceiling's refusal ([ErrOverBudget]).
func (d *Document) decodeRaw(s *Stream, resolve Resolver) Decoded {
	left := d.deliveryCeiling() - d.structural
	if left < 1 {
		return Decoded{Recovered: true, Cause: d.structureRefusal()}
	}
	b := d.budget
	asked := b.limit()
	if left+1 < asked {
		b.Limit = left + 1
	}
	var produced int64
	b.produced = &produced
	dec := DecodeRecoveringBudget(s.Dict, s.Raw, resolve, b)
	if b.limit() < asked && dec.Recovered && errors.Is(dec.Cause, ErrOverBudget) {
		d.structural = d.deliveryCeiling() + 1
		return Decoded{Recovered: true, Cause: d.structureRefusal()}
	}
	d.structural += max(int64(len(dec.Data)), produced)
	return dec
}

// structureRefusal is the error a document whose structure decodes past the
// ceiling gives.
func (d *Document) structureRefusal() error {
	return fmt.Errorf("reader: the structure decoded passes %d bytes for this file: %w", d.deliveryCeiling(), ErrOverBudget)
}

// decodeCharged decodes a stream and charges what it yields to the delivery
// ceiling: a document over it decodes nothing more, and the decode that crosses
// it is cut one byte past it, so no miss costs more than what is left. The error
// is the ceiling's refusal and only that.
func (d *Document) decodeCharged(s *Stream, limit int64) (Decoded, error) {
	b := d.budget
	if limit >= 1 && limit < b.limit() {
		b.Limit = limit
	}
	asked := b.limit()
	// A picture's decode is bounded by what its own dictionary declares, so it is
	// cut there and charged at 1/imageDiscount (see imageDiscount).
	declared, isImage := d.declaredImageBytes(s.Dict)
	if isImage && declared < b.limit() {
		b.Limit = declared
		asked = declared
	}
	// The discount is for the FIRST decode of a picture in a scope: a picture
	// shared by N pages and decoded N times is N times the work, so a repeat is
	// charged in full and the bound holds for the total, not per unique picture.
	// The picture is known by its bytes in the file, not by the *Stream: a consumer
	// (the renderer) rebuilds a Stream around the same Raw for every use.
	discounted := isImage
	if isImage && len(s.Raw) > 0 {
		key := pictureKey{&s.Raw[0], len(s.Raw)}
		discounted = !d.pictures[key]
		if d.pictures == nil {
			d.pictures = map[pictureKey]bool{}
		}
		d.pictures[key] = true
	}
	if deliveryOn {
		left := d.deliveryCeiling() - d.delivered
		if left < 1 {
			return Decoded{}, d.deliveryRefusal()
		}
		if discounted {
			if left <= (1<<62)/imageDiscount && left*imageDiscount+1 < b.limit() {
				b.Limit = left*imageDiscount + 1
			}
		} else if left+1 < b.limit() {
			b.Limit = left + 1
		}
	}
	// What the filters really inflated, counted as they grow: a decode the
	// caller's own Limit refuses delivers nothing, yet it did the work, and the
	// ceiling must see that work or a loop of refused decodes is free.
	var inflated int64
	b.produced = &inflated
	dec := DecodeRecoveringBudget(s.Dict, s.Raw, d.Get, b)
	refused := dec.Recovered && errors.Is(dec.Cause, ErrOverBudget)
	if b.limit() < asked && refused {
		// Cut by what was left, not by what the caller asked: the ceiling's refusal.
		d.delivered = d.deliveryCeiling() + 1
		return Decoded{}, d.deliveryRefusal()
	}
	// Every byte any stage produced is charged, whatever the outcome: a chain
	// that inflates and then delivers nothing, or fails, did the work.
	charge := max(int64(len(dec.Data)), inflated)
	if discounted {
		charge = (charge + imageDiscount - 1) / imageDiscount
	}
	if err := d.deliver(charge, false); err != nil {
		return Decoded{}, err
	}
	return dec, nil
}

// imageDiscount is how many decoded picture bytes cost one byte of the delivery
// ceiling. A scan is the one legitimate content that expands far past 32:1 (a
// clean bilevel page is 100:1 or more, a blank one thousands), and the cost of
// a picture is bounded elsewhere: its decode is cut at the size its dictionary
// declares (declaredImageBytes), never past the budget's own limit. The discount
// applies to the FIRST decode of a picture in an operation only; a repeat decode
// of the same bytes is charged in full, so the total decoded in one operation is
// at most imageDiscount*ceiling (plus one picture's slack), however many pages
// share the picture.
const imageDiscount = 2

// imageDiscountOn is false only in the test that shows the discount is what
// lets a clean scan through.
var imageDiscountOn = true

// imageSlack is what a picture may decode past its declared size (a predictor's
// row tags, a trailing row) before the decode is cut.
const imageSlack = 4096

// declaredImageBytes is the size an image's dictionary says its decoded data has,
// plus a slack, and whether the stream is an image whose dictionary says so
// plainly enough to trust: a stream that is not an image, or has a size,
// colour space or depth this cannot read, is charged in full.
func (d *Document) declaredImageBytes(dict Dict) (int64, bool) {
	if st, ok := ToName(dict.Get("Subtype")); !imageDiscountOn || !ok || st != "Image" {
		return 0, false
	}
	get := func(k Name) Object {
		o, _ := d.Resolve(dict.Get(k)) // an unresolvable entry is nil, which no To* accepts
		return o
	}
	w, ok1 := ToInt(get("Width"))
	h, ok2 := ToInt(get("Height"))
	if !ok1 || !ok2 || w < 1 || h < 1 || w > 1<<24 || h > 1<<24 {
		return 0, false
	}
	bpc := int64(8)
	if v, ok := ToInt(get("BitsPerComponent")); ok {
		bpc = v
	}
	comps := int64(1)
	if mask, ok := ToBool(get("ImageMask")); ok && mask {
		bpc = 1
	} else {
		switch cs, _ := ToName(get("ColorSpace")); cs {
		case "DeviceGray", "CalGray", "G":
			comps = 1
		case "DeviceRGB", "CalRGB", "RGB":
			comps = 3
		case "DeviceCMYK", "CMYK":
			comps = 4
		default:
			if _, isArr := ToArray(get("ColorSpace")); !isArr {
				return 0, false
			}
			comps = 4 // an array space (Indexed, ICCBased, Separation): at most 4 samples
		}
	}
	if bpc < 1 || bpc > 16 {
		return 0, false
	}
	row := (w*comps*bpc + 7) / 8
	return row*h + imageSlack, true
}

// BeginOperation opens a new delivery scope: the decoded bytes this document
// has handed out so far stop counting against its ceiling, which then bounds
// the operation that follows, not the life of the Document.
//
// The ceiling bounds the work one consumer can make of a file (a render of
// every page, a merge, an extraction), so a program that keeps a Document open
// and serves many such operations (a viewer zooming, a playground) opens one
// scope per operation and each is held to the same bound as the first. A
// consumer that never calls it is held to the bound for the whole life of the
// Document, as before. Not safe for concurrent use, like the Document.
//
// It does nothing while a scope is held (see [Document.HoldOperation]): a
// renderer that opens one scope per page, called page after page by a consumer
// whose operation is the whole document, would otherwise multiply the bound by
// the page count.
func (d *Document) BeginOperation() {
	if d.holds == 0 {
		d.delivered = 0
		d.pictures = nil
	}
}

// HoldOperation opens a new delivery scope, like [Document.BeginOperation], and
// keeps it open until the returned function is called: a BeginOperation made in
// between (by a renderer or an extractor that scopes a single page, called here
// for every page of a document) does not reset the count. The unit the ceiling
// bounds is then the whole of the caller's operation, however many pages it
// reads. Holds nest: only the outermost one resets the count. The returned
// function may be called more than once.
func (d *Document) HoldOperation() (end func()) {
	if d.holds == 0 {
		d.delivered = 0
		d.pictures = nil
	}
	d.holds++
	released := false
	return func() {
		if !released {
			released = true
			d.holds--
		}
	}
}

// Catalog returns the document catalogue the trailer's /Root names.
func (d *Document) Catalog() (Dict, error) {
	if d.trailer == nil {
		return nil, fmt.Errorf("reader: the file has no trailer")
	}
	o, err := d.Resolve(d.trailer.Get("Root"))
	if err != nil {
		return nil, err
	}
	cat, ok := ToDict(o)
	if !ok {
		return nil, fmt.Errorf("reader: /Root is a %s, not a dictionary", o.Kind())
	}
	if _, ok := d.GetDict(cat, "Pages"); !ok {
		return nil, fmt.Errorf("reader: the catalogue has no page tree")
	}
	return cat, nil
}

// PageCount reports how many pages the document has.
func (d *Document) PageCount() int { return len(d.pageRefs()) }

// PageRef returns the reference of the i'th page, counting from one.
func (d *Document) PageRef(i int) (Ref, bool) {
	refs := d.pageRefs()
	if i < 1 || i > len(refs) {
		return Ref{}, false
	}
	return refs[i-1], true
}

// Page returns the i'th page's dictionary, counting from one, with the
// attributes it inherits from its ancestors filled in.
func (d *Document) Page(i int) (Dict, error) {
	ref, ok := d.PageRef(i)
	if !ok {
		return nil, fmt.Errorf("reader: page %d is out of range (the document has %d)", i, d.PageCount())
	}
	o, err := d.Get(ref)
	if err != nil {
		return nil, err
	}
	page, ok := ToDict(o)
	if !ok {
		return nil, fmt.Errorf("reader: page %d is a %s, not a dictionary", i, o.Kind())
	}
	return d.withInherited(page), nil
}

// withInherited copies the page and fills in what its ancestors provide.
func (d *Document) withInherited(page Dict) Dict {
	out := Dict{}
	for k, v := range page {
		out[k] = v
	}
	node := page
	for depth := 0; depth < maxRefDepth; depth++ {
		missing := false
		for _, k := range inheritable {
			if _, ok := out[k]; !ok {
				missing = true
			}
		}
		if !missing {
			break
		}
		parent, ok := d.GetDict(node, "Parent")
		if !ok {
			break
		}
		for _, k := range inheritable {
			if _, ok := out[k]; ok {
				continue
			}
			if v, ok := parent[k]; ok {
				out[k] = v
			}
		}
		node = parent
	}
	return out
}

// pageRefs walks the page tree once, in document order.
func (d *Document) pageRefs() []Ref {
	if d.pages != nil {
		return d.pages
	}
	d.pages = []Ref{}
	cat, err := d.Catalog()
	if err != nil {
		return d.pages
	}
	root := cat["Pages"]
	seen := map[Ref]bool{}
	d.walkPages(root, seen, 0)
	if len(d.pages) == 0 {
		// A tree that yields nothing but a catalogue that names one page node
		// is still a one-page document.
		d.pages = d.scanForPages()
	}
	return d.pages
}

// walkPages appends the leaves of a page tree node in order.
func (d *Document) walkPages(node Object, seen map[Ref]bool, depth int) {
	if depth > 64 || len(d.pages) >= maxPageTreeNodes {
		return
	}
	ref, isRef := node.(Ref)
	if isRef {
		if seen[ref] {
			return
		}
		seen[ref] = true
	}
	o, err := d.Resolve(node)
	if err != nil {
		return
	}
	dict, ok := ToDict(o)
	if !ok {
		return
	}
	kids, hasKids := d.kidsOf(dict)
	if !hasKids {
		if isRef {
			d.pages = append(d.pages, ref)
		}
		return
	}
	for _, kid := range kids {
		d.walkPages(kid, seen, depth+1)
	}
}

// kidsOf reports a node's /Kids when it is an interior node of the page tree.
func (d *Document) kidsOf(node Dict) (Array, bool) {
	if t, ok := ToName(node.Get("Type")); ok && t == "Page" {
		return nil, false
	}
	o, err := d.Resolve(node.Get("Kids"))
	if err != nil {
		return nil, false
	}
	kids, ok := ToArray(o)
	return kids, ok
}

// Version reports the PDF version the header declares, "1.7" and the like.
func (d *Document) Version() string {
	i := bytes.Index(d.buf, []byte("%PDF-"))
	if i < 0 || i+8 > len(d.buf) {
		return ""
	}
	return string(bytes.TrimRight(d.buf[i+5:i+8], "\r\n \t"))
}

// scanForPages is the last resort for a page tree that resolves to nothing:
// every object in the file that calls itself a page, in object-number order.
func (d *Document) scanForPages() []Ref {
	var out []Ref
	for _, num := range d.objectsOfType("Page") {
		out = append(out, Ref{Num: num})
	}
	return out
}
