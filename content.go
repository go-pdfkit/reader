package reader

import (
	"bytes"
	"errors"
	"fmt"
)

// An Operation is one step of a content stream: an operator and the operands
// that precede it. An inline image is reported as the operator "BI" with its
// dictionary and data attached, since the three keywords it spans are one
// thing.
type Operation struct {
	Operator string
	Operands []Object
	Image    *InlineImage

	// Start and End are the operation's byte range in the stream it was
	// scanned from: Start is the first byte of its first operand, or of the
	// operator itself when it has none, and End is just past the operator.
	//
	// ⛔ They are here so that a content stream can be edited IN PLACE. A tool
	// that wants to put something before every BT has only two honest ways to
	// find one: re-serialise the whole stream, which risks changing what an
	// inline image's bytes mean, or know where the operator was — and this
	// scanner is the only thing that does know, because a "BT" inside a
	// string or inside an inline image's data is not an operator and a byte
	// search cannot tell.
	Start, End int
}

// An InlineImage is the dictionary and the still-encoded bytes of a BI … ID …
// EI sequence. Its dictionary uses the abbreviated keys inline images are
// written with; [InlineImage.Expanded] gives the ordinary spelling.
type InlineImage struct {
	Dict Dict
	Raw  []byte
}

// inlineKeys maps the abbreviations an inline image dictionary uses to the
// names their long form would have.
var inlineKeys = map[Name]Name{
	"BPC": "BitsPerComponent",
	"CS":  "ColorSpace",
	"D":   "Decode",
	"DP":  "DecodeParms",
	"F":   "Filter",
	"H":   "Height",
	"IM":  "ImageMask",
	"I":   "Interpolate",
	"W":   "Width",
	"L":   "Length",
}

// inlineColourSpaces maps the abbreviated colour space names.
var inlineColourSpaces = map[Name]Name{
	"G":    "DeviceGray",
	"RGB":  "DeviceRGB",
	"CMYK": "DeviceCMYK",
	"I":    "Indexed",
}

// Expanded returns the image's dictionary with the abbreviated keys and colour
// space names written out, so it can be read like any image XObject.
//
// A dictionary may say the same thing twice and disagree with itself: /W 20
// beside /Width 10, /CS /RGB beside /ColorSpace /3chanRGB. The specification
// permits both spellings in an inline image and says nothing about which wins,
// and the public implementations disagree — pdf.js asks for the abbreviation
// and falls back to the written-out name, MuPDF asks the other way round.
//
// The abbreviation wins here. Two reasons: it is the spelling Table 93 gives
// for an inline image, the written-out name being the tolerated alias; and
// safedocs' own fixture for this case marks the abbreviation as the line to
// remove "to see the effect", which is a statement about what the reference
// viewer does.
//
// What is not defensible is the answer changing between runs. Expanding in one
// pass over the map made the winner depend on Go's map iteration order, which
// is deliberately random: the same file drew differently each time it was
// opened, with no way for a caller to notice. Two passes settle it — the
// written-out names first, then the abbreviations over them — and no order
// within either pass can matter, because the names in each are distinct.
func (im *InlineImage) Expanded() Dict {
	out := Dict{}
	for k, v := range im.Dict {
		if _, abbreviated := inlineKeys[k]; abbreviated {
			continue
		}
		out[k] = expandColourSpace(k, v)
	}
	for k, v := range im.Dict {
		long, abbreviated := inlineKeys[k]
		if !abbreviated {
			continue
		}
		out[long] = expandColourSpace(long, v)
	}
	return out
}

// expandColourSpace writes out an abbreviated colour space name, which is the
// one value that is abbreviated as well as its key.
func expandColourSpace(k Name, v Object) Object {
	if k != "ColorSpace" {
		return v
	}
	n, ok := ToName(v)
	if !ok {
		return v
	}
	if long, ok := inlineColourSpaces[n]; ok {
		return long
	}
	return v
}

// A ContentScanner walks a content stream one operation at a time. A stream
// with rubbish in it yields the operations around the rubbish rather than
// nothing at all, which is what a renderer needs; [ContentScanner.Err] reports
// the first thing that did not parse.
type ContentScanner struct {
	lex     lexer
	pending []Object
	// at is where the operands waiting for an operator began, so that an
	// operation can say which bytes of the stream it is. -1 means none are
	// waiting and the operator's own position is the start.
	at     int
	err    error
	budget DecodeBudget
	bound  *docBound // set by Document.ContentScanner; SetDecodeBudget cannot shed it
	// opm accounts for what the operation being read has built so far (its
	// operands and an inline image's dictionary); lastCost is what the last
	// operation emitted cost.
	opm      *parseMeter
	lastCost int64
}

