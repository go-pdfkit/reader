package reader

// Round 19: nothing the reader decodes escapes the document's ceiling. The
// cross-reference chain and the object streams are decoded inside Open and on
// the first lookup, before any consumer has asked for a page; they were charged
// to nothing, so a file of a few KB made gigabytes.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func r19TotalAlloc() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.TotalAlloc
}

// r19XrefChainFile is a /Prev chain of k cross-reference streams, each
// inflating to `decoded` bytes of zeros: all decoded inside Open.
func r19XrefChainFile(k, decoded int) []byte {
	var body bytes.Buffer
	body.WriteString("%PDF-1.5\n")
	off1 := body.Len()
	body.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	off2 := body.Len()
	body.WriteString("2 0 obj\n<< /Type /Pages /Kids [] /Count 0 >>\nendobj\n")
	var w bytes.Buffer
	row := func(f1, f2, f3 int) {
		w.Write([]byte{byte(f1), byte(f2 >> 24), byte(f2 >> 16), byte(f2 >> 8), byte(f2), byte(f3 >> 8), byte(f3)})
	}
	row(0, 0, 65535)
	row(1, off1, 0)
	row(1, off2, 0)
	xd := deflate(w.Bytes())
	prev := body.Len()
	fmt.Fprintf(&body, "10 0 obj\n<< /Type /XRef /Size 3 /W [1 4 2] /Root 1 0 R /Filter /FlateDecode /Length %d >>\nstream\n", len(xd))
	body.Write(xd)
	body.WriteString("\nendstream\nendobj\n")
	bomb := deflate(deflate(make([]byte, decoded)))
	for i := 0; i < k; i++ {
		at := body.Len()
		fmt.Fprintf(&body, "%d 0 obj\n<< /Type /XRef /Size 3 /W [1 4 2] /Index [0 1] /Root 1 0 R /Prev %d /Filter [/FlateDecode /FlateDecode] /Length %d >>\nstream\n", 11+i, prev, len(bomb))
		body.Write(bomb)
		body.WriteString("\nendstream\nendobj\n")
		prev = at
	}
	fmt.Fprintf(&body, "startxref\n%d\n%%%%EOF\n", prev)
	return body.Bytes()
}

// r19ObjStmFile is k pages, each held in its own object stream whose data is a
// doubly deflated run of spaces after one tiny page dictionary.
func r19ObjStmFile(k int, decoded int) []byte {
	var body bytes.Buffer
	body.WriteString("%PDF-1.5\n")
	offs := map[int]int{}
	offs[1] = body.Len()
	body.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	offs[2] = body.Len()
	body.WriteString("2 0 obj\n<< /Type /Pages /Count ")
	fmt.Fprintf(&body, "%d /Kids [", k)
	for i := 0; i < k; i++ {
		fmt.Fprintf(&body, "%d 0 R ", 100+i)
	}
	body.WriteString("] >>\nendobj\n")
	payload := bytes.Repeat([]byte{' '}, decoded)
	for i := 0; i < k; i++ {
		head := fmt.Sprintf("%d 0 ", 100+i)
		copy(payload, head)
		copy(payload[len(head):], "<< /Type /Page /Parent 2 0 R >>")
		data := deflate(deflate(payload))
		num := 1000 + i
		offs[num] = body.Len()
		fmt.Fprintf(&body, "%d 0 obj\n<< /Type /ObjStm /N 1 /First %d /Filter [/FlateDecode /FlateDecode] /Length %d >>\nstream\n", num, len(head), len(data))
		body.Write(data)
		body.WriteString("\nendstream\nendobj\n")
	}
	size := 1000 + k + 1
	xrefNum := 1000 + k
	xrefOff := body.Len()
	offs[xrefNum] = xrefOff
	var w bytes.Buffer
	row := func(f1, f2, f3 int) {
		w.Write([]byte{byte(f1), byte(f2 >> 24), byte(f2 >> 16), byte(f2 >> 8), byte(f2), byte(f3 >> 8), byte(f3)})
	}
	for n := 0; n < size; n++ {
		if n >= 100 && n < 100+k {
			row(2, 1000+(n-100), 0)
		} else if off, ok := offs[n]; ok {
			row(1, off, 0)
		} else {
			row(0, 0, 65535)
		}
	}
	xd := deflate(w.Bytes())
	fmt.Fprintf(&body, "%d 0 obj\n<< /Type /XRef /Size %d /W [1 4 2] /Root 1 0 R /Filter /FlateDecode /Length %d >>\nstream\n", xrefNum, size, len(xd))
	body.Write(xd)
	body.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&body, "startxref\n%d\n%%%%EOF\n", xrefOff)
	return body.Bytes()
}

