package reader

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
)

// maxDecodedSize is the budget a decode gets when nobody names one: see
// [DefaultDecodeLimit] for why it is 64 MiB and not the 1 GiB it was before
// v0.23.0. A few hundred bytes of Flate can name gigabytes, and a reader that
// runs in a browser tab must refuse rather than fill the heap. Tests lower it.
var maxDecodedSize int64 = DefaultDecodeLimit

// ImageFilter reports whether a filter yields an encoded image rather than a
// byte stream. [Decode] stops at one of these and hands the caller the still
// encoded bytes, because decoding them is an image decoder's job.
//
// /CCITTFaxDecode was on this list and is not any more. It does not carry an
// image with its own idea of how many components it has and how deep they are,
// the way DCT and JPX do: it produces bilevel samples, one bit a pixel, and the
// stream dictionary says what they mean. That is a byte stream, so it is a
// filter — and decoding it here means every caller gets it rather than each
// writing its own. See ccitt.go.
func ImageFilter(n Name) bool {
	switch n {
	case "DCTDecode", "DCT", "JPXDecode", "JBIG2Decode":
		return true
	}
	return false
}

// A Decoded is the outcome of applying a stream's filter chain, including the
// outcome of a chain that could not be finished.
//
// The point of the type is that a caller can tell the three outcomes apart
// without having to be careful. Bytes a filter decoded and bytes no filter
// decoded arrive in different fields, so the second kind cannot be painted as
// samples or tokenised as content by a caller that forgot to check a flag.
type Decoded struct {
	// Data is what the chain decoded. A recovered decode leaves fewer bytes
	// here than the stream meant to carry, but they are bytes of the kind it
	// meant to carry: Data never holds bytes that no filter has decoded.
	//
	// The one case where Data is still encoded is the deliberate one: a chain
	// that stopped at an image filter, which Image names and Recovered does
	// not flag, because stopping there is the contract.
	Data []byte

	// Undecoded holds the bytes the chain could not get past, still in the
	// encoding Filter names. It is set instead of Data — never beside it —
	// when the filter that failed produced nothing at all.
	//
	// This is where a compressed content stream, a truncated fax, or a filter
	// nobody implements ends up. A caller that wants the stream as it lies has
	// to ask for it by a name that says what it is; a caller that reads Data
	// cannot be handed it by accident. Painting undecoded bytes as a one-bit
	// image looks like a page with something on it, which is why nothing about
	// this is left to a flag.
	Undecoded []byte

	// Image names the image filter the chain stopped at, when it stopped at
	// one; Data is then the bytes still encoded in it.
	Image Name

	// Recovered says the chain could not be run to the end. A caller that must
	// not act on damaged data stops here — or calls [Decode], which refuses
	// outright.
	Recovered bool

	// Cause says why the chain stopped, and is set exactly when Recovered is.
	Cause error

	// Filter names the filter that could not be applied, when one is to blame:
	// a chain whose /Filter entry itself is unreadable blames nothing.
	Filter Name
}

// DecodeRecovering applies a stream dictionary's filter chain to raw and never
// fails. A filter that cannot be applied — corrupt Flate data, a stream that
// stops in the middle, a filter name nobody implements — ends the chain, and
// what the filters before it produced is returned with [Decoded.Recovered]
// set. That is deliberately what every other reader does: refusing the stream
// loses a page the file can still show.
//
// The salvage is always as far down the chain as the filters got, never the
// bytes as they arrived: a damaged Flate stream yields the prefix it did
// inflate, in [Decoded.Data]. A filter that produced nothing at all leaves the
// bytes in [Decoded.Undecoded] instead, still in its encoding, because that is
// what they are.
//
// Deprecated: DecodeRecovering cannot see a document's [DecodeBudget] (a
// [Resolver] is a func), so it decodes under [DefaultDecodeLimit] with no charge
// hook: a silent bypass of whatever the caller's page account says. Use
// [Document.DecodeStreamRecovering], or [DecodeRecoveringBudget] with the budget
// named explicitly.
func DecodeRecovering(d Dict, raw []byte, resolve Resolver) Decoded {
	return DecodeRecoveringLimit(d, raw, resolve, maxDecodedSize)
}

