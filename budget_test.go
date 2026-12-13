package reader

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"testing"
)

// hook counts the bytes the filters report through the charge hook. It is the
// witness the budget tests read: bytes PRODUCED, never heap size.
type hook struct{ total int64 }

func (h *hook) charge(n int64) error { h.total += n; return nil }

func flateOf(t testing.TB, payload []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	w.Write(payload)
	w.Close()
	return b.Bytes()
}

func a85Of(payload []byte) []byte {
	// 'z' stands for four zero bytes: a bomb of len(payload)/4 'z's.
	return append(bytes.Repeat([]byte{'z'}, len(payload)/4), '~', '>')
}

// A bomb for every filter: input that expands far past the budget.
func bombs(t testing.TB) map[string]struct {
	filter Name
	raw    []byte
	parm   Dict
} {
	zeros := make([]byte, 1<<20)
	rl := bytes.Repeat([]byte{129, 0}, 1<<14) // 128 bytes per two input bytes
	rl = append(rl, 128)
	// LZW: clear, then code 256+ chains are awkward to hand-build; a stream of
	// repeated single-byte codes is enough to cross a small budget.
	var lzw []byte
	{
		bits := []int{}
		put := func(code, width int) {
			for i := width - 1; i >= 0; i-- {
				bits = append(bits, code>>i&1)
			}
		}
		put(256, 9)
		for i := 0; i < 200; i++ {
			put(65, 9)
		}
		put(257, 9)
		for len(bits)%8 != 0 {
			bits = append(bits, 0)
		}
		for i := 0; i < len(bits); i += 8 {
			var b byte
			for j := 0; j < 8; j++ {
				b = b<<1 | byte(bits[i+j])
			}
			lzw = append(lzw, b)
		}
	}
	ahx := append(bytes.Repeat([]byte("41"), 4096), '>')
	return map[string]struct {
		filter Name
		raw    []byte
		parm   Dict
	}{
		"Flate":     {"FlateDecode", flateOf(t, zeros), nil},
		"LZW":       {"LZWDecode", lzw, nil},
		"AHx":       {"ASCIIHexDecode", ahx, nil},
		"A85":       {"ASCII85Decode", a85Of(zeros), nil},
		"RL":        {"RunLengthDecode", rl, nil},
		"CCITT":     {"CCITTFaxDecode", bytes.Repeat([]byte{0x00}, 4096), Dict{"Columns": Integer(64), "Rows": Integer(1000), "K": Integer(-1)}},
		"Flate+PNG": {"FlateDecode", flateOf(t, bytes.Repeat([]byte{0}, 1<<16)), Dict{"Predictor": Integer(12), "Columns": Integer(64)}},
	}
}

func streamDict(f Name, parm Dict) Dict {
	d := Dict{"Filter": f}
	if parm != nil {
		d["DecodeParms"] = parm
	}
	return d
}