// maxOperationCost bounds what the operands of ONE operation may retain: a
// TJ array of a million numbers is 60 MB of objects from 2 MB of text, and the
// operands wait for an operator that may never come. Real operands are a few
// hundred bytes; the largest legitimate ones (a long TJ) are a few hundred KB.
const maxOperationCost = 32 << 20

// costOperation is what one Operation holds besides its operands (the struct,
// the operator string, its slot); opsParseFactor bounds the whole list at that
// many times the decode ceiling.
const (
	costOperation  = 160
	opsParseFactor = 16
)

// NewContentScanner reads operations from a decoded content stream.
func NewContentScanner(data []byte) *ContentScanner {
	//budgetgate:ok one meter per scanner, made once and reset per operation: operands are released at each operator, and the list a caller keeps is bounded by OperationsBudget
	m := newParseMeter(maxOperationCost, nil)
	return &ContentScanner{lex: newLexer(data, 0, m), opm: m, at: -1}
}

// SetDecodeBudget sets the budget under which the scanner decodes inline images
// while it looks for where they end (see [DecodeBudget]). The trial decodes of
// all the candidate EI keywords of one image share the budget's Limit, and each
// is charged to its hook. [Document.PageOperations] installs the document's.
//
// A zero field of b means the default for that field, never "unlimited": a zero
// Limit is [DefaultDecodeLimit], and a nil Charge is the document's hook on a
// scanner made by [Document.ContentScanner] (none on a bare one). A scanner
// made by a Document stays bound to its delivery ceiling and to the limit it
// was made with whatever b says: b can narrow its Limit and replace its hook,
// never shed them.
func (s *ContentScanner) SetDecodeBudget(b DecodeBudget) {
	if s.bound != nil {
		b = s.bound.apply(b)
	}
	s.budget = b
}

// docBound is what a [Document.ContentScanner] keeps of its document that no
// SetDecodeBudget can unset.
type docBound struct {
	limit   int64             // the most one filter may produce
	deliver func(int64) error // the delivery ceiling's charge
	hook    func(int64) error // the document budget's hook, or nil
}

// apply is b as a bound scanner may hold it: its Limit no larger than the
// bound's, the delivery charge always paid, the document's hook where b has none.
func (k *docBound) apply(b DecodeBudget) DecodeBudget {
	out := DecodeBudget{Limit: min(k.limit, b.limit())}
	hook := k.hook
	if b.Charge != nil {
		hook = b.Charge
	}
	out.Charge = func(n int64) error {
		if err := k.deliver(n); err != nil {
			return err
		}
		if hook != nil {
			return hook(n)
		}
		return nil
	}
	return out
}

// Err reports the first malformed token the scan stepped over, if any.
func (s *ContentScanner) Err() error { return s.err }

// Next returns the next operation, and false once the stream is exhausted.
func (s *ContentScanner) Next() (Operation, bool) {
	for {
		t, err := s.lex.next()
		if err != nil {
			s.note(err)
			// Step over the byte that would not parse and carry on. A refused
			// account is sticky and answers next() before any work, so stepping
			// to the end of the stream costs one comparison per byte, not a
			// scan: no special case is needed to stop the quadratic walk.
			if s.lex.pos < len(s.lex.buf) {
				s.lex.pos++
				continue
			}
			return Operation{}, false
		}
		if t.kind == tokEOF {
			return Operation{}, false
		}
		if t.kind != tokKeyword {
			s.operand(t)
			continue
		}
		switch string(t.text) {
		case "true":
			s.mark(t.pos)
			s.pending = append(s.pending, Bool(true))
			continue
		case "false":
			s.mark(t.pos)
			s.pending = append(s.pending, Bool(false))
			continue
		case "null":
			s.mark(t.pos)
			s.pending = append(s.pending, Null{})
			continue
		case "BI":
			img, err := s.inlineImage()
			if err != nil {
				s.note(err)
				return Operation{}, false
			}
			return s.emit("BI", img, t.pos), true
		}
		return s.emit(string(t.text), nil, t.pos), true
	}
}

