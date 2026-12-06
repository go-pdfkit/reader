package reader

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"testing"
)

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
	if &a.Data[0] == &b.Data[0] {
		t.Error("a 1 KiB stream was kept")
	}
}