// TestBudgetIsEnforcedInFlightByEveryFilter is F2: the witness is the charge
// hook, not the heap. For each filter, a bomb under a small limit must (a) be
// refused with ErrOverBudget, (b) never have more than the limit reported to
// the hook, and (c) with a hook that refuses at an even lower ceiling, stop
// there. Sabotaging the limit comparison in any filter turns (b) red.
func TestBudgetIsEnforcedInFlightByEveryFilter(t *testing.T) {
	const limit = 100
	for name, c := range bombs(t) {
		t.Run(name, func(t *testing.T) {
			h := &hook{}
			dec := DecodeRecoveringBudget(streamDict(c.filter, c.parm), c.raw, nil,
				DecodeBudget{Limit: limit, Charge: h.charge})
			if !dec.Recovered || !errors.Is(dec.Cause, ErrOverBudget) {
				t.Fatalf("not refused as over budget: %d bytes, recovered %v, cause %v", len(dec.Data), dec.Recovered, dec.Cause)
			}
			if int64(len(dec.Data)) > limit {
				t.Fatalf("%d bytes returned under a limit of %d", len(dec.Data), limit)
			}
			// Output is bounded by the limit; the LZW dictionary and the
			// predictor rows are working memory, charged too, up to twice.
			allow := int64(limit)
			if name == "LZW" || name == "Flate+PNG" {
				allow = 3 * limit
			}
			if h.total > allow {
				t.Fatalf("%d bytes charged under a limit of %d (allowed %d)", h.total, limit, allow)
			}

			// A hook that refuses lower than the limit stops the filter there.
			const ceiling = 40
			var seen int64
			dec = DecodeRecoveringBudget(streamDict(c.filter, c.parm), c.raw, nil,
				DecodeBudget{Limit: 1 << 20, Charge: func(n int64) error {
					if seen+n > ceiling {
						return fmt.Errorf("page account full")
					}
					seen += n
					return nil
				}})
			if !dec.Recovered || !errors.Is(dec.Cause, ErrOverBudget) {
				t.Fatalf("hook refusal not reported as over budget: %d bytes, recovered %v, cause %v", len(dec.Data), dec.Recovered, dec.Cause)
			}
			if seen > ceiling {
				t.Fatalf("%d bytes accepted past the hook's ceiling %d", seen, ceiling)
			}
		})
	}
}

// TestChargedBytesEqualProducedBytes: on success the hook has seen exactly what
// the filter made, no more (a pre-charge) and no less (an uncharged path).
func TestChargedBytesEqualProducedBytes(t *testing.T) {
	cases := map[string]struct {
		filter Name
		raw    []byte
		want   int
	}{
		"Flate":   {"FlateDecode", flateOf(t, bytes.Repeat([]byte("abc"), 50000)), 150000},
		"AHx":     {"ASCIIHexDecode", []byte("414243>"), 3},
		"AHxOdd":  {"ASCIIHexDecode", []byte("4142 4>"), 3},
		"A85":     {"ASCII85Decode", []byte("zz~>"), 8},
		"A85Tail": {"ASCII85Decode", []byte("87cURD]i,\"Ebo7~>"), 11},
		"RL":      {"RunLengthDecode", []byte{2, 'a', 'b', 'c', 254, 'x', 128}, 6},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := &hook{}
			dec := DecodeRecoveringBudget(streamDict(c.filter, nil), c.raw, nil, DecodeBudget{Charge: h.charge})
			if dec.Recovered {
				t.Fatalf("recovered: %v", dec.Cause)
			}
			if len(dec.Data) != c.want || h.total != int64(c.want) {
				t.Fatalf("produced %d, charged %d, want %d", len(dec.Data), h.total, c.want)
			}
		})
	}
}

// TestFlateIsChargedChunkByChunk: a hook that refuses at 100000 sees exactly
// three whole chunks accepted, so the bomb is stopped after 96 KiB and not
// after the 1 MiB it names.
func TestFlateIsChargedChunkByChunk(t *testing.T) {
	var seen int64
	dec := DecodeRecoveringBudget(streamDict("FlateDecode", nil), flateOf(t, make([]byte, 1<<20)), nil,
		DecodeBudget{Limit: 1 << 24, Charge: func(n int64) error {
			if seen+n > 100000 {
				return errors.New("full")
			}
			seen += n
			return nil
		}})
	if !errors.Is(dec.Cause, ErrOverBudget) || seen != 3*readChunk {
		t.Fatalf("seen %d (want %d), cause %v", seen, 3*readChunk, dec.Cause)
	}
}

// The trailing partial digit / group is output too, and is judged like the rest.
func TestTrailingOutputIsBudgeted(t *testing.T) {
	if _, err := asciiHexDecodeLimit([]byte("4142 4>"), 2); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("AHx trailing digit: %v", err)
	}
	if _, err := ascii85DecodeLimit([]byte("87cURDZ~>"), 4); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("A85 trailing group: %v", err)
	}
}

