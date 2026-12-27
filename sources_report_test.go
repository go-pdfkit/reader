package reader

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// split separates the definitions the document reads cleanly from the ones
// [Document.ObjectSources] reports.
func split(t testing.TB, d *Document) (map[int]string, []ObjectSource) {
	t.Helper()
	srcs, err := d.ObjectSources()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.IsSortedFunc(srcs, func(a, b ObjectSource) int {
		if a.Ref.Num < b.Ref.Num || a.Ref.Num == b.Ref.Num && a.Err == nil && b.Err != nil {
			return -1
		}
		if a.Ref.Num > b.Ref.Num || a.Ref.Num == b.Ref.Num && a.Err != nil && b.Err == nil {
			return 1
		}
		return 0
	}) {
		t.Errorf("not in order: %v", srcs)
	}
	clean := map[int]string{}
	var reports []ObjectSource
	for _, s := range srcs {
		if cap(s.Bytes) != len(s.Bytes) {
			t.Errorf("object %d: appending to the bytes would write into the file", s.Ref.Num)
		}
		if s.Err != nil {
			reports = append(reports, s)
			continue
		}
		if _, ok := clean[s.Ref.Num]; ok {
			t.Errorf("object %d is read twice", s.Ref.Num)
		}
		clean[s.Ref.Num] = string(s.Bytes)
	}
	return clean, reports
}

// marks writes each report as its number and the reasons it wraps: U
// unreadable, N not used, S object stream, X cross-reference; "stm" says it is
// held in an object stream.
func marks(reports []ObjectSource) []string {
	var out []string
	for _, r := range reports {
		m := fmt.Sprintf("%d ", r.Ref.Num)
		for _, c := range []struct {
			err  error
			mark string
		}{{ErrNotUsed, "N"}, {ErrUnreadable, "U"}, {ErrObjectStream, "S"}, {ErrCrossReference, "X"}} {
			if errors.Is(r.Err, c.err) {
				m += c.mark
			}
		}
		if r.InObjectStream {
			m += " stm"
		}
		out = append(out, m)
	}
	return out
}

func wantMarks(t testing.TB, got []ObjectSource, want ...string) {
	t.Helper()
	if !slices.Equal(marks(got), want) {
		t.Errorf("reports %q, want %q", marks(got), want)
		for _, r := range got {
			t.Logf("%d %q: %v", r.Ref.Num, r.Bytes, r.Err)
		}
	}
}

// tableFile is a complete document whose object 8 is written as text.
func tableFile(text string) []byte {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.offsets[8] = b.buf.Len()
	b.buf.WriteString(text + "\n")
	b.obj(9, "(nine)")
	return b.table("/Root 1 0 R")
}

// Every entry in use that the document cannot read is in the result, with what
// it was written as.
func TestObjectSourcesReportsWhatCannotBeRead(t *testing.T) {
	for _, text := range []string{
		"8 0 obj\n<< /Z 5-3 /S (SECRET) >>\nendobj",
		"8 0 obj\n<< /Length 6 /Z 1 5-3 foo >>\nstream\nSECRET\nendstream\nendobj",
		"8 0 obj\n[-50 0 612 792 5-3 foo (SECRET)]\nendobj",
		"8 0 obj\n<< /S (SECRET) ) >>\nendobj",
		"8 0 obj\n<< /S (SECRET) } >>\nendobj",
		"8 0 obj\n(SECRET never closed\nendobj",
		"8 0 obj\n<< /Length 4 >>\nstream\nSECRET",
		// The value reads; what follows it does not.
		"8 0 obj\n[1] ) 5-3 (SECRET)\nendobj",
		// An "obj" that heads nothing ends nothing.
		"8 0 obj\n[1] foo obj (SECRET)\nendobj",
		// The header itself.
		"8 -1 obj (SECRET) endobj",
	} {
		t.Run(text, func(t *testing.T) {
			clean, reports := split(t, opened(t, tableFile(text)))
			if _, ok := clean[8]; ok {
				t.Errorf("object 8 is read cleanly: %q", clean[8])
			}
			wantMarks(t, reports, "8 U")
			if len(reports) == 1 && !bytes.Contains(reports[0].Bytes, []byte("SECRET")) {
				t.Errorf("bytes %q", reports[0].Bytes)
			}
			if clean[9] == "" {
				t.Error("object 9 is missing")
			}
		})
	}
}

