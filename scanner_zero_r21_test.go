package reader

import (
	"errors"
	"testing"
)

// A zero field of a DecodeBudget means the default for that field, never
// "unlimited", and a scanner a Document made cannot be unbound from the
// document's ceiling by any budget it is given (reviewer, round 21).
func TestR21DocumentScannerCannotShedItsBinding(t *testing.T) {
	data := r19InlineBomb(8, 1<<20)
	var zero DecodeBudget
	for _, c := range []struct {
		name string
		b    DecodeBudget
	}{
		{"zero literal", DecodeBudget{}},
		{"zero variable", zero},
		{"limit only", DecodeBudget{Limit: 1 << 40}},
		{"hook only", DecodeBudget{Charge: func(int64) error { return nil }}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := r19OneContent(t, []byte("q Q"))
			d.delivered = d.deliveryCeiling() - 1
			s := d.ContentScanner(data)
			s.SetDecodeBudget(c.b)
			for {
				if _, ok := s.Next(); !ok {
					break
				}
			}
			if !errors.Is(s.Err(), ErrOverBudget) {
				t.Fatalf("the scan past the ceiling ended with err=%v", s.Err())
			}
		})
	}
}

// A bound scanner's budget can be narrowed, and its hook replaced.
func TestR21DocumentScannerBudgetNarrowsAndReplacesTheHook(t *testing.T) {
	d := r19OneContent(t, []byte("q Q"))
	var docHook, own int64
	d.SetDecodeBudget(DecodeBudget{Limit: 1 << 20, Charge: func(n int64) error { docHook += n; return nil }})
	s := d.ContentScanner([]byte("q Q"))
	if got := s.budget.limit(); got != 1<<20 {
		t.Fatalf("inherited limit = %d", got)
	}
	s.SetDecodeBudget(DecodeBudget{Limit: 1 << 30})
	if got := s.budget.limit(); got != 1<<20 {
		t.Fatalf("a larger Limit widened the scanner to %d", got)
	}
	s.SetDecodeBudget(DecodeBudget{Limit: 1 << 10, Charge: func(n int64) error { own += n; return nil }})
	if got := s.budget.limit(); got != 1<<10 {
		t.Fatalf("a smaller Limit did not narrow the scanner: %d", got)
	}
	if err := s.budget.Charge(7); err != nil {
		t.Fatal(err)
	}
	if own != 7 || docHook != 0 || d.delivered != 7 {
		t.Fatalf("own=%d docHook=%d delivered=%d, want 7 0 7", own, docHook, d.delivered)
	}
	// A nil Charge keeps the document's hook.
	s.SetDecodeBudget(DecodeBudget{Limit: 1 << 10})
	if err := s.budget.Charge(5); err != nil {
		t.Fatal(err)
	}
	if docHook != 5 {
		t.Fatalf("the document's hook heard %d, want 5", docHook)
	}
}

// With no hook anywhere, a bound scanner still charges the ceiling.
func TestR21DocumentScannerWithoutAnyHook(t *testing.T) {
	d := r19OneContent(t, []byte("q Q"))
	s := d.ContentScanner([]byte("q Q"))
	if err := s.budget.Charge(3); err != nil || d.delivered != 3 {
		t.Fatalf("err=%v delivered=%d", err, d.delivered)
	}
}