// DecodeRecoveringLimit is [DecodeRecovering] with the caller's own ceiling on
// what any one filter of the chain may produce. A caller that holds a budget
// (a renderer that has already charged part of its memory) passes what is left,
// so that a stream is refused while it inflates and not after it has been
// materialised in full. A limit below 1 or above the package's own cap of 1 GiB
// means that cap. A filter that would pass the limit fails like any other
// filter that cannot be finished: Recovered is set, Cause says what was
// exceeded, and Data holds the prefix inflated before it was stopped (Flate) or
// nothing (the other filters, whose output is judged once it is made).
//
// Deprecated: a bare limit carries no charge hook. Use [DecodeRecoveringBudget].
func DecodeRecoveringLimit(d Dict, raw []byte, resolve Resolver, limit int64) Decoded {
	if limit < 1 || limit > maxDecodedSize {
		limit = maxDecodedSize
	}
	return DecodeRecoveringBudget(d, raw, resolve, DecodeBudget{Limit: limit})
}

// DecodeRecoveringBudget is [DecodeRecovering] under a [DecodeBudget]: no filter
// of the chain produces more than the budget's Limit, and every byte a filter
// produces is passed to the budget's Charge hook before it is made. It is the
// one routine every other decode entry point ends in.
func DecodeRecoveringBudget(d Dict, raw []byte, resolve Resolver, b DecodeBudget) Decoded {
	m := newMeter(b)
	limit := m.limit
	filters, parms, err := filterChain(d, resolve)
	if err != nil {
		return Decoded{Undecoded: raw, Recovered: true, Cause: err}
	}
	data := raw
	for i, f := range filters {
		if ImageFilter(f) {
			return Decoded{Data: data, Image: f}
		}
		m.reset()
		out, err := applyFilter(f, data, parms[i], resolve, m)
		// Judged whether or not the filter also reported an error: a salvaged
		// prefix whose predictor zero-fills its last row can pass the limit by
		// up to one row beside the error that ended the stream (fuzz finding).
		if int64(len(out)) > limit {
			out, err = nil, errDecodedLimit(limit)
		}
		if err != nil {
			if len(out) == 0 {
				return Decoded{Undecoded: data, Recovered: true, Cause: err, Filter: f}
			}
			return Decoded{Data: out, Recovered: true, Cause: err, Filter: f}
		}
		data = out
	}
	return Decoded{Data: data}
}

// Decode applies a stream dictionary's filter chain to raw. It returns the
// decoded bytes and, when the chain ends in an image filter, that filter's
// name together with the bytes still encoded in it.
//
// Decode is the strict reading: a chain that cannot be run to the end is an
// error and yields no bytes. [DecodeRecovering] is the lenient one, and says
// which of the two it gave you.
//
// Deprecated: Decode cannot see a document's [DecodeBudget]; it decodes under
// [DefaultDecodeLimit] with no charge hook. Use [Document.DecodeStream] or
// [DecodeBudgeted].
func Decode(d Dict, raw []byte, resolve Resolver) ([]byte, Name, error) {
	return DecodeBudgeted(d, raw, resolve, DecodeBudget{})
}

// DecodeBudgeted is [Decode] under an explicit [DecodeBudget].
func DecodeBudgeted(d Dict, raw []byte, resolve Resolver, b DecodeBudget) ([]byte, Name, error) {
	r := DecodeRecoveringBudget(d, raw, resolve, b)
	if r.Recovered {
		return nil, "", r.Cause
	}
	return r.Data, r.Image, nil
}

// DecodeStream is Decode for a parsed stream.
//
// Deprecated: see [Decode]. Use [Document.DecodeStream].
func DecodeStream(s *Stream, resolve Resolver) ([]byte, Name, error) {
	return DecodeBudgeted(s.Dict, s.Raw, resolve, DecodeBudget{})
}

// DecodeStreamRecovering is DecodeRecovering for a parsed stream.
//
// Deprecated: see [DecodeRecovering]. Use [Document.DecodeStreamRecovering].
func DecodeStreamRecovering(s *Stream, resolve Resolver) Decoded {
	return DecodeRecoveringBudget(s.Dict, s.Raw, resolve, DecodeBudget{})
}