// Two unreadable objects do not share bytes: each runs up to the next one.
func TestObjectSourcesBoundsWhatCannotBeRead(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(3, "<< /Z 5-3 >>")
	b.obj(4, "<< /Z 7-1 >>")
	d := opened(t, b.table("/Root 1 0 R"))
	_, reports := split(t, d)
	wantMarks(t, reports, "3 U", "4 U")
	if got := string(reports[0].Bytes); got != "3 0 obj\n<< /Z 5-3 >>\nendobj\n" {
		t.Errorf("object 3: %q", got)
	}
	if got := string(reports[1].Bytes); !strings.HasPrefix(got, "4 0 obj\n<< /Z 7-1 >>\nendobj\nxref") {
		t.Errorf("object 4: %q", got)
	}
}

// An entry whose offset holds another object's number: the rebuild finds no
// such object, and the entry is still in the result.
func TestObjectSourcesReportsAnEntryTheRebuildLoses(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(9, "(nine)")
	b.offsets[8] = b.offsets[9]
	d := opened(t, b.table("/Root 1 0 R"))
	// An entry in an object stream, and a free one.
	d.xref[7] = xrefEntry{kind: 'o', strmNum: 9}
	d.xref[6] = xrefEntry{kind: 'f'}
	_, reports := split(t, d)
	wantMarks(t, reports, "7 U stm", "8 U")
	if len(reports) == 2 && (reports[0].Bytes != nil || !bytes.HasPrefix(reports[1].Bytes, []byte("9 0 obj"))) {
		t.Errorf("bytes %q and %q", reports[0].Bytes, reports[1].Bytes)
	}
}

// Where the file was rebuilt, two definitions of one number cannot be told from
// an update: the one not read is in the result.
func TestObjectSourcesReportsADefinitionTheRebuildPassedOver(t *testing.T) {
	head := "%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"
	d := opened(t, []byte(head+"5 3 obj (SECRET) endobj\n5 0 obj (new) endobj\n6 0 obj (text 7 0 obj) endobj\n"))
	clean, reports := split(t, d)
	wantMarks(t, reports, "5 N", "7 U")
	if clean[5] != "5 0 obj (new) endobj" {
		t.Errorf("object 5: %q", clean[5])
	}
	if len(reports) == 2 && (reports[0].Ref.Gen != 3 || !bytes.HasPrefix(reports[0].Bytes, []byte("5 3 obj (SECRET)"))) {
		t.Errorf("passed over: %v %q", reports[0].Ref, reports[0].Bytes)
	}
}

// A header inside an object already read is that object's text, not a
// definition passed over.
func TestObjectSourcesPassesOverNoHeaderInsideAnObject(t *testing.T) {
	head := "%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"
	d := opened(t, []byte(head+"6 0 obj (2 0 obj) endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"))
	d.xref[2] = xrefEntry{kind: 'n', offset: int64(bytes.LastIndex(d.buf, []byte("2 0 obj<<")))}
	_, reports := split(t, d)
	wantMarks(t, reports, "2 N")
}

// One table section naming a number twice: the first entry is read and the
// other is in the result.
func TestObjectSourcesReportsASecondEntryOfOneSection(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(3, "(first)")
	second := b.buf.Len()
	b.buf.WriteString("3 0 obj (SECRET) endobj\n")
	file := b.table("/Root 1 0 R")
	entry := fmt.Sprintf("3 1\n%010d 00000 n \n", second)
	twice := fmt.Sprintf("3 1\n%010d 00000 n \n3 1\n0000000000 00000 f \n", b.offsets[3])
	d := opened(t, replaceAll(file, "trailer", entry+twice+"trailer"))
	clean, reports := split(t, d)
	if d.Repaired() {
		t.Fatal("rebuilt")
	}
	// The table's own entry for 3 comes first; the second offset and the free
	// entry disagree with it, and the repeat of it does not.
	wantMarks(t, reports, "3 N")
	if clean[3] != "3 0 obj\n(first)\nendobj" {
		t.Errorf("object 3: %q", clean[3])
	}
	if len(reports) == 1 && !bytes.HasPrefix(reports[0].Bytes, []byte("3 0 obj (SECRET)")) {
		t.Errorf("bytes %q", reports[0].Bytes)
	}
}

