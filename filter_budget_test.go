package reader

import (
	"bytes"
	"compress/zlib"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// The decoded-size budget is ONE contract, honoured in flight by every filter
// applyFilter runs: a tiny stream that decodes past the limit returns the limit
// error and no bytes. Each filter was found to need its own repair in turn
// (Flate, then CCITT, then LZW and RunLength); this table is the place a new
// filter has to be added, so that the next one cannot be missed.
//
// ISO 32000-1 §7.4: the filters are LZW (§7.4.4), Flate (§7.4.4), RunLength
// (§7.4.5), CCITTFax (§7.4.6), ASCIIHex and ASCII85 (§7.4.2, §7.4.3);
// DCT/JBIG2/JPX are image filters that Decode hands back undecoded.
func budgetBombs() []struct {
	name string
	d    Dict
	raw  []byte
} {
	var zb bytes.Buffer
	zw := zlib.NewWriter(&zb)
	zw.Write(make([]byte, 1<<20))
	zw.Close()
	pred := func(n Name, cols int) Dict {
		return Dict{"Filter": n, "DecodeParms": Dict{"Predictor": Integer(12), "Columns": Integer(cols)}}
	}
	return []struct {
		name string
		d    Dict
		raw  []byte
	}{
		{"Flate", Dict{"Filter": Name("FlateDecode")}, zb.Bytes()},
		{"Flate+predictor", pred("FlateDecode", 1<<16), zb.Bytes()},
		{"LZW", Dict{"Filter": Name("LZWDecode")}, lzwEncode(make([]byte, 1<<20), true)},
		{"LZW abbreviated", Dict{"Filter": Name("LZW")}, lzwEncode(make([]byte, 1<<20), true)},
		{"LZW+predictor", pred("LZWDecode", 1<<16), lzwEncode(make([]byte, 1<<20), true)},
		{"RunLength repeat", Dict{"Filter": Name("RunLengthDecode")}, bytes.Repeat([]byte{129, 'a'}, 4000)},
		{"RunLength literal", Dict{"Filter": Name("RL")}, bytes.Repeat(append([]byte{127}, make([]byte, 128)...), 9)},
		{"ASCII85 z", Dict{"Filter": Name("ASCII85Decode")}, []byte(strings.Repeat("z", 4000))},
		{"ASCII85 groups", Dict{"Filter": Name("A85")}, []byte(strings.Repeat("s8W-!", 1000))},
		{"ASCIIHex", Dict{"Filter": Name("ASCIIHexDecode")}, []byte(strings.Repeat("41", 4000))},
		{"CCITT", Dict{"Filter": Name("CCITTFaxDecode"),
			"DecodeParms": Dict{"K": Integer(-1), "Columns": Integer(8)}}, bytes.Repeat([]byte{0xff}, 4000)},
		{"chain", Dict{"Filter": Array{Name("ASCIIHexDecode"), Name("RunLengthDecode")}},
			[]byte(strings.Repeat("81618161", 1000))},
	}
}

func TestEveryFilterStopsAtTheLimitInFlight(t *testing.T) {
	// A small heap ceiling: a filter that builds the whole expansion before
	// judging it (1 MiB here, 1 GiB in the wild) is caught by the allocation,
	// not just by the verdict.
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))
	debug.SetMemoryLimit(256 << 20)
	const limit = 1000
	for _, c := range budgetBombs() {
		t.Run(c.name, func(t *testing.T) {
			if len(c.raw) > 1<<15 {
				t.Fatalf("the bomb is %d bytes, not tiny", len(c.raw))
			}
			r := DecodeRecoveringLimit(c.d, c.raw, nil, limit)
			if !r.Recovered || r.Cause == nil {
				t.Fatalf("decoded past the limit without an error: %d bytes", len(r.Data))
			}
			// The wording is each filter's own; the number is the budget's.
			if m := r.Cause.Error(); !strings.Contains(m, "limit of 1000 bytes") && !strings.Contains(m, "exceeds 1000 bytes") {
				t.Fatalf("refused for another reason: %v", r.Cause)
			}
			if len(r.Data) != 0 {
				t.Errorf("an over-budget stream yielded %d bytes", len(r.Data))
			}
		})
	}
}

// The control: a budget that is not exceeded changes nothing.
func TestEveryFilterIsUntouchedWithinTheLimit(t *testing.T) {
	for _, c := range budgetBombs() {
		t.Run(c.name, func(t *testing.T) {
			r := DecodeRecoveringLimit(c.d, c.raw, nil, 1<<30)
			if r.Recovered && r.Cause != nil && strings.Contains(r.Cause.Error(), "exceeds") {
				t.Fatalf("refused inside a 1 GiB budget: %v", r.Cause)
			}
		})
	}
}

// The wrappers keep the package's own cap.
func TestUnlimitedWrappersUseTheCap(t *testing.T) {
	if out, err := ascii85Decode([]byte("zz")); err != nil || len(out) != 8 {
		t.Fatalf("ascii85Decode: %v %d", err, len(out))
	}
	if out, err := runLengthDecode([]byte{129, 'a'}); err != nil || len(out) != 128 {
		t.Fatalf("runLengthDecode: %v %d", err, len(out))
	}
}