// filterChain reads /Filter and /DecodeParms, each of which may be a single
// value or an array, and returns them aligned.
func filterChain(d Dict, r Resolver) ([]Name, []Dict, error) {
	fo, err := Resolve(d.Get("Filter"), r)
	if err != nil {
		return nil, nil, err
	}
	var names []Name
	switch v := fo.(type) {
	case Null:
	case Name:
		names = []Name{v}
	case Array:
		if len(v) > maxFilterChain {
			return nil, nil, fmt.Errorf("reader: /Filter names %d filters, past the limit of %d", len(v), maxFilterChain)
		}
		for _, e := range v {
			eo, err := Resolve(e, r)
			if err != nil {
				return nil, nil, err
			}
			n, ok := ToName(eo)
			if !ok {
				return nil, nil, fmt.Errorf("reader: /Filter array holds a %s, not a name", eo.Kind())
			}
			names = append(names, n)
		}
	default:
		return nil, nil, fmt.Errorf("reader: /Filter is a %s, not a name or an array", fo.Kind())
	}

	parms := make([]Dict, len(names))
	po, err := Resolve(d.Get("DecodeParms"), r)
	if err != nil {
		return nil, nil, err
	}
	switch v := po.(type) {
	case Null:
	case Dict:
		if len(parms) > 0 {
			parms[0] = v
		}
	case Array:
		for i, e := range v {
			if i >= len(parms) {
				break
			}
			eo, err := Resolve(e, r)
			if err != nil {
				return nil, nil, err
			}
			if pd, ok := ToDict(eo); ok {
				parms[i] = pd
			}
		}
	default:
		return nil, nil, fmt.Errorf("reader: /DecodeParms is a %s, not a dictionary or an array", po.Kind())
	}
	return names, parms, nil
}

// applyFilter runs one filter. The abbreviated names are the ones inline
// images use; regular streams may legally carry them too.
func applyFilter(f Name, data []byte, parm Dict, r Resolver, m *meter) ([]byte, error) {
	switch f {
	case "FlateDecode", "Fl":
		out, err := flateDecodeMeter(data, m)
		if err != nil {
			return salvage(out, err, parm, r, m)
		}
		return applyPredictorMeter(out, parm, r, m)
	case "LZWDecode", "LZW":
		early := intParm(parm, "EarlyChange", 1, r)
		out, err := lzwDecodeMeter(data, early != 0, m)
		if err != nil {
			return salvage(out, err, parm, r, m)
		}
		return applyPredictorMeter(out, parm, r, m)
	case "ASCIIHexDecode", "AHx":
		return asciiHexDecodeMeter(data, m)
	case "ASCII85Decode", "A85":
		return ascii85DecodeMeter(data, m)
	case "RunLengthDecode", "RL":
		return runLengthDecodeMeter(data, m)
	case "CCITTFaxDecode", "CCF":
		return ccittDecodeMeter(data, ccittParamsOf(parm, r), m)
	case "Crypt":
		return cryptFilter(data, parm, r)
	}
	return nil, fmt.Errorf("reader: unsupported filter /%s", f)
}

// cryptFilter applies the /Crypt filter, which does not transform anything: it
// names the crypt filter a stream's bytes were encrypted with, and /Identity —
// which is also what /Crypt with no /Name means — says they were not encrypted
// at all. Either way the document that owns the stream has already dealt with
// its encryption by the time the filter chain runs, so there is nothing here
// left to undo.
//
// A /Name this reader cannot account for is reported rather than waved through,
// because the bytes would then be ciphertext that only looks like data.
func cryptFilter(data []byte, parm Dict, r Resolver) ([]byte, error) {
	o, err := Resolve(parm.Get("Name"), r)
	if err != nil {
		return nil, fmt.Errorf("reader: /Crypt filter: %w", err)
	}
	if n, ok := ToName(o); ok && n != "Identity" {
		// No bytes come back: they are ciphertext, and handing them over as
		// though the filter had run is how ciphertext gets painted.
		return nil, fmt.Errorf("reader: /Crypt filter names /%s, which this reader cannot apply", n)
	}
	return data, nil
}

// firstFilter names the first filter of a stream's chain. Only direct values
// are read: it is consulted while the file key is being established, before
// following an indirect reference is safe.
func firstFilter(d Dict) (Name, bool) {
	switch v := d.Get("Filter").(type) {
	case Name:
		return v, true
	case Array:
		if len(v) > 0 {
			n, ok := ToName(v[0])
			return n, ok
		}
	}
	return "", false
}

// firstDecodeParms is the parameter dictionary belonging to the first filter,
// read directly for the same reason.
func firstDecodeParms(d Dict) Dict {
	switch v := d.Get("DecodeParms").(type) {
	case Dict:
		return v
	case Array:
		if len(v) > 0 {
			if pd, ok := ToDict(v[0]); ok {
				return pd
			}
		}
	}
	return nil
}

