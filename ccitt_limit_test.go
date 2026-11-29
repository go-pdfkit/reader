package reader

import (
	"runtime"
	"strings"
	"testing"
)

// allocated reports the bytes the heap handed out while f ran. TotalAlloc only
// grows, so this is an exact upper bound on what f asked for, whatever the
// collector did meanwhile.
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// ⛔ ISO 32000-1 §7.4.6 (CCITTFaxDecode, Table 11) lets /Columns and /Rows name
// any size, and a tiny stream backs neither. The caller's decoded-size limit
// (#79) has to reach this filter like it reaches Flate; it did not.
func TestCCITTHonoursTheCallersLimitWhenRowsAreNamed(t *testing.T) {
	// 65536 columns by 4096 rows is exactly maxCCITTPixels, so the pixel budget
	// lets it through and only the byte limit can refuse it: 32 MiB of output
	// from two bytes of data.
	d := Dict{
		"Filter": Name("CCITTFaxDecode"),
		"DecodeParms": Dict{"K": Integer(-1), "Columns": Integer(1 << 16),
			"Rows": Integer(1 << 12)},
	}
	var dec Decoded
	n := allocated(func() { dec = DecodeRecoveringLimit(d, []byte{0, 0}, nil, 1000) })
	if !dec.Recovered || dec.Cause == nil ||
		!strings.Contains(dec.Cause.Error(), "past the decoded-size limit of 1000") {
		t.Fatalf("not refused for the limit: %+v", dec)
	}
	// Refused BEFORE allocating: the 32 MiB result and even the 64 KiB row of
	// pixels are never made.
	if n > 1<<16 {
		t.Errorf("%d bytes allocated before the refusal", n)
	}
}

func TestCCITTLimitIsAnExactByteBoundWhenRowsAreNamed(t *testing.T) {
	p := ccittParams{k: -1, columns: 16, rows: 10, endOfBlock: true} // 20 bytes
	if out, err := ccittDecodeLimit(nil, p, 20); err != nil || len(out) != 20 {
		t.Errorf("limit == output size was refused: %d, %v", len(out), err)
	}
	if _, err := ccittDecodeLimit(nil, p, 19); err == nil {
		t.Error("limit one byte under the output size was accepted")
	}
	// One column, 2^28 rows: inside the pixel budget, 2^28 bytes of output.
	_, err := ccittDecodeLimit(nil, ccittParams{k: -1, columns: 1, rows: 1 << 28}, 1<<20)
	if err == nil || !strings.Contains(err.Error(), "decoded-size limit") {
		t.Errorf("rows*stride past the limit: %v", err)
	}
}

func TestCCITTLimitStopsAnEndlessFaxWhoseRowsAreNotNamed(t *testing.T) {
	// A Group 4 vertical-0 code is ONE BIT and repeats the row above, so a few
	// kilobytes of data are tens of thousands of rows when /Rows is absent.
	vs := make([]string, 8000)
	for i := range vs {
		vs[i] = "V0"
	}
	data := faxBits(t, vs...)
	p := ccittParams{k: -1, columns: 8, endOfBlock: true} // one byte a row

	var err error
	n := allocated(func() { _, err = ccittDecodeLimit(data, p, 100) })
	if err == nil || !strings.Contains(err.Error(), "ran past the decoded-size limit of 100") {
		t.Fatalf("an endless fax was not stopped by the limit: %v", err)
	}
	if n > 1<<14 {
		t.Errorf("%d bytes allocated for a 100-byte limit", n)
	}

	// The control: the same data without a limit tighter than its output, and
	// the boundary itself (exactly the limit is allowed, one more is not).
	full, err := ccittDecodeLimit(data, p, 1<<20)
	if err != nil || len(full) != len(vs) {
		t.Fatalf("control: %d rows, %v", len(full), err)
	}
	if _, err := ccittDecodeLimit(data, p, int64(len(full))); err != nil {
		t.Errorf("limit == output size was refused: %v", err)
	}
	if _, err := ccittDecodeLimit(data, p, int64(len(full))-1); err == nil {
		t.Error("limit one byte under the output size was accepted")
	}
}

// FuzzCCITTDecodeLimit lets the fuzzer choose the limit along with the shape, so
// the one invariant a limit promises is checked on every input: whatever comes
// back fits it, and a refusal is an error, never a short answer.
func FuzzCCITTDecodeLimit(f *testing.F) {
	f.Add([]byte{0, 0}, -1, 1<<16, 1<<12, int64(1000))
	f.Add([]byte{0, 0}, -1, 8, 0, int64(100))
	f.Add([]byte{0xff, 0xff, 0xff}, 0, 1, 1<<28, int64(1<<20))
	f.Add([]byte{0xaa, 0x55, 0xaa, 0x55}, 1, 17, 5, int64(10))
	f.Add([]byte{0xff, 0xff}, -1, 8, 0, int64(1))

	f.Fuzz(func(t *testing.T, data []byte, k, cols, rows int, limit int64) {
		if limit < 0 || limit > 1<<24 { // keep a refusal-free run affordable
			return
		}
		out, err := ccittDecodeLimit(data, ccittParams{k: k, columns: cols,
			rows: rows, endOfBlock: true}, limit)
		if err != nil {
			if out != nil {
				t.Fatalf("an error with %d bytes of output", len(out))
			}
			return
		}
		if int64(len(out)) > limit {
			t.Fatalf("%d bytes decoded under a limit of %d", len(out), limit)
		}
	})
}

func TestCCITTLimitReachesTheFilterChain(t *testing.T) {
	// Through the public door, with a limit the output fits and one it does not.
	d := Dict{
		"Filter":      Name("CCF"),
		"DecodeParms": Dict{"K": Integer(-1), "Columns": Integer(8)},
	}
	data := faxBits(t, "H", "W3", "B5")
	if dec := DecodeRecoveringLimit(d, data, nil, 1); dec.Recovered || len(dec.Data) != 1 {
		t.Errorf("one byte of output under a one-byte limit: %+v", dec)
	}
	data = faxBits(t, "H", "W3", "B5", "V0", "V0")
	if dec := DecodeRecoveringLimit(d, data, nil, 1); !dec.Recovered {
		t.Errorf("three rows under a one-byte limit were not refused: %+v", dec)
	}
}
