package reader

import (
	"bytes"
	"fmt"
	"strconv"
)

// A parser turns the token stream into objects. resolve is consulted only for
// a stream's /Length, which files are allowed to store indirectly.
type parser struct {
	lex     lexer // carries the account: parser.spend draws from lex.m
	resolve Resolver
	depth   int // arrays and dictionaries currently open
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
// which no longer exists: every lexer carries one, and the public entries take
// a default account.
type parseMeter struct {
	left    int64
	charge  func(int64) error
	pending int64
	// refused is set by the first refusal and stays: an account that has said
	// no says no to every later request BEFORE any work is done for it. Without
	// that, a caller that swallows the error (the rebuild's `o, _ := d.Get`) goes
	// on asking, and each ask scans its object in full before being refused —
	// the walk the account exists to stop, merely starting later.
	refused error
	// asked counts the requests made of an account after it refused: the work a
	// caller did for a refusal it had not heard. A parser that stops at the first
	// refusal leaves it at zero; a test reads it to tell a check that was made
	// from one the account's own memory made harmless.
	asked int
	// guessed is set when a stream's data was found by searching for endstream,
	// its /Length being absent or wrong.
	guessed bool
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
	if m.refused != nil {
		m.asked++
		return m.refused
	}
	// A refused charge leaves the balance as it was: what was refused is not
	// retained. The refusal itself is remembered (see refused).
	m.left -= n
	if m.left < 0 {
		m.left += n
		m.refused = errParsedOverBudget
		return m.refused
	}
	m.pending += n
	if m.pending >= parseChargeChunk {
		return m.flush()
	}
	return nil
}

// flush hands what has not been charged yet to the hook.
func (m *parseMeter) flush() error {
	if m.refused != nil {
		return m.refused
	}
	n := m.pending
	m.pending = 0
	if m.charge != nil && n > 0 {
		if err := m.charge(n); err != nil {
			m.refused = fmt.Errorf("%w: %w", ErrOverBudget, err)
			return m.refused
		}
	}
	return nil
}

func (p *parser) spend(n int64) error { return p.lex.m.spend(n) }

// publicParseLimit is the account a call to [ParseObject] or
// [ParseIndirectObject] gets when it is not made on behalf of a Document: what
// one such call may scan and build, together. A Document's own parses draw on
// the Document's account instead. It is linear in the input: no node costs more
// than 128 bytes per byte of text that makes it, so a legitimate parse never
// meets it, and a hostile one cannot build more than 128 times its input.
func publicParseLimit(b []byte) int64 { return 128*int64(len(b)) + 4<<10 }

// maxParseDepth bounds how deeply arrays and dictionaries may nest. The
// parser recurses once per level, and a Go stack overflow is a fatal error no
// recover can catch, so the bound lives in the parser itself and every entry
// point (ParseObject, object streams, xref, the content scanner) inherits it.
// Real files nest a handful of levels; the ISO 32000-1 Annex C limit is 32.
const maxParseDepth = 256

// ParseObject parses a single direct object from the start of b and reports how
// many bytes it consumed.
func ParseObject(b []byte) (Object, int, error) {
	return parseObjectWith(b, newParseMeter(publicParseLimit(b), nil)) //budgetgate:ok the public entry's own small account, one per call
}

// parseObjectWith is ParseObject drawing from the given account.
func parseObjectWith(b []byte, m *parseMeter) (Object, int, error) {
	p := &parser{lex: newLexer(b, 0, m)}
	o, err := p.parseObject()
	if err != nil {
		return nil, 0, err
	}
	// A lookahead (the "N G R" of a reference) steps over a refusal as it would
	// over a token that is not there; the account remembers it, and a parse
	// that ran on an account that refused is not a success.
	if m.refused != nil {
		return nil, 0, m.refused
	}
	return o, p.lex.pos, nil
}

// ParseIndirectObject parses "N G obj … endobj" from the start of b, returning
// the reference it defines, the object itself, and how many bytes it consumed.
// A stream's /Length may be an indirect reference; resolve supplies it, and a
// nil or unhelpful resolve falls back to scanning for the endstream keyword.
func ParseIndirectObject(b []byte, resolve Resolver) (Ref, Object, int, error) {
	return parseIndirectWith(b, resolve, newParseMeter(publicParseLimit(b), nil)) //budgetgate:ok the public entry's own small account, one per call
}

// parseIndirectWith is ParseIndirectObject drawing from the given account.
func parseIndirectWith(b []byte, resolve Resolver, m *parseMeter) (Ref, Object, int, error) {
	p := &parser{lex: newLexer(b, 0, m), resolve: resolve}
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
	// accept, maybeStream's keyword probe and the reference lookahead all step
	// over a refusal as over a token that is not there; the account remembers
	// it, and an object read on an account that refused is not a success.
	if m.refused != nil {
		return ref, nil, 0, m.refused
	}
	return ref, obj, p.lex.pos, nil
}

// expectUint reads a non-negative integer token.
func (p *parser) expectUint(what string) (int, error) {
	t, err := p.lex.next()
	if err != nil {
		return 0, err
	}
	if t.kind != tokInteger || t.i < 0 || t.i > intCeiling {
		return 0, &SyntaxError{t.pos, what + " expected"}
	}
	return int(t.i), nil
}

// intCeiling is the largest integer token that int holds. On a 32-bit platform
// int(t.i) of 4294967297 is 1, which names another object; a number past it is
// refused as a syntax error and never truncated. It is a variable so a 64-bit
// test can lower it to what a 32-bit build would have.
var intCeiling = int64(^uint(0) >> 1)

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
	// Those spaces and tabs are a scan the lexer did not make, and many objects
	// can name the same run of them: it is charged like the ones below.
	if err := p.spend(int64(i - p.lex.pos)); err != nil {
		return nil, err
	}
	if i < len(b) && b[i] == '\r' {
		i++
	}
	if i < len(b) && b[i] == '\n' {
		i++
	}
	start := i
	if err := p.spend(costDictBase); err != nil { // the Stream node
		return nil, err
	}
	// Compared as int64 and never as start+n: /Length is the file's number, and
	// near MaxInt64 the sum wraps (and on 32-bit the conversion truncates).
	if n64, ok := p.streamLength(d); ok && n64 <= int64(len(b)-start) {
		n := int(n64)
		// The white-space before the keyword is a scan too, and many streams can
		// name the same run of it: it is charged like the search below.
		from := start + n
		kw := from
		for kw < len(b) && isSpace(b[kw]) {
			kw++
		}
		if err := p.spend(int64(kw - from)); err != nil {
			return nil, err
		}
		if end := endstreamAt(b, kw); end >= 0 {
			p.lex.pos = end
			return &Stream{Dict: d, Raw: b[start : start+n]}, nil
		}
	}
	j := bytes.Index(b[start:], []byte("endstream"))
	// The search reads every byte up to the keyword, or to the end of the
	// buffer when there is none: that is a scan like any other and is charged
	// like one, so K objects each searching to the end of the file pay K times.
	scanned := int64(len(b) - start)
	if j >= 0 {
		scanned = int64(j) + int64(len("endstream"))
	}
	if err := p.spend(scanned); err != nil {
		return nil, err
	}
	if j < 0 {
		return nil, &SyntaxError{kwPos, "unterminated stream"}
	}
	end := start + j
	p.lex.m.guessed = true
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
func (p *parser) streamLength(d Dict) (int64, bool) {
	o, err := Resolve(d.Get("Length"), p.resolve)
	if err != nil {
		return 0, false
	}
	n, ok := ToInt(o)
	if !ok || n < 0 {
		return 0, false
	}
	return n, true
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
	if t.i >= 0 && t.i <= intCeiling {
		if t2, err := p.lex.next(); err == nil && t2.kind == tokInteger && t2.i >= 0 && t2.i <= intCeiling {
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
