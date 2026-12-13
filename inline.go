package reader

import (
	"bytes"
	"errors"
	"math"
)

// inlineImageEnd finds where an inline image's data stops — the one genuinely
// ambiguous thing in a content stream, since the data is raw bytes that may
// spell EI themselves.
//
// The answers are tried in order of how much they can be trusted: an image
// with no filter says exactly how long it is through its width, height, depth
// and colour space; a declared /L is believed when an EI really does follow
// it; and failing both, every EI in the data is tried in turn and the first
// one whose data actually decodes is taken. That last step is what a scan
// alone gets wrong, because compressed bytes do spell EI by accident.
func inlineImageEnd(b []byte, start int, d Dict) (int, error) {
	return inlineImageEndBudget(b, start, d, DecodeBudget{})
}

// inlineImageEndBudget is inlineImageEnd with its trial decodes charged to bud.
//
// Each candidate EI is tried by decoding the data before it, and a stream with
// many EIs in it would decode (and discard) the same bomb once per candidate. So
// the trials share ONE ceiling: the bytes every trial produces are summed, and
// passing the budget aborts the search with [ErrOverBudget] instead of moving on
// to the next candidate. Every trial also goes through bud.Charge, because the
// work is real even though the output is thrown away.
func inlineImageEndBudget(b []byte, start int, d Dict, bud DecodeBudget) (int, error) {
	if n, ok := inlineImageDataLength(d); ok {
		if end, ok := promisedEnd(b, start, n); ok {
			return end, nil
		}
	}
	// Compared as int64: /L is the file's number, and converted to a 32-bit int
	// first it can come out negative or small.
	if n, ok := ToInt(d.Get("L")); ok && n >= 0 && n <= int64(len(b)-start) && eiFollows(b, start+int(n)) {
		return start + int(n), nil
	}
	expanded := (&InlineImage{Dict: d}).Expanded()
	want, haveWant := inlineSampleBytes(d)
	// White-space before EI is how the keyword is meant to be written; a
	// second pass allows for producers that run the data straight into it.
	var spent int64
	lim := bud.limit()
	trial := DecodeBudget{Limit: lim, Charge: func(n int64) error {
		spent += n
		if spent > lim {
			return errDecodedLimit(lim)
		}
		if bud.Charge != nil {
			return bud.Charge(n)
		}
		return nil
	}}
	for _, needSpace := range []bool{true, false} {
		for from := start; ; {
			end, resume := nextEI(b, start, from, needSpace)
			if end < 0 {
				break
			}
			// The trial reads end-start input bytes whatever it produces: an empty
			// trial is not free, and K candidates over W bytes cost K*W. The input
			// is charged, so the search is bounded by the budget, not by the
			// square of the content.
			if err := trial.Charge(int64(end - start)); err != nil {
				return 0, err
			}
			ok, err := inlineDataDecodesBudget(expanded, b[start:end], want, haveWant, trial)
			if err != nil {
				return 0, err
			}
			if ok {
				return end, nil
			}
			from = resume
		}
	}
	return 0, &SyntaxError{start, "an inline image has no EI"}
}

// nextEI returns where the image data would end for the next EI candidate at
// or after from, and where to resume searching. It reports -1 when there is no
// candidate left.
func nextEI(b []byte, start, from int, needSpace bool) (end, resume int) {
	for i := from; i+1 < len(b); i++ {
		if b[i] != 'E' || b[i+1] != 'I' {
			continue
		}
		if i+2 < len(b) && isRegular(b[i+2]) {
			continue
		}
		if i > start && isSpace(b[i-1]) {
			return i - 1, i + 2
		}
		if !needSpace {
			return i, i + 2
		}
	}
	return -1, len(b)
}

// promisedEnd reports where an image that promises n bytes of data ends when an
// EI follows them. n is compared with what is left, never added to start: the
// sum of a start and a promise near the int ceiling wraps negative (on a 32-bit
// build with a 2 GiB promise, on any build with a larger one), and a negative
// index into the content is a panic.
func promisedEnd(b []byte, start, n int) (int, bool) {
	if n < 0 || start < 0 || n > len(b)-start || !eiFollows(b, start+n) {
		return 0, false
	}
	return start + n, true
}