// TestXrefChainIsDecodedUnderTheCeiling: a 16-section chain of 60 MiB streams
// was a 5.37 GB allocation inside Open. It is now refused at the ceiling.
func TestXrefChainIsDecodedUnderTheCeiling(t *testing.T) {
	const decoded = 60 << 20
	file := r19XrefChainFile(16, decoded)
	before := r19TotalAlloc()
	d, err := Open(file)
	alloc := r19TotalAlloc() - before
	if alloc >= 4*decoded {
		t.Fatalf("Open allocated %d bytes (%d for 16 sections of %d): the chain was decoded outside the ceiling (err=%v)", alloc, 16*decoded, decoded, err)
	}
	// The tables are refused, so the file is read as the damaged one it is
	// (rebuilt from its objects), or not at all: never as a clean chain.
	if err == nil && !d.Repaired() {
		t.Fatalf("Open read a chain past its ceiling as a clean one (structure=%d, ceiling=%d)", d.structural, d.deliveryCeiling())
	}
	if err != nil && !errors.Is(err, ErrOverBudget) {
		t.Fatalf("the refusal is not the ceiling's: %v", err)
	}
}

// TestObjStmDecodesAreChargedToTheCeiling: 16 object streams of 60 MiB each
// decoded with no charge to anything but the per-filter limit.
func TestObjStmDecodesAreChargedToTheCeiling(t *testing.T) {
	const k, decoded = 16, 60 << 20
	file := r19ObjStmFile(k, decoded)
	var hook int64
	d, err := Open(file)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	d.SetDecodeBudget(DecodeBudget{Charge: func(n int64) error { hook += n; return nil }})
	var refused error
	for i := 0; i < k && refused == nil; i++ {
		_, refused = d.Get(Ref{Num: 100 + i})
	}
	if !errors.Is(refused, ErrOverBudget) {
		t.Fatalf("16 object streams of %d bytes past a ceiling of %d were read with err=%v", decoded, d.deliveryCeiling(), refused)
	}
	// The hook counts every stage of a filter chain, so it may hear a little more
	// than the ceiling; it must not hear 16 streams of 60 MiB.
	if hook > 2*d.deliveryCeiling() {
		t.Fatalf("the hook heard %d decoded bytes, past the ceiling %d", hook, d.deliveryCeiling())
	}
	if d.structural > d.deliveryCeiling()+1 {
		t.Fatalf("structure = %d, past the ceiling %d", d.structural, d.deliveryCeiling())
	}
	// And the account stays shut: no further structure decodes once refused.
	if dec := d.decodeRaw(&Stream{Dict: Dict{}, Raw: []byte("x")}, nil); !errors.Is(dec.Cause, ErrOverBudget) {
		t.Fatalf("a document over its structure ceiling decoded again: %d bytes, recovered %v, cause %v", len(dec.Data), dec.Recovered, dec.Cause)
	}
}

// TestObjStmUnderTheCeilingIsStillRead: the charge is not a refusal of every
// object stream: an ordinary one decodes and is accounted.
func TestObjStmUnderTheCeilingIsStillRead(t *testing.T) {
	file := r19ObjStmFile(2, 1<<10)
	d, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if n := d.PageCount(); n != 2 {
		t.Fatalf("pages = %d", n)
	}
	if _, err := d.Page(2); err != nil {
		t.Fatal(err)
	}
	if d.structural < 2<<10 {
		t.Fatalf("structure = %d: two 1 KiB object streams were not charged", d.structural)
	}
}

func r19OneContent(t *testing.T, content []byte) *Document {
	t.Helper()
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 612 792] /Resources << >> >>")
	b.obj(3, "<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>")
	b.streamObj(4, "", content)
	d, err := Open(b.table("/Root 1 0 R"))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestPageOperationsReportsTheRefusal: PageOperations dropped the
// ErrOverBudget OperationsBudget returns, so a truncated page read as a page.
func TestPageOperationsReportsTheRefusal(t *testing.T) {
	d := r19OneContent(t, bytes.Repeat([]byte("q "), 2000))
	d.SetDecodeBudget(DecodeBudget{Limit: 4096})
	ops, err := d.PageOperations(1)
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("a page cut by the budget read as err=%v with %d of 2000 operations", err, len(ops))
	}
	if len(ops) >= 2000 {
		t.Fatalf("nothing was cut: %d operations", len(ops))
	}
	d.SetDecodeBudget(DecodeBudget{})
	if ops, err := d.PageOperations(1); err != nil || len(ops) != 2000 {
		t.Fatalf("under the shipped budget: %d operations, %v", len(ops), err)
	}
}

// r19InlineBomb is the content of `n` inline images, each a Flate stream with
// no /L that inflates to `decoded` bytes: the reader trial-decodes every
// candidate EI to find where the image ends.
func r19InlineBomb(n, decoded int) []byte {
	z := deflate(make([]byte, decoded))
	var c bytes.Buffer
	for i := 0; i < n; i++ {
		c.WriteString("q BI /W 1 /H 1 /BPC 8 /CS /G /F /Fl ID ")
		c.Write(z)
		c.WriteString("\nEI Q\n")
	}
	return c.Bytes()
}

