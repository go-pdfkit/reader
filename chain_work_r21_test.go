package reader

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func r21Doc(t *testing.T, filter string, payload []byte, contents string) *Document {
	t.Helper()
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 612 792] /Resources << >> >>")
	b.obj(3, "<< /Type /Page /Parent 2 0 R /Contents "+contents+" >>")
	b.streamObj(4, "/Filter "+filter, payload)
	d, err := Open(b.table("/Root 1 0 R"))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Every byte a filter stage produces is charged to the delivery ceiling,
// whatever the outcome of the chain: a chain that inflates and then delivers
// nothing, or fails with a non-budget error, did the work (reviewer, round 21).
func TestR21ChainWorkIsChargedWhateverTheOutcome(t *testing.T) {
	const n = 4 << 20
	for _, c := range []struct {
		name    string
		filter  string
		payload []byte
	}{
		{"flate+hex(whitespace)", "[/FlateDecode /ASCIIHexDecode]", deflate(append(bytes.Repeat([]byte{' '}, n), '>'))},
		{"flate+hex(invalid)", "[/FlateDecode /ASCIIHexDecode]", deflate(bytes.Repeat([]byte{'z'}, n))},
		{"flate+a85(whitespace)", "[/FlateDecode /ASCII85Decode]", deflate(append(bytes.Repeat([]byte{' '}, n), '~', '>'))},
		{"flate+flate(garbage)", "[/FlateDecode /FlateDecode]", deflate(bytes.Repeat([]byte{0xff}, n))},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := r21Doc(t, c.filter, c.payload, "4 0 R")
			var hook int64
			d.SetDecodeBudget(DecodeBudget{Charge: func(k int64) error { hook += k; return nil }})
			o, err := d.Get(Ref{Num: 4})
			if err != nil {
				t.Fatal(err)
			}
			s := o.(*Stream)
			var last Decoded
			for i := 0; i < 100; i++ {
				last = d.DecodeStreamRecovering(s)
			}
			if d.delivered <= d.deliveryCeiling() {
				t.Fatalf("100 decodes inflated %d bytes (ceiling %d) yet only %d were charged", hook, d.deliveryCeiling(), d.delivered)
			}
			if !errors.Is(last.Cause, ErrOverBudget) {
				t.Fatalf("the last decode was not refused: %v", last.Cause)
			}
			if hook > 2*d.deliveryCeiling() {
				t.Fatalf("the work passed the ceiling twice over: %d bytes, ceiling %d", hook, d.deliveryCeiling())
			}
		})
	}
}

// One call, the same stream named many times by /Contents: the ceiling stops
// the work, not the wall clock.
func TestR21OneCallManyRefsIsRefused(t *testing.T) {
	d := r21Doc(t, "[/FlateDecode /ASCIIHexDecode]", deflate(append(bytes.Repeat([]byte{' '}, 4<<20), '>')),
		"["+strings.Repeat("4 0 R ", 300)+"]")
	var hook int64
	d.SetDecodeBudget(DecodeBudget{Charge: func(k int64) error { hook += k; return nil }})
	if _, err := d.PageContentDecoded(1); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("PageContentDecoded = %v, want ErrOverBudget", err)
	}
	if hook > 2*d.deliveryCeiling() {
		t.Fatalf("one call inflated %d bytes, ceiling %d", hook, d.deliveryCeiling())
	}
	if _, err := d.PageOperations(1); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("PageOperations = %v, want ErrOverBudget", err)
	}
}