// salvage finishes a filter that stopped part-way. The prefix it did produce is
// still worth having, and the predictor still applies to it: the predictors a
// PDF may name all undo one row at a time, so a buffer that stops in the middle
// undoes up to where it stops.
func salvage(out []byte, err error, parm Dict, r Resolver, m *meter) ([]byte, error) {
	if len(out) == 0 {
		return nil, err
	}
	if p, perr := applyPredictorMeter(out, parm, r, m); perr == nil {
		return p, err
	}
	return out, err
}

// intParm reads an integer decode parameter, falling back to its default.
func intParm(parm Dict, key Name, def int, r Resolver) int {
	if parm == nil {
		return def
	}
	o, err := Resolve(parm.Get(key), r)
	if err != nil {
		return def
	}
	n, ok := ToInt(o)
	if !ok {
		return def
	}
	return int(n)
}

// flateDecode inflates a stream. Producers emit both zlib-wrapped and bare
// deflate data, sometimes with leading white-space, and truncate the last
// stream in a damaged file. All four cases yield whatever bytes are there — but
// a prefix comes back with the error that ended it, never dressed up as a whole
// stream, so the caller can tell the difference.
func flateDecode(data []byte) ([]byte, error) { return flateDecodeLimit(data, maxDecodedSize) }

// flateDecodeLimit is flateDecode refusing to inflate past limit bytes.
func flateDecodeLimit(data []byte, limit int64) ([]byte, error) {
	return flateDecodeMeter(data, limitMeter(limit))
}

// maxFlateStarts is how many split points of a leading white-space run
// flateDecodeLimit tries for a bare deflate stream (see the loop there).
const maxFlateStarts = 8

// flateLowestStart is the first split point tried for a white-space run of ws
// bytes: at most maxFlateStarts+1 points are ever tried, the last ones.
func flateLowestStart(ws int) int {
	return max(0, ws-maxFlateStarts)
}

// flateDecodeMeter inflates under a meter: every chunk is accounted for before
// it is kept.
func flateDecodeMeter(data []byte, m *meter) ([]byte, error) {
	// Where the stream really starts is ambiguous, and the ambiguity has to be
	// resolved by reading rather than by guessing.
	//
	// Producers put the stream's EOL before the data, so leading white-space is
	// skipped. But NUL is one of the six bytes the specification calls
	// white-space, and a bare deflate stream whose first block is STORED begins
	// with a NUL. Skip that and the stream does not merely fail: 00 03 00 fc ff
	// "abc" reads, once its NUL is gone, as a fixed-Huffman final block that
	// ends at once, so it inflates to NOTHING with no error. Silence, not a
	// diagnostic.
	//
	// Stored blocks are ordinary -- they are what a deflater emits for data
	// that will not compress, which in a PDF is every image that arrived
	// already compressed -- and "\r\n" followed by such a block needs exactly
	// two bytes skipped, not three. So every split point inside the leading
	// white-space run is tried, and the read that actually yields bytes wins.
	ws := 0
	for ws < len(data) && isSpace(data[ws]) {
		ws++
	}

	var best []byte
	var bestErr error
	have := false
	var over error

	try := func(b []byte, wrapped bool) bool {
		var out []byte
		var err error
		if wrapped {
			zr, zerr := zlib.NewReader(bytes.NewReader(b))
			if zerr != nil {
				return false
			}
			out, err = readAllMetered(zr, m)
		} else {
			out, err = readAllMetered(flate.NewReader(bytes.NewReader(b)), m)
		}
		// Over budget ends the search: the other start points would inflate
		// the same bomb again, each one charged, for the same answer.
		if errors.Is(err, ErrOverBudget) {
			over = err
			return true
		}
		if err == nil && len(out) > 0 {
			best, bestErr, have = out, nil, true
			return true
		}
		if !have || len(out) > len(best) {
			best, bestErr, have = out, err, true
		}
		return false
	}

	// zlib is tried only past the white-space, because a valid zlib stream
	// cannot begin inside it: RFC 1950 fixes CM to 8, so the low nibble of the
	// first byte is 8, and none of 00, 09, 0a, 0c, 0d, 20 has a low nibble of 8.
	if try(data[ws:], true) {
		if over != nil {
			return nil, over
		}
		return best, nil
	}
	// Bare deflate, from the far end of the white-space run back to the start.
	//
	// ⛔ THE WINDOW IS BOUNDED. This loop was once every split point of a
	// white-space run the FILE chose, each one a fresh inflate: a megabyte of
	// NULs was a million attempts, quadratic and reached on Open. A real start is
	// an EOL of at most two bytes before the data plus the white-space bytes the
	// first stored block's own header can contain (a NUL, then LEN's two bytes),
	// so the last maxFlateStarts split points are every one that can matter.
	for i := ws; i >= flateLowestStart(ws); i-- {
		if try(data[i:], false) {
			if over != nil {
				return nil, over
			}
			return best, nil
		}
	}
	if bestErr != nil {
		return best, fmt.Errorf("reader: FlateDecode: %w", bestErr)
	}
	return best, nil
}