// ⛔ The retry over a leading white-space run was one inflate per split point of
// a run the file chose. 400 KiB of NULs before a stream that never starts must
// finish in a bounded number of attempts.
func TestFlateWhitespaceRetryIsBounded(t *testing.T) {
	for _, ws := range []int{0, 3, maxFlateStarts, 400 << 10} {
		if n := ws - flateLowestStart(ws) + 1; n > maxFlateStarts+1 || n < 1 {
			t.Fatalf("a run of %d tries %d split points", ws, n)
		}
	}
	data := append(make([]byte, 4<<20), 0xff, 0xff, 0xff)
	start := time.Now()
	_, _ = flateDecodeLimit(data, 1<<20)
	if d := time.Since(start); d > time.Duration(float64(2*time.Second)*suiteSlowdown) {
		t.Fatalf("4 MiB of NULs took %v", d)
	}
}

// The window still reaches every start that matters: CRLF, then a stored block
// whose header is itself white-space (NUL, LEN = 0x0a00).
func TestFlateWindowStillFindsAStoredBlockBehindWhitespace(t *testing.T) {
	payload := bytes.Repeat([]byte{'x'}, 0x000a)
	raw := append([]byte("\r\n"), 0x00, 0x0a, 0x00, 0xf5, 0xff)
	raw = append(raw, payload...)
	raw = append(raw, 0x01, 0x00, 0x00, 0xff, 0xff) // the final, empty stored block
	got, err := flateDecodeLimit(raw, 1<<20)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("got %d bytes, err %v", len(got), err)
	}
}

func FuzzEveryFilterWithinTheLimit(f *testing.F) {
	for _, c := range budgetBombs() {
		f.Add(string(c.name), c.raw, int64(1000))
	}
	names := []Name{"FlateDecode", "LZWDecode", "ASCIIHexDecode", "ASCII85Decode",
		"RunLengthDecode", "CCITTFaxDecode", "Crypt"}
	f.Fuzz(func(t *testing.T, which string, raw []byte, limit int64) {
		if len(raw) > 1<<16 {
			return
		}
		if limit > 1<<24 {
			limit %= 1 << 24
		}
		n := names[len(which)%len(names)]
		d := Dict{"Filter": n, "DecodeParms": Dict{"Predictor": Integer(12), "Columns": Integer(len(which)*97 + 1)}}
		r := DecodeRecoveringLimit(d, raw, nil, limit)
		eff := limit
		if eff < 1 {
			eff = 1 << 30
		}
		if int64(len(r.Data)) > eff {
			t.Fatalf("%s: %d bytes past a limit of %d", n, len(r.Data), eff)
		}
	})
}

// The budget is exact: a result of precisely limit bytes passes and one byte
// more is refused with no bytes, for every filter that checks in flight.
func TestTheBudgetIsExactForEveryFilter(t *testing.T) {
	zeros := make([]byte, 1000)
	pngRow := Dict{"Predictor": Integer(12), "Columns": Integer(10)}
	cases := []struct {
		name string
		size int64
		run  func(limit int64) ([]byte, error)
	}{
		{"ASCIIHex", 3, func(l int64) ([]byte, error) { return asciiHexDecodeLimit([]byte("41 42 43"), l) }},
		{"ASCII85 z", 8, func(l int64) ([]byte, error) { return ascii85DecodeLimit([]byte("zz"), l) }},
		{"ASCII85 groups", 8, func(l int64) ([]byte, error) { return ascii85DecodeLimit([]byte("s8W-!s8W-!"), l) }},
		{"RunLength repeat", 256, func(l int64) ([]byte, error) { return runLengthDecodeLimit([]byte{129, 'a', 129, 'b'}, l) }},
		{"RunLength literal", 5, func(l int64) ([]byte, error) { return runLengthDecodeLimit([]byte{1, 'a', 'b', 2, 'c', 'd', 'e'}, l) }},
		{"LZW", 1000, func(l int64) ([]byte, error) { return lzwDecodeLimit(lzwEncode(zeros, true), true, l) }},
		{"predictor", 10, func(l int64) ([]byte, error) { return applyPredictorLimit(make([]byte, 11), pngRow, nil, l) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := c.run(c.size)
			if err != nil || int64(len(out)) != c.size {
				t.Fatalf("a result of exactly the limit: %d bytes, %v", len(out), err)
			}
			out, err = c.run(c.size - 1)
			if err == nil || len(out) != 0 || !strings.Contains(err.Error(), "exceeds") {
				t.Fatalf("one byte over the limit: %d bytes, %v", len(out), err)
			}
		})
	}
	// Nothing to undo is not a row to refuse.
	if _, err := applyPredictorLimit(nil, pngRow, nil, 1); err != nil {
		t.Fatalf("an empty stream under a tiny limit: %v", err)
	}
}