// TestDocumentScannerChargesInlineTrialsToTheCeiling: a scanner a Document
// makes is bound to its budget and to its ceiling; the unbound one was bound to
// neither, so a few KB of content made 5 GiB of trial decodes.
func TestDocumentScannerChargesInlineTrialsToTheCeiling(t *testing.T) {
	d := r19OneContent(t, []byte("q Q"))
	var hook int64
	d.SetDecodeBudget(DecodeBudget{Limit: 1 << 20, Charge: func(n int64) error { hook += n; return nil }})
	data := r19InlineBomb(8, 1<<20)
	s := d.ContentScanner(data)
	for {
		if _, ok := s.Next(); !ok {
			break
		}
	}
	if d.delivered == 0 || hook == 0 {
		t.Fatalf("the trial decodes were not charged: delivered=%d hook=%d", d.delivered, hook)
	}
	if hook != d.delivered {
		t.Fatalf("the hook heard %d and the ceiling %d", hook, d.delivered)
	}
	// Past the ceiling the scan is refused, and says so.
	d2 := r19OneContent(t, []byte("q Q"))
	d2.delivered = d2.deliveryCeiling() - 1
	s2 := d2.ContentScanner(data)
	for {
		if _, ok := s2.Next(); !ok {
			break
		}
	}
	if !errors.Is(s2.Err(), ErrOverBudget) {
		t.Fatalf("a scan past the ceiling ended with err=%v", s2.Err())
	}
	if d2.delivered > d2.deliveryCeiling()+1<<20 {
		t.Fatalf("delivered %d, far past the ceiling %d", d2.delivered, d2.deliveryCeiling())
	}
	// Each trial fits the limit the scanner was built with, but together they
	// do not fit the ceiling: the charge, not the limit, refuses the later ones.
	d4 := r19OneContent(t, []byte("q Q"))
	d4.SetDecodeBudget(DecodeBudget{Limit: 2500})
	d4.delivered = d4.deliveryCeiling() - 10
	s4 := d4.ContentScanner([]byte("q Q"))
	if err := s4.budget.Charge(6); err != nil {
		t.Fatalf("6 bytes of the last 10 were refused: %v", err)
	}
	if err := s4.budget.Charge(6); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("a charge past the ceiling was allowed: %v", err)
	}
	// A scanner with a hook that refuses stops with the hook's error.
	d3 := r19OneContent(t, []byte("q Q"))
	boom := errors.New("boom")
	d3.SetDecodeBudget(DecodeBudget{Charge: func(int64) error { return boom }})
	s3 := d3.ContentScanner(data)
	for {
		if _, ok := s3.Next(); !ok {
			break
		}
	}
	if !errors.Is(s3.Err(), boom) {
		t.Fatalf("the hook's refusal was lost: %v", s3.Err())
	}
}

// TestDocumentScannerWithTheCeilingOff keeps the unmetered path honest: the
// charge to the ceiling is the only thing the switch removes.
func TestDocumentScannerWithTheCeilingOff(t *testing.T) {
	defer func(old bool) { deliveryOn = old }(deliveryOn)
	deliveryOn = false
	d := r19OneContent(t, []byte("q Q"))
	s := d.ContentScanner(r19InlineBomb(1, 1<<10))
	for {
		if _, ok := s.Next(); !ok {
			break
		}
	}
	if d.delivered != 0 {
		t.Fatalf("delivered = %d with the ceiling off", d.delivered)
	}
}

// TestNoDecoderOutsideTheChargedFunctions: every decode the reader makes of its
// own accord goes through decodeRaw (structure) or decodeCharged (content), or
// is the scanner's trial of an inline image. A new call of a package-level
// decoder anywhere else is an unmetered decode, and fails here.
func TestNoDecoderOutsideTheChargedFunctions(t *testing.T) {
	allowed := map[string]int{
		"filter.go":   6, // the package-level API itself: wrappers over DecodeRecoveringBudget
		"document.go": 2, // decodeRaw and decodeCharged
		"inline.go":   1, // the scanner's trial, bound by ContentScanner
	}
	calls := []string{"DecodeRecoveringBudget(", "DecodeRecoveringLimit(", "DecodeRecovering(", "DecodeBudgeted(", "DecodeStream(", "DecodeStreamRecovering("}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Split(string(src), "\n") {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "//") || strings.HasPrefix(l, "func ") {
				continue
			}
			for _, c := range calls {
				if strings.Contains(l, c) && !strings.Contains(l, "d.DecodeStream") {
					n++
					break
				}
			}
		}
		seen += n
		if n != allowed[f] {
			t.Errorf("%s calls a package-level decoder %d times, want %d: a decode outside decodeRaw and decodeCharged is not charged to the ceiling", f, n, allowed[f])
		}
	}
	if seen == 0 {
		t.Fatal("the scan found no decoder call at all: it is not reading the sources")
	}
}
