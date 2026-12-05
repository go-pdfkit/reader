package reader

import (
	"bytes"
	"fmt"
	"strconv"
)

// A parser turns the token stream into objects. resolve is consulted only for
// a stream's /Length, which files are allowed to store indirectly.
type parser struct {
	lex     lexer
	resolve Resolver
	depth   int // arrays and dictionaries currently open
	m       *parseMeter
}

// Upper estimates, in bytes, of what the parser retains for each kind of
// object. They are deliberately above the measured figures (an interface
// word, its boxed value, a slice's doubling slack, a map bucket) so that a
// charge is never less than what is held.
const (
	costScalar    = 32 // an object in an interface, boxed
	costSlot      = 32 // an array element's slot, with append's slack
	costArrayBase = 48
	costDictBase  = 64
	costDictEntry = 96 // a map entry, before the key's own bytes

	parseChargeChunk = 64 << 10
)

// A parseMeter bounds and accounts for what one run of parsing retains. The
// parser charges BEFORE it builds each node, so a hostile stream is refused
// while it is being read, not after the graph exists. Nil means unmetered,
// which is only used for input the file's own size already bounds.
type parseMeter struct {
	left    int64
	charge  func(int64) error
	pending int64
}

// errParsedOverBudget is one value, not one per refusal: a scanner that steps
// over a refused operand and meets a million more would otherwise allocate an
// error for each.
var errParsedOverBudget = fmt.Errorf("reader: parsed objects exceed their budget: %w", ErrOverBudget)

func newParseMeter(limit int64, charge func(int64) error) *parseMeter {
	return &parseMeter{left: limit, charge: charge}
}

// spend accounts for n bytes about to be retained. The hook is called in
// chunks, so a refusal can overshoot by at most one chunk of nodes.
func (m *parseMeter) spend(n int64) error {
	// A refused charge leaves the meter as it was: what was refused is not
	// retained, and a caller that wrongly goes on is judged by the next node
	// on its own cost, not by a meter already poisoned.
	m.left -= n
	if m.left < 0 {
		m.left += n
		return errParsedOverBudget
	}
	m.pending += n
	if m.pending >= parseChargeChunk {
		return m.flush()
	}
	return nil
}

// flush hands what has not been charged yet to the hook.
func (m *parseMeter) flush() error {
	n := m.pending
	m.pending = 0
	if m.charge != nil && n > 0 {
		if err := m.charge(n); err != nil {
			return fmt.Errorf("%w: %w", ErrOverBudget, err)
		}
	}
	return nil
}

func (p *parser) spend(n int64) error {
	if p.m == nil {
		return nil
	}
	return p.m.spend(n)
}

// maxParseDepth bounds how deeply arrays and dictionaries may nest. The
// parser recurses once per level, and a Go stack overflow is a fatal error no
// recover can catch, so the bound lives in the parser itself and every entry
// point (ParseObject, object streams, xref, the content scanner) inherits it.
// Real files nest a handful of levels; the ISO 32000-1 Annex C limit is 32.
const maxParseDepth = 256

// ParseObject parses a single direct object from the start of b and reports how
// many bytes it consumed.
func ParseObject(b []byte) (Object, int, error) {
	p := &parser{lex: lexer{buf: b}}
	o, err := p.parseObject()
	if err != nil {
		return nil, 0, err
	}
	return o, p.lex.pos, nil
}

// ParseIndirectObject parses "N G obj … endobj" from the start of b, returning
// the reference it defines, the object itself, and how many bytes it consumed.
// A stream's /Length may be an indirect reference; resolve supplies it, and a
// nil or unhelpful resolve falls back to scanning for the endstream keyword.
func ParseIndirectObject(b []byte, resolve Resolver) (Ref, Object, int, error) {
	p := &parser{lex: lexer{buf: b}, resolve: resolve}
	num, err := p.expectUint("object number")
	if err != nil {
		return Ref{}, nil, 0, err
	}
	gen, err := p.expectUint("generation number")
	if err != nil {
		return Ref{}, nil, 0, err
	}
	if err := p.expectKeyword("obj"); err != nil {
		return Ref{}, nil, 0, err
	}
	ref := Ref{Num: num, Gen: gen}
	// An indirect object may have no value at all — "7 0 obj endobj" —
	// which the corpus does contain. Its value is null.
	if p.accept("endobj") {
		return ref, Null{}, p.lex.pos, nil
	}
	obj, err := p.parseObject()
	if err != nil {
		return ref, nil, 0, err
	}
	obj, err = p.maybeStream(obj)
	if err != nil {
		return ref, nil, 0, err
	}
	p.accept("endobj")
	return ref, obj, p.lex.pos, nil
}

