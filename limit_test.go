package reader

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// A caller that holds a budget passes what is left, and the stream is cut short
// while it inflates: the prefix comes back flagged, never the whole of it.
func TestDecodeRecoveringLimitStopsInflating(t *testing.T) {
	raw := flateCompress(bytes.Repeat([]byte("x"), 1<<20))
	d := Dict{"Filter": Name("FlateDecode")}

	whole := DecodeRecovering(d, raw, nil)
	if whole.Recovered || len(whole.Data) != 1<<20 {
		t.Fatalf("unlimited: recovered=%v, %d bytes", whole.Recovered, len(whole.Data))
	}
	got := DecodeRecoveringLimit(d, raw, nil, 1000)
	if !got.Recovered || got.Cause == nil {
		t.Fatalf("limited to 1000: %+v", got.Cause)
	}
	if int64(len(got.Data)) > 1000 {
		t.Errorf("limited to 1000 bytes, %d came back", len(got.Data))
	}
	if all := DecodeRecoveringLimit(d, raw, nil, 1<<20); all.Recovered {
		t.Errorf("a limit that fits refused the stream: %v", all.Cause)
	}
}

// A filter that is not Flate is judged once its output exists.
func TestDecodeRecoveringLimitJudgesOtherFilters(t *testing.T) {
	// 0xFF 0x41 is a run of 2 copies of 'A' (257-255); 129 EOD ends it.
	raw := []byte{0xFF, 'A', 128}
	d := Dict{"Filter": Name("RunLengthDecode")}
	if got := DecodeRecoveringLimit(d, raw, nil, 100); got.Recovered || len(got.Data) != 2 {
		t.Fatalf("within the limit: %+v %q", got.Cause, got.Data)
	}
	got := DecodeRecoveringLimit(d, raw, nil, 1)
	if !got.Recovered || len(got.Data) != 0 {
		t.Errorf("past the limit: recovered=%v data=%q", got.Recovered, got.Data)
	}
}

// The limit of a page is shared by its streams, not given to each.
func TestPageContentDecodedLimitIsOnThePage(t *testing.T) {
	body := bytes.Repeat([]byte("q Q\n"), 1000)
	build := func() *Document {
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 1 1] >>")
		b.obj(3, "<< /Type /Page /Parent 2 0 R /Contents [4 0 R 5 0 R 6 0 R] >>")
		for n := 4; n <= 6; n++ {
			b.streamObj(n, "/Filter /FlateDecode", flateCompress(body))
		}
		d, err := Open(b.table("/Root 1 0 R"))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := build()
	if dec, err := d.PageContentDecodedLimit(1, 100000); err != nil || dec.Recovered || len(dec.Data) != 3*len(body)+2 {
		t.Fatalf("a limit that fits: %v recovered=%v %d bytes", err, dec.Recovered, len(dec.Data))
	}
	dec, err := d.PageContentDecodedLimit(1, int64(len(body))+100)
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Recovered {
		t.Error("three streams past one stream's budget were not flagged")
	}
	if int64(len(dec.Data)) > int64(len(body))+100 {
		t.Errorf("the page limit is %d, %d bytes came back", len(body)+100, len(dec.Data))
	}
}

// A limit that means nothing (below 1) or more than the package allows is the
// package's own cap, and a page that is not there is still an error.
func TestLimitsOutOfRangeMeanTheCap(t *testing.T) {
	raw := flateCompress([]byte("hello"))
	d := Dict{"Filter": Name("FlateDecode")}
	for _, limit := range []int64{0, -5, maxDecodedSize * 2} {
		if got := DecodeRecoveringLimit(d, raw, nil, limit); got.Recovered || string(got.Data) != "hello" {
			t.Errorf("limit %d: recovered=%v %q", limit, got.Recovered, got.Data)
		}
	}
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 1 1] >>")
	b.obj(3, "<< /Type /Page /Parent 2 0 R /Contents [4 0 R 5 0 R] >>")
	b.streamObj(4, "", []byte("q Q"))
	b.streamObj(5, "", []byte("q Q"))
	doc, err := Open(b.table("/Root 1 0 R"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doc.PageContentDecodedLimit(9, 0); err == nil {
		t.Error("page 9 of a one-page file was found")
	}
	if dec, err := doc.PageContentDecodedLimit(1, 0); err != nil || dec.Recovered || string(dec.Data) != "q Q\nq Q" {
		t.Errorf("limit 0: %v %+v", err, dec)
	}
	// The first stream fills the budget exactly, so the second has none left.
	dec, err := doc.PageContentDecodedLimit(1, 3)
	if err != nil || !dec.Recovered || dec.Cause == nil || string(dec.Data) != "q Q" {
		t.Errorf("budget spent: %v %+v %q", err, dec.Cause, dec.Data)
	}
}

// Operands wait for an operator, so a stream of numbers with none must not keep
// them all.
func TestOperandsAreCapped(t *testing.T) {
	was := maxOperands
	maxOperands = 8
	defer func() { maxOperands = was }()

	s := NewContentScanner([]byte(strings.Repeat("1 ", 1000) + "m"))
	op, ok := s.Next()
	if !ok || op.Operator != "m" {
		t.Fatalf("got %+v, %v", op, ok)
	}
	if len(op.Operands) != 8 {
		t.Errorf("%d operands kept, want 8", len(op.Operands))
	}
	if s.Err() == nil {
		t.Error("dropping operands was not reported")
	}
	if fmt.Sprint(op.Operands[0]) == "" {
		t.Error("empty operand")
	}
}