// stmFile is a rebuilt file with one object stream, number 3.
func stmFile(t testing.TB, n int, idx, body string) *Document {
	return opened(t, pbObjStmFile(t, n, len(idx), []byte(idx+body)))
}

func TestObjectSourcesReportsEveryDefinitionInAnObjectStream(t *testing.T) {
	const bad, good = "[-50 0 612 792 0 5-3 foo (SECRET)] ", "[0 0 612 792] "
	for _, c := range []struct {
		name     string
		n        int
		idx      string
		body     string
		read     string
		want     []string
		reported string
	}{
		{"one, unreadable", 1, "8 0 ", bad, "", []string{"8 U stm"}, bad},
		{"first unreadable", 2, fmt.Sprintf("8 0 8 %d ", len(bad)), bad + good, good, []string{"8 NU stm"}, bad},
		{"last unreadable", 2, fmt.Sprintf("8 0 8 %d ", len(good)), good + bad, good, []string{"8 NU stm"}, bad},
		{"both read", 2, "8 0 8 4 ", "(a) (b) ", "(b) ", []string{"8 N stm"}, "(a) "},
		{"inside an earlier one", 2, "7 0 8 2 ", "[1 2 3] ", "", []string{"8 NU stm"}, ""},
		{"outside the data", 2, "7 0 8 999999 ", "[1] ", "", []string{"8 NU stm"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := stmFile(t, c.n, c.idx, c.body)
			// The table would not have the numbers nothing was read for.
			if c.read == "" && c.name == "one, unreadable" {
				d.xref[8] = xrefEntry{kind: 'o', strmNum: 3}
			}
			clean, reports := split(t, d)
			if clean[8] != c.read {
				t.Errorf("read %q, want %q", clean[8], c.read)
			}
			wantMarks(t, reports, c.want...)
			if len(reports) == 1 && string(reports[0].Bytes) != c.reported {
				t.Errorf("reported %q, want %q", reports[0].Bytes, c.reported)
			}
		})
	}
}

// The table's word against the stream's.
func TestObjectSourcesReportsAContainerThatDisagrees(t *testing.T) {
	d := stmFile(t, 1, "8 0 ", "(SECRET) ")
	// The table has 8 in the file, and no section ever had it in the stream; it
	// has 7 in the stream, which does not hold it.
	d.xref[8] = d.xref[1]
	d.xref[7] = xrefEntry{kind: 'o', strmNum: 3}
	_, reports := split(t, d)
	wantMarks(t, reports, "7 U stm", "8 U", "8 N stm")

	// The same, where an older section did have it there: an update.
	d = stmFile(t, 1, "8 0 ", "(old) ")
	d.xref[8] = xrefEntry{kind: 'f'}
	d.listed = map[xrefPlace]bool{{num: 8, strm: 3}: true}
	_, reports = split(t, d)
	wantMarks(t, reports)
}

func TestObjectSourcesReportsAnObjectStreamItCannotReadInFull(t *testing.T) {
	for _, c := range []struct {
		name string
		n    int
		idx  string
		want []string
	}{
		{"fewer pairs than /N", 2, "8 0 ", []string{"3 S"}},
		{"more pairs than /N", 1, "8 0 9 4 ", []string{"3 S"}},
		{"not a number", 2, "8 0 x y ", []string{"3 S"}},
		{"no objects at all", 0, "", nil},
		{"a negative count", -1, "", []string{"3 S"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			idx := c.idx
			if idx == "" {
				idx = " "
			}
			_, reports := split(t, stmFile(t, c.n, idx, "(a) (b) "))
			wantMarks(t, reports, c.want...)
		})
	}
	// Data that stops in the middle: what decoded is read, and the stream is
	// still reported.
	t.Run("cut short", func(t *testing.T) {
		z := pbDeflate(t, []byte("8 0 (a) "))
		z = z[:len(z)-4]
		file := fmt.Sprintf("%%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n3 0 obj<</Type/ObjStm/N 1/First 4/Filter/FlateDecode/Length %d>>stream\n%s\nendstream endobj\ntrailer<</Root 1 0 R>>\n", len(z), z)
		_, reports := split(t, opened(t, []byte(file)))
		wantMarks(t, reports, "3 S")
	})
}