// mark remembers where the operands waiting for an operator began. Only the
// FIRST matters: an operation's start is the start of its first operand.
func (s *ContentScanner) mark(pos int) {
	if s.at < 0 {
		s.at = pos
	}
}

// operand parses one operand, an already-read token starting it.
func (s *ContentScanner) operand(t token) {
	s.mark(t.pos)
	p := &parser{lex: s.lex}
	o, err := p.parseFrom(t)
	s.lex = p.lex
	if err != nil {
		s.note(err)
		if s.lex.pos < len(s.lex.buf) {
			s.lex.pos++
		}
		return
	}
	// Operands wait for an operator that may never come: a megabyte of "0 " is a
	// million objects held for nothing. No operator takes more than a few
	// operands, so the first maxOperands are kept and the rest are stepped over.
	if len(s.pending) >= maxOperands {
		s.note(fmt.Errorf("reader: more than %d operands wait for an operator", maxOperands))
		return
	}
	s.pending = append(s.pending, o)
}

// maxOperands is how many operands one operation keeps. The longest operator in
// the specification takes six. A variable so that a test can lower it.
var maxOperands = 4096

// emit finishes an operation and clears the operands waiting for it. opPos is
// where the operator's own token began, which is the operation's start when no
// operands preceded it.
func (s *ContentScanner) emit(op string, img *InlineImage, opPos int) Operation {
	start := s.at
	if start < 0 {
		start = opPos
	}
	out := Operation{
		Operator: op, Operands: s.pending, Image: img,
		// ⛔ End is the lexer's position and not opPos plus the operator's
		// length: an inline image's operator token is "BI" and its operation
		// runs to the EI three keywords later, so measuring from the operator
		// would put the end in the middle of the image's data.
		Start: start, End: s.lex.pos,
	}
	s.pending, s.at = nil, -1
	s.lastCost = maxOperationCost - s.opm.left
	s.opm.left, s.opm.pending, s.opm.refused = maxOperationCost, 0, nil
	return out
}

// note keeps the first error the scan met, except that a refusal (a budget or a
// size ceiling) always replaces a syntax error noted before it: a stray ")"
// ahead of a bomb must not hide that the bomb was refused.
func (s *ContentScanner) note(err error) {
	if s.err == nil || (isRefusal(err) && !isRefusal(s.err)) {
		s.err = err
	}
}

// isRefusal reports whether err is a budget refusal and not damage.
func isRefusal(err error) bool { return errors.Is(err, ErrOverBudget) }

// inlineImage reads the dictionary after BI and the data after ID.
func (s *ContentScanner) inlineImage() (*InlineImage, error) {
	d := Dict{}
	for {
		t, err := s.lex.next()
		if err != nil {
			return nil, err
		}
		if t.kind == tokEOF {
			return nil, &SyntaxError{t.pos, "an inline image has no ID"}
		}
		if t.kind == tokKeyword && string(t.text) == "ID" {
			break
		}
		if t.kind != tokName {
			return nil, &SyntaxError{t.pos, "an inline image key is not a name"}
		}
		p := &parser{lex: s.lex}
		v, err := p.parseObject()
		s.lex = p.lex
		if err != nil {
			return nil, err
		}
		d[Name(t.text)] = v
	}
	// Exactly one white-space byte separates ID from the data.
	if s.lex.pos < len(s.lex.buf) && isSpace(s.lex.buf[s.lex.pos]) {
		s.lex.pos++
	}
	start := s.lex.pos
	end, err := inlineImageEndBudget(s.lex.buf, start, d, s.budget)
	if err != nil {
		return nil, err
	}
	raw := s.lex.buf[start:end]
	s.lex.pos = end
	// Step over the EI that follows.
	for s.lex.pos < len(s.lex.buf) && isSpace(s.lex.buf[s.lex.pos]) {
		s.lex.pos++
	}
	if bytes.HasPrefix(s.lex.buf[s.lex.pos:], []byte("EI")) {
		s.lex.pos += 2
	}
	return &InlineImage{Dict: d, Raw: raw}, nil
}

// Operations tokenises a whole content stream. The error it returns describes
// what did not parse; the operations it returns are still worth having.
func Operations(data []byte) ([]Operation, error) {
	return OperationsBudget(data, DecodeBudget{})
}

// OperationsBudget is [Operations] with the decoding of inline images charged to
// b.
func OperationsBudget(data []byte, b DecodeBudget) ([]Operation, error) {
	s := NewContentScanner(data)
	s.budget = b
	return collectOperations(s, b)
}

