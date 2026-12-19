package reader

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"runtime"
	"testing"
)

// alternatingContentFile is n pages that alternate between two flate streams of
// `decoded` spaces each: the memo holds one, so every page is a miss.
func alternatingContentFile(n, decoded int) []byte {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write(bytes.Repeat([]byte(" "), decoded))
	_ = zw.Close()
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n")
	fmt.Fprintf(&f, "2 0 obj<</Type/Pages/Count %d/MediaBox[0 0 9 9]/Kids[", n)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&f, "%d 0 R ", 1000+i)
	}
	f.WriteString("]>>endobj\n")
	for _, num := range []int{5, 6} {
		fmt.Fprintf(&f, "%d 0 obj<</Filter/FlateDecode/Length %d>>stream\n", num, z.Len())
		f.Write(z.Bytes())
		f.WriteString("\nendstream endobj\n")
	}
	for i := 0; i < n; i++ {
		fmt.Fprintf(&f, "%d 0 obj<</Type/Page/Parent 2 0 R/Contents %d 0 R>>endobj\n", 1000+i, 5+i%2)
	}
	f.WriteString("trailer<</Root 1 0 R>>\n")
	return f.Bytes()
}

// Once the document is over its delivery ceiling it decodes nothing more: with
// the memo thrashed by two alternating streams, every page after the refusal
// used to cost a whole inflate before it was refused.
func TestRefusedDocumentDecodesNothingMore(t *testing.T) {
	const pages = 300
	doc, err := Open(alternatingContentFile(pages, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := pagesUntilRefused(t, doc, pages)
	for i := got + 1; i <= pages; i++ {
		if _, err := doc.PageContentDecoded(i); !errors.Is(err, ErrOverBudget) {
			t.Fatalf("page %d after the refusal: %v", i, err)
		}
	}
	runtime.ReadMemStats(&after)
	if got < 1 {
		t.Fatalf("refused after %d pages", got)
	}
	if spent := after.TotalAlloc - before.TotalAlloc; spent > 64<<20 {
		t.Errorf("%d pages allocated %d bytes: a refused document went on decoding", pages, spent)
	}
}

// sharedContentFile is n pages that all name ONE flate content stream that
// inflates to `decoded` spaces.
func sharedContentFile(n, decoded int) []byte {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write(bytes.Repeat([]byte(" "), decoded))
	_ = zw.Close()
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n")
	fmt.Fprintf(&f, "2 0 obj<</Type/Pages/Count %d/MediaBox[0 0 9 9]/Kids[", n)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&f, "%d 0 R ", 1000+i)
	}
	f.WriteString("]>>endobj\n")
	fmt.Fprintf(&f, "5 0 obj<</Filter/FlateDecode/Length %d>>stream\n", z.Len())
	f.Write(z.Bytes())
	f.WriteString("\nendstream endobj\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&f, "%d 0 obj<</Type/Page/Parent 2 0 R/Contents 5 0 R>>endobj\n", 1000+i)
	}
	f.WriteString("trailer<</Root 1 0 R>>\n")
	return f.Bytes()
}