func TestDefaultBudgetIsSmall(t *testing.T) {
	if DefaultDecodeLimit != 64<<20 || maxDecodedSize != DefaultDecodeLimit {
		t.Fatalf("default %d", maxDecodedSize)
	}
	if (DecodeBudget{}).limit() != maxDecodedSize ||
		(DecodeBudget{Limit: 1 << 40}).limit() != hardDecodeLimit ||
		(DecodeBudget{Limit: 5}).limit() != 5 {
		t.Fatal("limit() clamps wrongly")
	}
}

func TestFilterChainIsCapped(t *testing.T) {
	var chain Array
	for i := 0; i <= maxFilterChain; i++ {
		chain = append(chain, Name("ASCIIHexDecode"))
	}
	dec := DecodeRecovering(Dict{"Filter": chain}, []byte("41>"), nil)
	if !dec.Recovered || dec.Cause == nil {
		t.Fatalf("a %d-filter chain was applied: %+v", len(chain), dec)
	}
	chain = chain[:maxFilterChain]
	if dec := DecodeRecovering(Dict{"Filter": chain}, []byte("41>"), nil); dec.Recovered && dec.Filter == "" {
		t.Fatalf("a %d-filter chain was refused as too long: %v", len(chain), dec.Cause)
	}
}

func TestDocumentBudgetReachesEveryDocumentDecode(t *testing.T) {
	doc := openOneStreamDoc(t, flateOf(t, make([]byte, 1<<20)))
	s := doc.firstStreamForTest(t)

	if _, _, err := doc.DecodeStream(s); err != nil {
		t.Fatalf("default budget refused 1 MiB: %v", err)
	}
	h := &hook{}
	doc.SetDecodeBudget(DecodeBudget{Limit: 4096, Charge: h.charge})
	if got := doc.DecodeBudget().Limit; got != 4096 {
		t.Fatalf("DecodeBudget().Limit = %d", got)
	}
	if _, _, err := doc.DecodeStream(s); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("DecodeStream: %v", err)
	}
	if r := doc.DecodeStreamRecovering(s); !errors.Is(r.Cause, ErrOverBudget) {
		t.Fatalf("DecodeStreamRecovering: %+v", r)
	}
	if r := doc.DecodeStreamRecoveringLimit(s, 100); !errors.Is(r.Cause, ErrOverBudget) {
		t.Fatalf("DecodeStreamRecoveringLimit(100): %+v", r)
	}
	// A caller's limit above the document's does not raise it.
	if r := doc.DecodeStreamRecoveringLimit(s, 1<<30); !errors.Is(r.Cause, ErrOverBudget) {
		t.Fatalf("a larger caller limit raised the document budget: %+v", r)
	}
	if h.total > 3*4096 {
		t.Fatalf("hook total %d", h.total)
	}
}

func TestOpenWithOptionsInstallsBudgetAndPassword(t *testing.T) {
	h := &hook{}
	doc, err := OpenWithOptions(onePageFile(t), WithPassword(""), WithDecodeBudget(DecodeBudget{Limit: 77, Charge: h.charge}))
	if err != nil {
		t.Fatal(err)
	}
	if doc.DecodeBudget().Limit != 77 {
		t.Fatalf("budget %+v", doc.DecodeBudget())
	}
}

// onePageFile is a document whose object 3 is a Flate stream of zeros, 1 MiB
// once inflated.
func onePageFile(t testing.TB) []byte {
	t.Helper()
	raw := flateOf(t, make([]byte, 1<<20))
	return miniPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [] /Count 0 >>",
		3: fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", len(raw), raw),
	}, 4)
}

func openOneStreamDoc(t testing.TB, _ []byte) *Document {
	t.Helper()
	d, err := Open(onePageFile(t))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *Document) firstStreamForTest(t testing.TB) *Stream {
	t.Helper()
	o, err := d.Get(Ref{Num: 3})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := ToStream(o)
	if !ok {
		t.Fatalf("object 3 is %T", o)
	}
	return s
}