// ContentScanner reads operations from content this document decoded, with the
// trial decodes of its inline images bound to the document: the budget in force
// limits each image, and every decoded byte is charged to the delivery ceiling
// and to the budget's hook. This is the constructor for every consumer of a
// Document; [NewContentScanner] is the unbound one, for content that has no
// document.
func (d *Document) ContentScanner(data []byte) *ContentScanner {
	s := NewContentScanner(data)
	b := d.budget
	hook := b.Charge
	if left := d.deliveryCeiling() - d.delivered; deliveryOn && left+1 < b.limit() {
		b.Limit = max(left+1, 1)
	}
	deliver := func(n int64) error {
		if deliveryOn {
			d.delivered += n
			if d.delivered > d.deliveryCeiling() {
				return d.deliveryRefusal()
			}
		}
		return nil
	}
	s.bound = &docBound{limit: b.limit(), deliver: deliver, hook: hook}
	s.SetDecodeBudget(DecodeBudget{})
	return s
}

// collectOperations reads every operation s yields, under the ceiling on what
// they retain that b gives.
func collectOperations(s *ContentScanner, b DecodeBudget) ([]Operation, error) {
	var out []Operation
	// The operations are all kept, so what they retain is bounded by the
	// budget's ceiling: their operands, plus the slot each takes in the list.
	// Streaming through Next retains one operation at a time and is not
	// bounded here. The hook is not called: it counts decoded bytes.
	left := opsParseFactor * b.limit()
	for {
		op, ok := s.Next()
		if !ok {
			return out, s.Err()
		}
		cost := s.lastCost + costOperation
		left -= cost
		if left < 0 {
			return out, fmt.Errorf("reader: parsed operations exceed their budget: %w", ErrOverBudget)
		}
		out = append(out, op)
	}
}

// PageContent returns the decoded content stream of the i'th page, counting
// from one. A page whose /Contents is an array has its streams joined, as the
// specification requires, with a newline between them.
//
// A content stream whose filters cannot be applied contributes what could be
// salvaged from it rather than failing the page, which is what a renderer
// needs; the error is for a page that is not there at all.
// [Document.PageContentDecoded] says whether any salvaging happened.
func (d *Document) PageContent(i int) ([]byte, error) {
	dec, err := d.PageContentDecoded(i)
	return dec.Data, err
}

// PageContentDecoded is [Document.PageContent] with the outcome of the decode
// attached: [Decoded.Recovered] reports that at least one of the page's content
// streams could not be decoded cleanly, and [Decoded.Cause] says why.
func (d *Document) PageContentDecoded(i int) (Decoded, error) {
	return d.PageContentDecodedLimit(i, maxDecodedSize)
}

// PageContentDecodedLimit is [Document.PageContentDecoded] with a ceiling on
// the whole page: the decoded streams of its /Contents together never hold more
// than limit bytes, and a stream that would pass what is left is cut short while
// it inflates, with [Decoded.Recovered] set. A limit below 1 means the package's
// own cap on a single stream.
func (d *Document) PageContentDecodedLimit(i int, limit int64) (Decoded, error) {
	page, err := d.Page(i)
	if err != nil {
		return Decoded{}, err
	}
	if limit < 1 || limit > maxDecodedSize {
		limit = maxDecodedSize
	}
	return d.contentOf(page, limit)
}

// contentOf decodes a page's /Contents, whether one stream or several, up to
// limit bytes in all.
func (d *Document) contentOf(page Dict, limit int64) (Decoded, error) {
	o, err := d.Resolve(page.Get("Contents"))
	if err != nil {
		return Decoded{}, err
	}
	switch v := o.(type) {
	case *Stream:
		return d.decodedContent(v, limit)
	case Array:
		var out Decoded
		for _, e := range v {
			left := limit - int64(len(out.Data))
			if left < 1 {
				if !out.Recovered {
					out.Recovered = true
					out.Cause = fmt.Errorf("reader: the page's content exceeds %d bytes", limit)
				}
				break
			}
			eo, err := d.Resolve(e)
			if err != nil {
				return Decoded{}, err
			}
			s, ok := ToStream(eo)
			if !ok {
				continue
			}
			part, err := d.decodedContent(s, left)
			if err != nil {
				return Decoded{}, err
			}
			if part.Recovered && !out.Recovered {
				out.Recovered, out.Cause, out.Filter = true, part.Cause, part.Filter
				out.Undecoded = part.Undecoded
			}
			if len(part.Data) == 0 {
				continue
			}
			if len(out.Data) > 0 {
				out.Data = append(out.Data, '\n')
			}
			out.Data = append(out.Data, part.Data...)
		}
		return out, nil
	}
	return Decoded{}, nil
}