// A content stream that pages share is inflated once: the second page gets the
// same bytes, and without the memo it gets its own.
func TestSharedContentIsDecodedOnce(t *testing.T) {
	doc, err := Open(sharedContentFile(3, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	a, err := doc.PageContentDecoded(1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := doc.PageContentDecoded(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Data) != 1<<20 || len(b.Data) != 1<<20 {
		t.Fatalf("decoded %d and %d bytes, want %d", len(a.Data), len(b.Data), 1<<20)
	}
	if &a.Data[0] != &b.Data[0] {
		t.Error("two pages that share a content stream inflated it twice")
	}
	// Another limit is another question: the memo does not answer it.
	c, err := doc.PageContentDecodedLimit(3, 1<<19)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Data) > 1<<19 {
		t.Errorf("a page given %d bytes got %d", 1<<19, len(c.Data))
	}

	contentMemoOn = false
	defer func() { contentMemoOn = true }()
	d, _ := doc.PageContentDecoded(1)
	e, _ := doc.PageContentDecoded(2)
	if len(d.Data) == 0 || len(e.Data) == 0 {
		t.Fatalf("the pages decoded to %d and %d bytes", len(d.Data), len(e.Data))
	}
	if &d.Data[0] == &e.Data[0] {
		t.Error("the memo is off and two pages still share the bytes: the control measures nothing")
	}
}

// A small stream is not worth keeping.
func TestSmallContentIsNotMemoised(t *testing.T) {
	doc, err := Open(sharedContentFile(2, 1<<10))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := doc.PageContentDecoded(1)
	b, _ := doc.PageContentDecoded(2)
	if len(a.Data) == 0 || len(b.Data) == 0 {
		t.Fatalf("the pages decoded to %d and %d bytes", len(a.Data), len(b.Data))
	}
	if &a.Data[0] == &b.Data[0] {
		t.Error("a 1 KiB stream was kept")
	}
}

// pagesUntilRefused reads pages in order and says how many were delivered
// before the document refused, or -1 if none was refused.
func pagesUntilRefused(t *testing.T, doc *Document, n int) int {
	t.Helper()
	for i := 1; i <= n; i++ {
		if _, err := doc.PageContentDecoded(i); err != nil {
			if !errors.Is(err, ErrOverBudget) {
				t.Fatalf("page %d: %v, want ErrOverBudget", i, err)
			}
			return i - 1
		}
	}
	return -1
}

// The memo is a speed-up and never the bound: every delivery of decoded
// content is charged, memo hit or miss, one stream or an array, any size. The
// bound is deliveryFactor*file + deliveryFloor.
func TestEveryDeliveryIsCharged(t *testing.T) {
	const pages = 400
	cases := []struct {
		name string
		file []byte
	}{
		{"shared 1 MiB", sharedContentFile(pages, 1<<20)},
		{"shared under the memo floor", sharedContentFile(pages, 60<<10)},
		{"shared array", bytes.ReplaceAll(sharedContentFile(pages, 1<<20), []byte("/Contents 5 0 R"), []byte("/Contents[5 0 R 5 0 R]"))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, err := Open(c.file)
			if err != nil {
				t.Fatal(err)
			}
			got := pagesUntilRefused(t, doc, pages)
			if got == -1 {
				t.Fatalf("%d pages of decoded content were all delivered from a %d byte file", pages, len(c.file))
			}
			if got < 1 {
				t.Fatalf("refused after %d pages: the bound is no use to a template shared by a few pages", got)
			}
		})
	}
}

// Sabotage control: without the charge the same file is delivered whole.
func TestDeliveryChargeControl(t *testing.T) {
	doc, err := Open(sharedContentFile(400, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	deliveryOn = false
	defer func() { deliveryOn = true }()
	if got := pagesUntilRefused(t, doc, 400); got != -1 {
		t.Fatalf("refused at page %d with the charge off: the control measures nothing", got)
	}
}

// A memo hit decodes nothing, so the budget's own hook hears of its bytes from
// the delivery: a hook that refuses refuses the second page, not only the first.
func TestStreamOneByteOverTheCeilingIsRefused(t *testing.T) {
	// A stream that inflates to exactly one byte more than the ceiling is not cut
	// short (it reaches the decode bound, no further), so the charge refuses it.
	// The ceiling is 32 file bytes per file byte, so iterate (a contraction: the
	// file shrinks 1000:1) until the length settles, then scan around it.
	base := len(sharedContentFile(1, 9<<20))
	for i := 0; i < 6; i++ {
		base = len(sharedContentFile(1, 32*base+8<<20+1))
	}
	for l := base - 40; l <= base+40; l++ {
		n := 32*l + 8<<20 + 1
		file := sharedContentFile(1, n)
		if len(file) != l {
			continue
		}
		doc, err := Open(file)
		if err != nil {
			t.Fatal(err)
		}
		if int(doc.deliveryCeiling())+1 != n {
			t.Fatalf("ceiling %d, stream %d", doc.deliveryCeiling(), n)
		}
		if _, err := doc.PageContentDecoded(1); !errors.Is(err, ErrOverBudget) {
			t.Fatalf("a stream one byte over the ceiling got %v, want ErrOverBudget", err)
		}
		return
	}
	t.Fatal("no file length is its own fixed point")
}

func TestMemoHitIsReportedToTheHook(t *testing.T) {
	var charged int64
	hook := func(n int64) error {
		charged += n
		if charged > 3<<19 { // 1.5 MiB: one 1 MiB decode and a half
			return errors.New("hook: over")
		}
		return nil
	}
	doc, err := OpenWithOptions(sharedContentFile(3, 1<<20), WithDecodeBudget(DecodeBudget{Charge: hook}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doc.PageContentDecoded(1); err != nil {
		t.Fatalf("the first page: %v", err)
	}
	if _, err := doc.PageContentDecoded(2); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("the memo hit of page 2 got %v, want ErrOverBudget from the hook", err)
	}
}
