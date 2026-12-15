package reader

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// F1: a syntax error noted before a budget refusal masks the refusal.
func TestR20ProbeMaskedRefusal(t *testing.T) {
	bomb := r19InlineBomb(1, 1<<20)
	for _, prefix := range []string{"", ") ", "> ", "} ", "<zz> ", "] "} {
		content := append([]byte(prefix), bomb...)
		content = append(content, bytes.Repeat([]byte("q "), 50)...)
		d := r19OneContent(t, content)
		d.SetDecodeBudget(DecodeBudget{Limit: 4096})
		ops, err := d.PageOperations(1)
		t.Logf("prefix=%q content=%dB ops=%d err=%v isOverBudget=%v", prefix, len(content), len(ops), err, errors.Is(err, ErrOverBudget))
		if !errors.Is(err, ErrOverBudget) {
			t.Errorf("prefix %q: refusal masked: err=%v ops=%d", prefix, err, len(ops))
		}
	}
}

// F1b: same through the scanner's Err with the default budget and the ceiling.
func TestR20ProbeMaskedCeiling(t *testing.T) {
	for _, prefix := range []string{"", ") "} {
		content := append([]byte(prefix), r19InlineBomb(40, 1<<20)...)
		d := r19OneContent(t, content)
		ops, err := d.PageOperations(1)
		t.Logf("prefix=%q file content=%dB ops=%d delivered=%d ceiling=%d err=%v", prefix, len(content), len(ops), d.delivered, d.deliveryCeiling(), err)
		if d.delivered > d.deliveryCeiling() && !errors.Is(err, ErrOverBudget) {
			t.Errorf("prefix %q: ceiling crossed (%d > %d) and err=%v with %d ops", prefix, d.delivered, d.deliveryCeiling(), err, len(ops))
		}
	}
}

// F4: an over-limit decode that is refused by the caller's limit charges nothing.
func TestR20ProbeZeroChargeRefusals(t *testing.T) {
	const limit = 1 << 20
	z := deflate(make([]byte, 4*limit))
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 612 792] /Resources << >> >>")
	b.obj(3, "<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>")
	b.streamObj(4, "/Filter /FlateDecode", z)
	file := b.table("/Root 1 0 R")
	d, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	var hook int64
	d.SetDecodeBudget(DecodeBudget{Limit: limit, Charge: func(n int64) error { hook += n; return nil }})
	o, err := d.Get(Ref{Num: 4})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := o.(*Stream)
	if !ok {
		t.Fatalf("object 4 is a %T", o)
	}
	const rounds = 200
	refused := 0
	for i := 0; i < rounds; i++ {
		dec := d.DecodeStreamRecovering(s)
		if dec.Recovered && errors.Is(dec.Cause, ErrOverBudget) {
			refused++
		}
	}
	t.Logf("file=%dB ceiling=%d rounds=%d refused=%d inflated(hook)=%d delivered=%d", len(file), d.deliveryCeiling(), rounds, refused, hook, d.delivered)
	if hook > d.deliveryCeiling() && d.delivered <= d.deliveryCeiling() {
		t.Errorf("inflated %d bytes (%.1fx the ceiling %d) while delivered=%d: work is not charged", hook, float64(hook)/float64(d.deliveryCeiling()), d.deliveryCeiling(), d.delivered)
	}
	// Same through the page accessor.
	hook = 0
	before := d.delivered
	var perr error
	for i := 0; i < rounds; i++ {
		_, perr = d.PageContentDecoded(1)
	}
	t.Logf("PageContentDecoded x%d: inflated(hook)=%d delivered delta=%d last err=%v", rounds, hook, d.delivered-before, perr)
	if hook > d.deliveryCeiling() && d.delivered <= d.deliveryCeiling() {
		t.Errorf("page accessor: inflated %d bytes, delivered=%d, ceiling=%d", hook, d.delivered, d.deliveryCeiling())
	}
}

// F5: a meter with a non-positive limit.
func TestR20ProbeNonPositiveLimit(t *testing.T) {
	z := deflate(make([]byte, 1<<16))
	for _, lim := range []int64{0, -1, -40000} {
		done := make(chan string, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- "PANIC"
				}
			}()
			out, err := flateDecodeLimit(z, lim)
			if err != nil {
				done <- "refused"
				return
			}
			_ = out
			done <- "returned data"
		}()
		select {
		case r := <-done:
			t.Logf("limit=%d: %s", lim, r)
			if r != "refused" {
				t.Errorf("limit=%d: %s", lim, r)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("limit=%d: no answer in 5s (spins)", lim)
		}
	}
}