// Numbers at the ends of what an int holds are still put in order.
func TestObjectSourcesOrdersExtremeNumbers(t *testing.T) {
	idx := fmt.Sprintf("%d 0 %d 4 8 8 ", math.MaxInt-1, math.MinInt+1)
	d := stmFile(t, 3, idx, "(a) (b) (c) ")
	delete(d.xref, math.MaxInt-1)
	delete(d.xref, math.MinInt+1)
	_, reports := split(t, d)
	wantMarks(t, reports, fmt.Sprintf("%d N stm", math.MinInt+1), fmt.Sprintf("%d N stm", math.MaxInt-1))
}

func TestObjectSourcesReportsCrossReferencesItCannotReadInFull(t *testing.T) {
	plain := func(trailer string) []byte {
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
		return b.table("/Root 1 0 R " + trailer)
	}
	chain := func(sections int) []byte {
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
		prev := 0
		for range sections {
			at := b.buf.Len()
			fmt.Fprintf(&b.buf, "xref\n1 2\n%010d 00000 n \n%010d 00000 n \ntrailer\n<< /Root 1 0 R", b.offsets[1], b.offsets[2])
			if prev > 0 {
				fmt.Fprintf(&b.buf, " /Prev %d", prev)
			}
			b.buf.WriteString(" >>\n")
			prev = at
		}
		fmt.Fprintf(&b.buf, "startxref\n%d\n%%%%EOF\n", prev)
		return b.bytesOf()
	}
	for name, c := range map[string]struct {
		file []byte
		want []string
	}{
		"nothing wrong":                 {plain(""), nil},
		"a hybrid section at nothing":   {plain("/XRefStm 3"), []string{"0 X"}},
		"a hybrid offset not a number":  {plain("/XRefStm /No"), []string{"0 X"}},
		"an older section not a number": {plain("/Prev /No"), []string{"0 X"}},
		"a subsection below zero":       {replaceAll(plain(""), "trailer", "-4 1\n0000000009 00000 n \ntrailer"), []string{"0 X"}},
		"as many sections as are read":  {chain(maxXrefSections), nil},
		"more sections than are read":   {chain(maxXrefSections + 1), []string{"0 X"}},
		"a stream with rows missing":    {replaceAll(xrefStreamFile(), "/Size 6 /W", "/Size 9 /W"), []string{"0 X"}},
		"a stream with all of its rows": {xrefStreamFile(), nil},
		"a rebuilt file is read whole":  {withoutStartxref(plain("/Prev /No")), nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, reports := split(t, opened(t, c.file))
			wantMarks(t, reports, c.want...)
		})
	}
}

// Numbers past what an int holds wrap below zero: no entry is kept for them.
func TestObjectSourcesReportsNumbersThatWrap(t *testing.T) {
	_, reports := split(t, opened(t, replaceAll(onePage(), "trailer", fmt.Sprintf("%d 2\n0000000000 00000 f \n0000000000 00000 f \ntrailer", math.MaxInt))))
	wantMarks(t, reports, "0 X")

	// A stream's subsection, of which every row is carried.
	for first, want := range map[int]bool{math.MaxInt: true, math.MaxInt - 1: false} {
		d := &Document{}
		d.noteDeclared([]int{first, 2}, 2)
		if d.xrefShort != want {
			t.Errorf("/Index [%d 2]: short %v, want %v", first, d.xrefShort, want)
		}
	}
}

// The text of a report names the offset, so offset 0 can be told apart.
func TestObjectSourcesSaysOffsetZero(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(9, "(nine)")
	b.offsets[8] = 0
	_, reports := split(t, opened(t, b.table("/Root 1 0 R")))
	wantMarks(t, reports, "8 U")
	if len(reports) == 1 && !strings.HasSuffix(reports[0].Err.Error(), "offset 0") {
		t.Errorf("err %v", reports[0].Err)
	}
	if got := unreadableAt(8, xrefEntry{kind: 'n'}).Err.Error(); !strings.HasSuffix(got, "offset 0") {
		t.Errorf("err %v", got)
	}
}