// expectUint reads a non-negative integer token.
func (p *parser) expectUint(what string) (int, error) {
	t, err := p.lex.next()
	if err != nil {
		return 0, err
	}
	if t.kind != tokInteger || t.i < 0 {
		return 0, &SyntaxError{t.pos, what + " expected"}
	}
	return int(t.i), nil
}

// expectKeyword requires the given keyword next.
func (p *parser) expectKeyword(kw string) error {
	t, err := p.lex.next()
	if err != nil {
		return err
	}
	if t.kind != tokKeyword || string(t.text) != kw {
		return &SyntaxError{t.pos, strconv.Quote(kw) + " expected"}
	}
	return nil
}

// accept consumes the keyword if it is next, and reports whether it was.
func (p *parser) accept(kw string) bool {
	save := p.lex.pos
	t, err := p.lex.next()
	if err == nil && t.kind == tokKeyword && string(t.text) == kw {
		return true
	}
	p.lex.pos = save
	return false
}

// maybeStream turns a dictionary followed by the stream keyword into a Stream.
func (p *parser) maybeStream(obj Object) (Object, error) {
	save := p.lex.pos
	t, err := p.lex.next()
	if err != nil || t.kind != tokKeyword || string(t.text) != "stream" {
		p.lex.pos = save
		return obj, nil
	}
	d, ok := obj.(Dict)
	if !ok {
		return nil, &SyntaxError{t.pos, "stream keyword after a " + obj.Kind().String()}
	}
	return p.readStream(d, t.pos)
}

// readStream extracts the bytes between stream and endstream. The declared
// /Length is trusted only when endstream really does follow it — producers get
// it wrong often enough that the scan below is the common path, not the
// exception.
func (p *parser) readStream(d Dict, kwPos int) (Object, error) {
	b := p.lex.buf
	i := p.lex.pos
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	if i < len(b) && b[i] == '\r' {
		i++
	}
	if i < len(b) && b[i] == '\n' {
		i++
	}
	start := i
	if n, ok := p.streamLength(d); ok && start+n <= len(b) {
		if end := endstreamAt(b, start+n); end >= 0 {
			p.lex.pos = end
			return &Stream{Dict: d, Raw: b[start : start+n]}, nil
		}
	}
	j := bytes.Index(b[start:], []byte("endstream"))
	if j < 0 {
		return nil, &SyntaxError{kwPos, "unterminated stream"}
	}
	end := start + j
	p.lex.pos = end + len("endstream")
	// The end-of-line that precedes endstream belongs to the file, not to the
	// stream's data.
	if end > start && b[end-1] == '\n' {
		end--
	}
	if end > start && b[end-1] == '\r' {
		end--
	}
	return &Stream{Dict: d, Raw: b[start:end]}, nil
}

// streamLength reads /Length, following an indirect reference when it can.
func (p *parser) streamLength(d Dict) (int, bool) {
	o, err := Resolve(d.Get("Length"), p.resolve)
	if err != nil {
		return 0, false
	}
	n, ok := ToInt(o)
	if !ok || n < 0 {
		return 0, false
	}
	return int(n), true
}

// endstreamAt reports the offset just past an endstream keyword that follows
// white-space at i, or -1 when something else is there.
func endstreamAt(b []byte, i int) int {
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	if bytes.HasPrefix(b[i:], []byte("endstream")) {
		return i + len("endstream")
	}
	return -1
}

// parseObject reads one object.
func (p *parser) parseObject() (Object, error) {
	t, err := p.lex.next()
	if err != nil {
		return nil, err
	}
	return p.parseFrom(t)
}

