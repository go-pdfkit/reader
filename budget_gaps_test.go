package reader

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

// inlineBomb is a content stream whose inline image is a Flate bomb (1 MiB of
// zeros for a 1x1 image, so the trial never matches) followed by many EI
// keywords, each a candidate end that would decode the same bomb again.
func inlineBomb(t testing.TB, candidates int) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("q BI /W 1 /H 1 /BPC 8 /CS /G /F /Fl ID ")
	b.Write(flateOf(t, make([]byte, 1<<20)))
	for i := 0; i < candidates; i++ {
		b.WriteString(" EI x")
	}
	b.WriteString(" Q")
	return b.Bytes()
}

// TestInlineImageTrialsShareOneBudget (gap a): the trial decodes of every
// candidate EI are charged to the hook and share one ceiling, so a stream of
// many EIs cannot decode the bomb once per candidate.
func TestInlineImageTrialsShareOneBudget(t *testing.T) {
	const limit = 4 << 20
	h := &hook{}
	_, err := OperationsBudget(inlineBomb(t, 50), DecodeBudget{Limit: limit, Charge: h.charge})
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("scan error %v, want ErrOverBudget", err)
	}
	if h.total > limit || h.total < 1<<20 {
		t.Fatalf("charged %d, want between 1 MiB and %d", h.total, limit)
	}
	// A hook that refuses stops the search at once.
	var seen int64
	_, err = OperationsBudget(inlineBomb(t, 50), DecodeBudget{Charge: func(n int64) error {
		if seen+n > 100000 {
			return errors.New("page account full")
		}
		seen += n
		return nil
	}})
	if !errors.Is(err, ErrOverBudget) || seen > 100000 {
		t.Fatalf("hook refusal: err %v, seen %d", err, seen)
	}
}

func TestScannerTakesItsBudgetFromSetDecodeBudget(t *testing.T) {
	h := &hook{}
	s := NewContentScanner(inlineBomb(t, 5))
	s.SetDecodeBudget(DecodeBudget{Limit: 1 << 16, Charge: h.charge})
	for _, ok := s.Next(); ok; _, ok = s.Next() {
	}
	if !errors.Is(s.Err(), ErrOverBudget) {
		t.Fatalf("scanner error %v", s.Err())
	}
}

// A well-formed inline image is still found, and its trial decode is charged.
func TestInlineImageStillFoundUnderABudget(t *testing.T) {
	h := &hook{}
	packed := flateOf(t, []byte{1, 2})
	data := append([]byte("BI /W 2 /H 1 /BPC 8 /CS /G /F /Fl ID "), packed...)
	data = append(data, []byte(" EI Q")...)
	ops, err := OperationsBudget(data, DecodeBudget{Limit: 1 << 16, Charge: h.charge})
	// The two samples, plus the input the trial read.
	if want := int64(2 + len(packed)); err != nil || len(ops) != 2 || h.total != want {
		t.Fatalf("ops %d, err %v, charged %d, want %d", len(ops), err, h.total, want)
	}
}

// The document's budget reaches the scanner PageOperations builds.
func TestPageOperationsChargesInlineImagesToTheDocument(t *testing.T) {
	content := inlineBomb(t, 20)
	file := miniPDF(map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >>",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		3: "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] /Contents 4 0 R >>",
		4: fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
	}, 5)
	doc, err := OpenWithOptions(file, WithDecodeBudget(DecodeBudget{Limit: 2 << 20}))
	if err != nil {
		t.Fatal(err)
	}
	h := &hook{}
	doc.SetDecodeBudget(DecodeBudget{Limit: 2 << 20, Charge: h.charge})
	// The scan runs into the budget, and PageOperations says so (it used to
	// return what it had, as a page that was read).
	if _, err := doc.PageOperations(1); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("a page past the budget read as err=%v", err)
	}
	if h.total < 1<<20 || h.total > 2<<20+int64(len(content)) {
		t.Fatalf("inline trials charged %d to the document hook", h.total)
	}
}

// TestLZWDictionaryIsChargedBeforeItGrows (gap c): the dictionary copies are
// working memory, counted against the ceiling and the hook before they are made.
func TestLZWDictionaryIsChargedBeforeItGrows(t *testing.T) {
	c := bombs(t)["LZW"] // 200 output bytes, about 400 more in the dictionary
	h := &hook{}
	dec := DecodeRecoveringBudget(streamDict(c.filter, c.parm), c.raw, nil, DecodeBudget{Limit: 1 << 20, Charge: h.charge})
	if dec.Recovered || len(dec.Data) != 200 || h.total <= 200 {
		t.Fatalf("recovered %v, %d bytes, charged %d (want more than the 200 produced)", dec.Recovered, len(dec.Data), h.total)
	}
	// A hook that refuses at 250 stops it while the dictionary grows: the
	// output alone (200 bytes) would have fitted.
	var seen int64
	dec = DecodeRecoveringBudget(streamDict(c.filter, c.parm), c.raw, nil, DecodeBudget{Limit: 1 << 20, Charge: func(n int64) error {
		if seen+n > 250 {
			return errors.New("full")
		}
		seen += n
		return nil
	}})
	if !errors.Is(dec.Cause, ErrOverBudget) || seen > 250 {
		t.Fatalf("a dictionary past the hook's ceiling was not refused: %v, seen %d", dec.Cause, seen)
	}
	// Refused at the very first dictionary entry: one output byte, then the
	// two bytes of the entry that would hold it.
	seen = 0
	dec = DecodeRecoveringBudget(streamDict(c.filter, c.parm), c.raw, nil, DecodeBudget{Charge: func(n int64) error {
		if seen+n > 2 {
			return errors.New("full")
		}
		seen += n
		return nil
	}})
	if !errors.Is(dec.Cause, ErrOverBudget) || seen != 2 {
		t.Fatalf("first dictionary entry: %v, seen %d", dec.Cause, seen)
	}
}