// A number too wide for this platform is an entry nobody can follow.
func TestObjectSourcesReportsAnEntryTooWideToHold(t *testing.T) {
	defer func(c int64) { intCeiling = c }(intCeiling)
	intCeiling = 1000
	d := opened(t, onePage())
	d.storeXrefStreamEntry(5, 2, 2000, 0)
	_, reports := split(t, d)
	wantMarks(t, reports, "0 X")

	d = opened(t, replaceAll(onePage(), "trailer", "7 1\n0000000009 02000 n \ntrailer"))
	_, reports = split(t, d)
	wantMarks(t, reports, "0 X")
}

// hybridFile has object stream 3, holding "5 (hidden)", and one section whose
// table and /XRefStm both speak of object 5. stm is the stream the /XRefStm
// puts it in; inFile, when not empty, is a definition the table points to.
func hybridFile(t testing.TB, stm byte, inFile string) []byte {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.streamObj(3, "/Type /ObjStm /N 1 /First 4", []byte("5 0 (hidden) "))
	at := b.buf.Len()
	b.streamObj(4, "/Type /XRef /Size 6 /W [1 4 2] /Index [5 1]", []byte{2, 0, 0, 0, stm, 0, 0})
	if inFile != "" {
		b.obj(5, inFile)
	} else {
		b.obj(6, "(six)")
	}
	return b.table(fmt.Sprintf("/Root 1 0 R /XRefStm %d", at))
}

// A table and its /XRefStm are one section: where the table wins over an
// object-stream entry, the object in the stream is in the result.
func TestObjectSourcesReportsWhatAHybridSectionHides(t *testing.T) {
	for _, c := range []struct {
		name   string
		stm    byte
		inFile string
		want   []string
	}{
		{"the table has it in the file", 3, "(SECRET)", []string{"5 N stm"}},
		{"the table has it free", 3, "", []string{"5 N stm"}},
		// An entry that leads nowhere, and stream 3's definition besides.
		{"the stream is not a stream", 1, "(SECRET)", []string{"1 S", "5 U stm", "5 N stm"}},
		{"the stream is not there", 9, "(SECRET)", []string{"5 N stm", "5 U stm", "9 S"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := opened(t, hybridFile(t, c.stm, c.inFile))
			_, reports := split(t, d)
			if d.Repaired() {
				t.Fatal("rebuilt")
			}
			wantMarks(t, reports, c.want...)
			if !slices.ContainsFunc(reports, func(r ObjectSource) bool { return bytes.HasPrefix(r.Bytes, []byte("(hidden)")) }) {
				t.Errorf("the hidden definition has no bytes: %v", reports)
			}
		})
	}
}

// An incremental update that replaces an object held in an object stream is
// ordinary: nothing is reported.
func TestObjectSourcesPassesOverAReplacedObjectInAStream(t *testing.T) {
	base := xrefStreamFile()
	prev := bytes.LastIndex(base, []byte("5 0 obj"))
	file := bytes.NewBuffer(base)
	obj := file.Len()
	file.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R >>\nendobj\n")
	tbl := file.Len()
	fmt.Fprintf(file, "xref\n3 1\n%010d 00000 n \ntrailer\n<< /Size 6 /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", obj, prev, tbl)
	d := opened(t, file.Bytes())
	clean, reports := split(t, d)
	if d.Repaired() {
		t.Fatal("rebuilt")
	}
	wantMarks(t, reports)
	if !strings.HasPrefix(clean[3], "3 0 obj") {
		t.Errorf("object 3: %q", clean[3])
	}
}

// Entries lost at one offset, outside the file, are each in the result.
func TestObjectSourcesReportsEntriesLostAtOneOffset(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(9, "(nine)")
	b.offsets[7], b.offsets[8] = 999999, 999999
	d := opened(t, b.table("/Root 1 0 R"))
	_, reports := split(t, d)
	wantMarks(t, reports, "7 U", "8 U")
}