// eiFollows reports whether an EI keyword stands at i, after white-space.
func eiFollows(b []byte, i int) bool {
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	if !bytes.HasPrefix(b[i:], []byte("EI")) {
		return false
	}
	return i+2 >= len(b) || !isRegular(b[i+2])
}

// inlineDataDecodes reports whether a candidate stretch of bytes is really the
// whole of the image: it has to run through the declared filters without
// complaint, produce the number of samples the image says it has, and — for a
// JPEG, which no filter here can check — begin and end where a JPEG does.
func inlineDataDecodes(expanded Dict, data []byte, want int, haveWant bool) bool {
	ok, _ := inlineDataDecodesBudget(expanded, data, want, haveWant, DecodeBudget{})
	return ok
}

// inlineDataDecodesBudget decodes under bud, and a trial that passes the budget is not "a candidate
// that did not decode": it is reported as an error, so the caller stops.
func inlineDataDecodesBudget(expanded Dict, data []byte, want int, haveWant bool, bud DecodeBudget) (bool, error) {
	if expanded.Get("Filter").Kind() == KindNull {
		return true, nil
	}
	r := DecodeRecoveringBudget(expanded, data, nil, bud)
	if r.Recovered {
		if errors.Is(r.Cause, ErrOverBudget) {
			return false, r.Cause
		}
		return false, nil
	}
	out, img := r.Data, r.Image
	if img == "DCTDecode" {
		return len(out) > 4 && out[0] == 0xFF && out[1] == 0xD8 &&
			out[len(out)-2] == 0xFF && out[len(out)-1] == 0xD9, nil
	}
	if img != "" {
		return true, nil
	}
	return !haveWant || len(out) == want, nil
}

// inlineComponents reports how many samples one pixel of an inline image has,
// for the colour spaces that can be named inline.
func inlineComponents(d Dict) (int, bool) {
	if b, ok := ToBool(d.Get("IM")); ok && b {
		return 1, true
	}
	cs, ok := ToName(d.Get("CS"))
	if !ok {
		if _, isArray := ToArray(d.Get("CS")); isArray {
			// An inline [/Indexed …] space has one component per sample.
			return 1, true
		}
		return 0, false
	}
	switch cs {
	case "G", "DeviceGray", "CalGray", "I", "Indexed":
		return 1, true
	case "RGB", "DeviceRGB", "CalRGB":
		return 3, true
	case "CMYK", "DeviceCMYK":
		return 4, true
	}
	// A name that refers to a colour space in the page's resources: not
	// something the arithmetic can settle here.
	return 0, false
}

// inlineSampleBytes computes how many bytes an inline image's samples occupy
// once decoded.
func inlineSampleBytes(d Dict) (int, bool) {
	w, okW := ToInt(d.Get("W"))
	h, okH := ToInt(d.Get("H"))
	if !okW || !okH || w <= 0 || h <= 0 {
		return 0, false
	}
	bpc := int64(8)
	if b, ok := ToInt(d.Get("BPC")); ok {
		bpc = b
	}
	if im, ok := ToBool(d.Get("IM")); ok && im {
		bpc = 1
	}
	if bpc <= 0 || bpc > 16 {
		return 0, false
	}
	comps, ok := inlineComponents(d)
	if !ok {
		return 0, false
	}
	// W and H are the file's numbers. A W past 2^31 times the components and the
	// depth does not fit an int64 (H cannot overflow what follows: it divides);
	// and a result past 2^31 does not fit the int of a 32-bit build, where it
	// came out negative and a slice was cut with it. Such an image is not one
	// the arithmetic can settle.
	if w > math.MaxInt32 {
		return 0, false
	}
	row := (w*int64(comps)*bpc + 7) / 8
	if row > math.MaxInt32/h {
		return 0, false
	}
	return int(row * h), true
}

// inlineImageDataLength is inlineSampleBytes for an image with no filter, for
// which the samples are the data.
func inlineImageDataLength(d Dict) (int, bool) {
	if d.Get("F").Kind() != KindNull || d.Get("Filter").Kind() != KindNull {
		return 0, false
	}
	return inlineSampleBytes(d)
}