// readChunk is how much one read of a decompressor may add before the meter is
// consulted again: the over-run past the budget is at most this many bytes
// ever READ, and none is ever KEPT.
const readChunk = 32 << 10

// readAllMetered reads r in chunks, passing each to the meter BEFORE it is
// appended. Each attempt (the bare-deflate retries of flateDecodeMeter) counts
// from zero, because only the winning attempt's bytes are kept; the bytes a
// failed attempt produced were real work and were charged as they came.
func readAllMetered(r io.Reader, m *meter) ([]byte, error) {
	m.reset()
	// The output is read into segments and joined once, so that what is allocated
	// is about twice what is kept: an append that grows by a quarter at a time
	// allocated five times the output for a large one, and that is the cost of a
	// picture before anyone has used it.
	var segs [][]byte
	var cur []byte
	total := 0
	segSize := readChunk
	finish := func() []byte {
		switch {
		case total == 0:
			return nil
		case len(segs) == 0 && len(cur) >= cap(cur)/2:
			return cur
		}
		out := make([]byte, 0, total)
		for _, s := range segs {
			out = append(out, s...)
		}
		return append(out, cur...)
	}
	for {
		// Read at most room+1 so that exactly-at-limit is allowed and one more
		// byte is detected, without ever holding more than the limit.
		want := int64(readChunk)
		if room := m.room() + 1; room < want {
			want = room
		}
		if want < 1 {
			// A negative limit leaves no room even for the probe byte: refuse,
			// or the zero-length read below never advances.
			return nil, errDecodedLimit(m.limit)
		}
		if int64(cap(cur)-len(cur)) < want {
			if len(cur) > 0 {
				segs = append(segs, cur)
			}
			cur = make([]byte, 0, segSize)
			segSize = min(2*segSize, 1<<20)
		}
		n, err := r.Read(cur[len(cur) : len(cur)+int(want)])
		if n > 0 {
			// The budget is judged FIRST: a damaged stream that dies one byte
			// past the limit must not hand back a prefix over budget beside the
			// error that ended it (found by FuzzEveryFilterWithinTheLimit).
			if gerr := m.grow(int64(n)); gerr != nil {
				return nil, gerr
			}
			cur = cur[:len(cur)+n]
			total += n
		}
		if err == io.EOF {
			return finish(), nil
		}
		if err != nil {
			return finish(), err
		}
	}
}

// asciiHexDecode reads hexadecimal digits up to the '>' terminator, padding a
// final odd digit with zero.
func asciiHexDecode(data []byte) ([]byte, error) {
	return asciiHexDecodeLimit(data, maxDecodedSize)
}

// asciiHexDecodeLimit is asciiHexDecode refusing to produce more than limit
// bytes. The output is at most half the input, but the input may itself be the
// full budget of an earlier filter, so the check is made all the same.
func asciiHexDecodeLimit(data []byte, limit int64) ([]byte, error) {
	return asciiHexDecodeMeter(data, limitMeter(limit))
}

func asciiHexDecodeMeter(data []byte, m *meter) ([]byte, error) {
	out := make([]byte, 0, min(int64(len(data))/2, m.room()))
	hi := -1
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == '>' {
			break
		}
		if isSpace(c) {
			continue
		}
		v := hexVal(c)
		if v < 0 {
			return out, fmt.Errorf("reader: ASCIIHexDecode: invalid digit %q", rune(c))
		}
		if hi < 0 {
			hi = v
			continue
		}
		if err := m.grow(1); err != nil {
			return nil, err
		}
		out = append(out, byte(hi<<4|v))
		hi = -1
	}
	if hi >= 0 {
		if err := m.grow(1); err != nil {
			return nil, err
		}
		out = append(out, byte(hi<<4))
	}
	return out, nil
}