// decodedContent decodes one content stream. An image filter has no business
// being there, so the bytes it holds are not content: they are reported as
// salvage, not handed over as if they could be tokenised.
//
// EVERY delivery is charged to the document, hit or miss, whatever its size:
// the memo is a speed-up and never the bound. What a consumer does with the
// bytes it is handed is proportional to them, so the bytes delivered are what
// the document's work is bounded by (see [Document.deliveryCeiling]).
func (d *Document) decodedContent(s *Stream, limit int64) (Decoded, error) {
	if m := &d.content; contentMemoOn && m.s == s && m.limit == limit {
		// A hit decodes nothing, so nothing was charged in flight: charge here.
		if err := d.deliver(int64(len(m.dec.Data)), true); err != nil {
			return Decoded{}, err
		}
		return m.dec, nil
	}
	dec, err := d.decodeCharged(s, limit)
	if err != nil {
		return Decoded{}, err
	}
	if dec.Image != "" {
		return Decoded{
			Undecoded: dec.Data,
			Recovered: true,
			Filter:    dec.Image,
			Cause:     fmt.Errorf("reader: a content stream is filtered as an image (/%s)", dec.Image),
		}, nil
	}
	if len(dec.Data) >= contentMemoMin {
		d.content = contentMemo{s: s, limit: limit, dec: dec}
	}
	return dec, nil
}

// Delivery bound. The decoded content a document hands out, in all, may not
// pass deliveryFactor times the file plus deliveryFloor. A legitimate file
// compresses content about 10:1 and delivers each stream about once per page
// (a shared template once per page that names it), so 32x leaves three times
// that headroom; the floor lets a tiny file deliver a few pages' worth, and
// stays far below what a 30 KB file can ask for by sharing one stream.
const (
	deliveryFactor = 32
	deliveryFloor  = 8 << 20
)

// deliveryOn is false only in the test that shows the charge is what holds.
var deliveryOn = true

// deliveryCeiling is the most decoded content the document delivers.
func (d *Document) deliveryCeiling() int64 {
	return deliveryFactor*int64(len(d.buf)) + deliveryFloor
}

// deliveryRefusal is the one error a document over its delivery ceiling gives.
func (d *Document) deliveryRefusal() error {
	return fmt.Errorf("reader: the content delivered passes %d bytes for this file: %w", d.deliveryCeiling(), ErrOverBudget)
}

// deliver charges n delivered bytes before the consumer sees them. hook says
// whether the budget's own hook has not yet heard of them (a memo hit; a decode
// reported them to it in flight).
func (d *Document) deliver(n int64, hook bool) error {
	if !deliveryOn {
		return nil
	}
	d.delivered += n
	if d.delivered > d.deliveryCeiling() {
		return d.deliveryRefusal()
	}
	if hook && d.budget.Charge != nil && n > 0 {
		if err := d.budget.Charge(n); err != nil {
			return fmt.Errorf("%w: %w", ErrOverBudget, err)
		}
	}
	return nil
}

// contentMemoMin is the size from which a decoded content stream is remembered:
// smaller ones cost less to decode again than to keep.
const contentMemoMin = 64 << 10

// contentMemoOn is false only in the test that shows the memo is what holds.
var contentMemoOn = true

// A contentMemo is the last large content stream that was decoded. Pages that
// SHARE one stream (a /Contents several pages name) used to inflate it once per
// page, whatever the file's size said about the cost; they now inflate it once.
// The bytes are shared and must be treated as read-only, as every caller of
// the page-content accessors already does.
type contentMemo struct {
	s     *Stream
	limit int64
	dec   Decoded
}

// PageOperations tokenises the i'th page's content stream, counting from one.
func (d *Document) PageOperations(i int) ([]Operation, error) {
	data, err := d.PageContent(i)
	if err != nil {
		return nil, err
	}
	// The refusal is reported with the operations read before it: a page cut
	// short by the budget is not a page that was read.
	ops, err := collectOperations(d.ContentScanner(data), d.budget)
	if errors.Is(err, ErrOverBudget) {
		return ops, err
	}
	return ops, nil
}