// parseFrom reads the object that starts with an already-read token.
func (p *parser) parseFrom(t token) (Object, error) {
	switch t.kind {
	case tokEOF:
		return nil, &SyntaxError{t.pos, "unexpected end of input"}
	case tokInteger:
		if err := p.spend(costScalar); err != nil {
			return nil, err
		}
		return p.maybeRef(t)
	case tokReal:
		if err := p.spend(costScalar); err != nil {
			return nil, err
		}
		return Real(t.f), nil
	case tokString:
		if err := p.spend(costScalar + int64(len(t.text))); err != nil {
			return nil, err
		}
		return String(t.text), nil
	case tokName:
		if err := p.spend(costScalar + int64(len(t.text))); err != nil {
			return nil, err
		}
		return Name(t.text), nil
	case tokArrayOpen, tokDictOpen:
		if p.depth >= maxParseDepth {
			return nil, &SyntaxError{t.pos, "objects nested too deeply"}
		}
		base := int64(costArrayBase)
		if t.kind == tokDictOpen {
			base = costDictBase
		}
		if err := p.spend(base); err != nil {
			return nil, err
		}
		p.depth++
		var o Object
		var err error
		if t.kind == tokArrayOpen {
			o, err = p.parseArray()
		} else {
			o, err = p.parseDict()
		}
		p.depth--
		return o, err
	case tokKeyword:
		switch string(t.text) {
		case "true":
			return Bool(true), p.spend(costScalar)
		case "false":
			return Bool(false), p.spend(costScalar)
		case "null":
			return Null{}, p.spend(costScalar)
		}
		return nil, &SyntaxError{t.pos, "unexpected keyword " + strconv.Quote(string(t.text))}
	}
	return nil, &SyntaxError{t.pos, "unexpected token"}
}

// maybeRef decides between the integer just read and the "N G R" that starts
// the same way. Only two tokens of lookahead separate them.
func (p *parser) maybeRef(t token) (Object, error) {
	save := p.lex.pos
	if t.i >= 0 {
		if t2, err := p.lex.next(); err == nil && t2.kind == tokInteger && t2.i >= 0 {
			if t3, err := p.lex.next(); err == nil && t3.kind == tokKeyword && string(t3.text) == "R" {
				return Ref{Num: int(t.i), Gen: int(t2.i)}, nil
			}
		}
	}
	p.lex.pos = save
	return Integer(t.i), nil
}

// parseArray reads the body of an array, the opening bracket already consumed.
func (p *parser) parseArray() (Object, error) {
	arr := Array{}
	for {
		t, err := p.lex.next()
		if err != nil {
			return nil, err
		}
		switch t.kind {
		case tokArrayClose:
			return arr, nil
		case tokEOF:
			return nil, &SyntaxError{t.pos, "unterminated array"}
		}
		if err := p.spend(costSlot); err != nil {
			return nil, err
		}
		o, err := p.parseFrom(t)
		if err != nil {
			return nil, err
		}
		arr = append(arr, o)
	}
}

// parseDict reads the body of a dictionary, "<<" already consumed.
func (p *parser) parseDict() (Object, error) {
	d := Dict{}
	for {
		t, err := p.lex.next()
		if err != nil {
			return nil, err
		}
		switch t.kind {
		case tokDictClose:
			return d, nil
		case tokEOF:
			return nil, &SyntaxError{t.pos, "unterminated dictionary"}
		case tokName:
		default:
			return nil, &SyntaxError{t.pos, "dictionary key is a " + t.kind.describe() + ", not a name"}
		}
		if err := p.spend(costDictEntry + int64(len(t.text))); err != nil {
			return nil, err
		}
		v, err := p.parseObject()
		if err != nil {
			return nil, err
		}
		d[Name(t.text)] = v
	}
}

// describe names a token kind for an error message.
func (k tokKind) describe() string {
	switch k {
	case tokInteger, tokReal:
		return "number"
	case tokString:
		return "string"
	case tokArrayOpen, tokArrayClose:
		return "bracket"
	case tokDictOpen, tokDictClose:
		return "dictionary delimiter"
	case tokBraceOpen, tokBraceClose:
		return "brace"
	case tokKeyword:
		return "keyword"
	}
	return "token"
}