// A Clear drops the dictionary, and its memory stops counting.
func TestLZWClearReleasesTheDictionary(t *testing.T) {
	m := &meter{limit: 100}
	if err := m.scratch(60); err != nil {
		t.Fatal(err)
	}
	m.release(60)
	if m.room() != 100 {
		t.Fatalf("room %d after release", m.room())
	}
	if err := m.scratch(201); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("working memory past twice the ceiling: %v", err)
	}
	if err := m.scratch(-1); err == nil {
		t.Fatal("a negative charge was accepted")
	}
}

// TestPredictorBuffersAreChargedBeforeTheyAreMade (gap c): one 1000-byte row
// costs 1000 of output plus two scratch rows, all charged before allocation.
func TestPredictorBuffersAreChargedBeforeTheyAreMade(t *testing.T) {
	data := append([]byte{0}, make([]byte, 1000)...)
	parm := Dict{"Predictor": Integer(12), "Columns": Integer(1000)}

	h := &hook{}
	out, err := applyPredictorMeter(data, parm, nil, newMeter(DecodeBudget{Limit: 3000, Charge: h.charge}))
	if err != nil || len(out) != 1000 || h.total != 3000 {
		t.Fatalf("png: %d bytes, err %v, charged %d (want 3000)", len(out), err, h.total)
	}
	// A hook that refuses at 2500 stops it before the output is made.
	var seen int64
	out, err = applyPredictorMeter(data, parm, nil, newMeter(DecodeBudget{Limit: 3000, Charge: func(n int64) error {
		if seen+n > 2500 {
			return errors.New("full")
		}
		seen += n
		return nil
	}}))
	if !errors.Is(err, ErrOverBudget) || out != nil || seen > 2500 {
		t.Fatalf("png past the hook's ceiling: out %d, err %v, seen %d", len(out), err, seen)
	}
	// Refused while the two scratch rows are charged, before any output.
	seen = 0
	out, err = applyPredictorMeter(data, parm, nil, newMeter(DecodeBudget{Charge: func(n int64) error {
		if seen+n > 1500 {
			return errors.New("full")
		}
		seen += n
		return nil
	}}))
	if !errors.Is(err, ErrOverBudget) || out != nil || seen != 0 {
		t.Fatalf("png scratch rows: out %d, err %v, seen %d", len(out), err, seen)
	}
	// TIFF copies its input: one charge of len(data), no scratch.
	h = &hook{}
	tiff := Dict{"Predictor": Integer(2), "Columns": Integer(10)}
	if out, err = applyPredictorMeter(make([]byte, 100), tiff, nil, newMeter(DecodeBudget{Limit: 100, Charge: h.charge})); err != nil || len(out) != 100 || h.total != 100 {
		t.Fatalf("tiff: %d bytes, err %v, charged %d", len(out), err, h.total)
	}
	if _, err = applyPredictorMeter(make([]byte, 100), tiff, nil, newMeter(DecodeBudget{Limit: 99})); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("tiff past the ceiling: %v", err)
	}
}

// The deprecated free functions still work, and DecodeBudgeted names its budget.
func TestDecodeBudgetedNamesItsBudget(t *testing.T) {
	d := Dict{"Filter": Name("FlateDecode")}
	raw := flateOf(t, make([]byte, 1000))
	if out, _, err := DecodeBudgeted(d, raw, nil, DecodeBudget{Limit: 100}); !errors.Is(err, ErrOverBudget) || out != nil {
		t.Fatalf("DecodeBudgeted: %v", err)
	}
	if out, _, err := Decode(d, raw, nil); err != nil || len(out) != 1000 {
		t.Fatalf("Decode: %v", err)
	}
	s := &Stream{Dict: d, Raw: raw}
	if out, _, err := DecodeStream(s, nil); err != nil || len(out) != 1000 {
		t.Fatalf("DecodeStream: %v", err)
	}
	if r := DecodeStreamRecovering(s, nil); r.Recovered || len(r.Data) != 1000 {
		t.Fatalf("DecodeStreamRecovering: %+v", r)
	}
}