// ascii85Decode reads base-85 groups up to the "~>" terminator.
func ascii85Decode(data []byte) ([]byte, error) {
	return ascii85DecodeLimit(data, maxDecodedSize)
}

// ascii85DecodeLimit is ascii85Decode refusing to expand past limit bytes. The
// 'z' shorthand makes four bytes from one, so the output is not bounded by the
// 4:5 ratio of ordinary groups.
func ascii85DecodeLimit(data []byte, limit int64) ([]byte, error) {
	return ascii85DecodeMeter(data, limitMeter(limit))
}

func ascii85DecodeMeter(data []byte, m *meter) ([]byte, error) {
	if bytes.HasPrefix(data, []byte("<~")) {
		data = data[2:]
	}
	out := make([]byte, 0, min(int64(len(data))*4/5, m.room()))
	var group [5]byte
	n := 0
	flush := func(n int) {
		for i := n; i < 5; i++ {
			group[i] = 'u'
		}
		v := uint32(0)
		for _, c := range group {
			v = v*85 + uint32(c-'!')
		}
		var b [4]byte
		b[0], b[1], b[2], b[3] = byte(v>>24), byte(v>>16), byte(v>>8), byte(v)
		out = append(out, b[:n-1]...)
	}
	for i := 0; i < len(data); i++ {
		c := data[i]
		if isSpace(c) {
			continue
		}
		if c == '~' {
			break
		}
		if c == 'z' && n == 0 {
			if err := m.grow(4); err != nil {
				return nil, err
			}
			out = append(out, 0, 0, 0, 0)
			continue
		}
		if c < '!' || c > 'u' {
			return out, fmt.Errorf("reader: ASCII85Decode: invalid character %q", rune(c))
		}
		group[n] = c
		n++
		if n == 5 {
			if err := checkA85(group); err != nil {
				return out, err
			}
			if err := m.grow(4); err != nil {
				return nil, err
			}
			flush(5)
			n = 0
		}
	}
	if n == 1 {
		return out, fmt.Errorf("reader: ASCII85Decode: truncated final group")
	}
	if n > 1 {
		if err := m.grow(int64(n - 1)); err != nil {
			return nil, err
		}
		flush(n)
	}
	return out, nil
}

// checkA85 rejects a full group that names more than 2^32-1.
func checkA85(g [5]byte) error {
	v := uint64(0)
	for _, c := range g {
		v = v*85 + uint64(c-'!')
	}
	if v > 0xFFFFFFFF {
		return fmt.Errorf("reader: ASCII85Decode: group overflows 32 bits")
	}
	return nil
}

// runLengthDecode expands the byte-oriented run-length encoding: a length byte
// below 128 introduces that many literal bytes plus one, above 128 repeats the
// next byte, and 128 ends the data.
func runLengthDecode(data []byte) ([]byte, error) {
	return runLengthDecodeLimit(data, maxDecodedSize)
}

// runLengthDecodeLimit is runLengthDecode refusing to expand past limit bytes.
// One length byte and one data byte make 128 output bytes, so the ratio is 64:1
// per input byte and a small file reaches the cap without a check in the loop.
func runLengthDecodeLimit(data []byte, limit int64) ([]byte, error) {
	return runLengthDecodeMeter(data, limitMeter(limit))
}

func runLengthDecodeMeter(data []byte, m *meter) ([]byte, error) {
	out := []byte{}
	for i := 0; i < len(data); {
		n := int(data[i])
		i++
		switch {
		case n == 128:
			return out, nil
		case n < 128:
			end := i + n + 1
			if end > len(data) {
				return out, fmt.Errorf("reader: RunLengthDecode: truncated literal run")
			}
			if err := m.grow(int64(n) + 1); err != nil {
				return nil, err
			}
			out = append(out, data[i:end]...)
			i = end
		default:
			if i >= len(data) {
				return out, fmt.Errorf("reader: RunLengthDecode: truncated repeat run")
			}
			if err := m.grow(int64(257 - n)); err != nil {
				return nil, err
			}
			out = append(out, bytes.Repeat(data[i:i+1], 257-n)...)
			i++
		}
	}
	return out, nil
}
