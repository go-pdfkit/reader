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
// unreadable, N not used, S object stream, X cross-reference, "stm" says it is
// held in an object stream; D is an entry for an object defined nowhere.
func marks(reports []ObjectSource) []string {
	var out []string
	for _, r := range reports {
		m := fmt.Sprintf("%d ", r.Ref.Num)
		for _, c := range []struct {
			err  error
			mark string
		}{{ErrNotUsed, "N"}, {ErrUnreadable, "U"}, {ErrObjectStream, "S"}, {ErrCrossReference, "X"}, {ErrNoDefinition, "D"}} {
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
			want := []string{"8 U"}
			// A header the rebuild cannot number is one it dropped.
			if text == "8 -1 obj (SECRET) endobj" {
				want = []string{"0 X", "8 U"}
			}
			wantMarks(t, reports, want...)
			if last := len(reports) - 1; last == len(want)-1 && !bytes.Contains(reports[last].Bytes, []byte("SECRET")) {
				t.Errorf("bytes %q", reports[last].Bytes)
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
	// Neither is surely undefined: 7 has no place in the file, and the place of
	// 8 holds bytes.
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
	wantMarks(t, reports, "3 N", "3 N")
	if clean[3] != "3 0 obj\n(first)\nendobj" {
		t.Errorf("object 3: %q", clean[3])
	}
	if len(reports) == 2 && !bytes.HasPrefix(reports[0].Bytes, []byte("3 0 obj (SECRET)")) {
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
	wantMarks(t, reports, "8 D")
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
	wantMarks(t, reports, "7 D", "8 D")
}

// A link to another section that is not followed is reported, whatever stopped
// it, unless the section it names was read all the same.
func TestObjectSourcesReportsEveryLinkNotFollowed(t *testing.T) {
	plain := func(trailer string) []byte {
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
		return b.table("/Root 1 0 R " + trailer)
	}
	// A hybrid file whose /XRefStm stream has a link of its own.
	inner := func(link string) []byte {
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
		at := b.buf.Len()
		b.streamObj(3, "/Type /XRef /Size 4 /W [1 4 2] /Index [0 1] "+link, []byte{0, 0, 0, 0, 0, 0, 0})
		return b.table(fmt.Sprintf("/Root 1 0 R /XRefStm %d", at))
	}
	self := plain("/Prev 000000")
	self = replaceAll(self, "/Prev 000000", fmt.Sprintf("/Prev %06d", bytes.Index(self, []byte("xref"))))
	visited := plain("/XRefStm 000000")
	visited = replaceAll(visited, "/XRefStm 000000", fmt.Sprintf("/XRefStm %06d", bytes.Index(visited, []byte("xref"))))
	// The older section is named by the table and, again, by its /XRefStm.
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	older := b.buf.Len()
	fmt.Fprintf(&b.buf, "xref\n1 2\n%010d 00000 n \n%010d 00000 n \ntrailer\n<< /Root 1 0 R >>\n", b.offsets[1], b.offsets[2])
	at := b.buf.Len()
	b.streamObj(3, fmt.Sprintf("/Type /XRef /Size 4 /W [1 4 2] /Index [0 1] /Prev %d", older), []byte{0, 0, 0, 0, 0, 0, 0})
	both := b.table(fmt.Sprintf("/Root 1 0 R /XRefStm %d /Prev %d", at, older))
	for name, c := range map[string]struct {
		file []byte
		want []string
	}{
		"an older section at zero":                           {plain("/Prev 0"), []string{"0 X"}},
		"an older section below zero":                        {plain("/Prev -5"), []string{"0 X"}},
		"a hybrid section at zero":                           {plain("/XRefStm 0"), []string{"0 X"}},
		"a hybrid section below zero":                        {plain("/XRefStm -5"), []string{"0 X"}},
		"an older section outside the file":                  {plain("/Prev 99999999"), []string{"0 X"}},
		"an older section at nothing":                        {plain("/Prev 3"), []string{"0 X"}},
		"a section that names itself":                        {self, []string{"0 X"}},
		"a hybrid section already visited":                   {visited, []string{"0 X"}},
		"inside a hybrid section, an older one that is read": {both, nil},
		"inside a hybrid section, to nothing":                {inner("/Prev 0"), []string{"0 X"}},
		"inside a hybrid section, elsewhere":                 {inner("/XRefStm 9"), []string{"0 X"}},
		"inside a hybrid section, not a number":              {inner("/Prev /No"), []string{"0 X"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, reports := split(t, opened(t, c.file))
			wantMarks(t, reports, c.want...)
		})
	}
}

// An older section that put the number in the same stream does not silence the
// entry the section being read passes over.
func TestObjectSourcesReportsWhatAHybridSectionHidesAfterAnUpdate(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.streamObj(3, "/Type /ObjStm /N 1 /First 4", []byte("5 0 (SECRET) "))
	row := []byte{2, 0, 0, 0, 3, 0, 0}
	older := b.buf.Len()
	b.streamObj(7, "/Type /XRef /Size 8 /W [1 4 2] /Index [5 1]", row)
	at := b.buf.Len()
	b.streamObj(4, "/Type /XRef /Size 8 /W [1 4 2] /Index [5 1]", row)
	d := opened(t, b.table(fmt.Sprintf("/Root 1 0 R /XRefStm %d /Prev %d", at, older)))
	_, reports := split(t, d)
	if d.Repaired() {
		t.Fatal("rebuilt")
	}
	wantMarks(t, reports, "5 N stm")
}

// One section that gives a number as in use and then as free.
func TestObjectSourcesReportsAFreeEntryAfterOneInUse(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(3, "(SECRET)")
	d := opened(t, replaceAll(b.table("/Root 1 0 R"), "trailer", "3 1\n0000000000 00000 f \ntrailer"))
	_, reports := split(t, d)
	wantMarks(t, reports, "3 N")
}

// An object stream may give its /Type by reference.
func TestObjectSourcesReadsAnObjectStreamWhoseTypeIsAReference(t *testing.T) {
	file := func(typ, rest string) []byte {
		const data = "5 0 (SECRET) "
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
		b.streamObj(3, typ+" /N 1 /First 4", []byte(data))
		b.obj(7, rest)
		return b.table("/Root 1 0 R")
	}
	for _, c := range []struct {
		name, typ, seven string
		rebuilt          bool
		read             string
		want             []string
	}{
		{"in a table file", "/Type 7 0 R", "/ObjStm", false, "", []string{"5 N stm"}},
		{"in a rebuilt file", "/Type 7 0 R", "/ObjStm", true, "(SECRET) ", nil},
		{"a type that cannot be found", "/Type 99 0 R", "null", false, "", []string{"3 S"}},
		{"a type that is not a name", "/Type (ObjStm)", "null", true, "", []string{"3 S"}},
		{"no type", "", "null", true, "", []string{"3 S"}},
		{"another type", "/Type 7 0 R", "/Other", true, "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := file(c.typ, c.seven)
			if c.rebuilt {
				f = withoutStartxref(f)
			}
			d := opened(t, f)
			clean, reports := split(t, d)
			if d.Repaired() != c.rebuilt {
				t.Fatalf("rebuilt: %v", d.Repaired())
			}
			if clean[5] != c.read {
				t.Errorf("object 5: %q, want %q", clean[5], c.read)
			}
			wantMarks(t, reports, c.want...)
		})
	}
}

// The file is searched as it reads, deciphered: a number that an encrypted
// object stream lists is defined, and one that nothing lists is not.
func TestObjectSourcesSearchesAnEncryptedFileForDefinitions(t *testing.T) {
	d, err := OpenWithPassword(protectedFile(t, true, Encryption{UserPassword: "hunter2"}), "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	packed := 0
	for num, e := range d.xref {
		if e.kind == 'o' && (packed == 0 || num < packed) {
			packed = num
		}
	}
	if packed == 0 {
		t.Fatal("nothing is in an object stream")
	}
	d.xref[packed], d.xref[999] = xrefEntry{kind: 'n'}, xrefEntry{kind: 'n'}
	delete(d.cache, packed)
	d.repaired = true // or the wrong offset would rebuild the table
	_, reports := split(t, d)
	got := map[int][]string{}
	for i, m := range marks(reports) {
		if n := reports[i].Ref.Num; (n == packed || n == 999) && !errors.Is(reports[i].Err, ErrNotUsed) {
			got[n] = append(got[n], m)
		}
	}
	for n, want := range map[int]string{packed: fmt.Sprint(packed, " U"), 999: "999 D"} {
		if !slices.Equal(got[n], []string{want}) {
			t.Errorf("object %d: reports %q, want %q", n, got[n], want)
		}
	}
}

// An entry that leads nowhere is told apart only where the file defines no such
// object. Each file here has an entry for 8 at offset 0, and then some text.
func TestObjectSourcesTellsWhatIsDefinedNowhere(t *testing.T) {
	stm := func(num int, dict, data string) string {
		return fmt.Sprintf("%d 0 obj\n<< %s /Length %d >>\nstream\n%s\nendstream\nendobj", num, dict, len(data), data)
	}
	const objStm, pair = "/Type /ObjStm /N 1 /First 4", "8 0 (SECRET)"
	for _, c := range []struct {
		name, text, want string
	}{
		{"nothing", "", "8 D"},
		{"a header inside a string", "3 0 obj (8 0 obj) endobj", "8 U"},
		{"a header with a comment in it", "8 %c\n0 obj (SECRET) endobj", "8 U"},
		{"a header behind a comment ending in a number", "8 %5\n0 obj (SECRET) endobj", "8 U"},
		{"a header with no generation", "8 -1 obj (SECRET) endobj", "8 U"},
		{"obj as a word inside an object", "3 0 obj (an obj here) endobj", "8 U"},
		{"an object stream nothing names", stm(3, objStm, pair), "8 U"},
		{"an object stream that was replaced", stm(3, objStm, pair) + "\n3 0 obj (new) endobj", "8 U"},
		{"an object stream that lists another", stm(3, objStm, "7 0 (SECRET)"), "8 D"},
		{"its type by reference", stm(3, "/Type 4 0 R /N 1 /First 4", pair) + "\n4 0 obj /ObjStm endobj", "8 U"},
		{"no type", stm(3, "/N 1 /First 4", pair), "8 U"},
		{"its offset by reference", stm(3, "/Type /ObjStm /N 1 /First 4 0 R", pair) + "\n4 0 obj 4 endobj", "8 U"},
		{"no offset", stm(3, "/Type /ObjStm /N 1", pair), "8 U"},
		// Its bytes are a picture, not the index they look like.
		{"an object stream kept as an image", stm(3, objStm+" /Filter /DCTDecode", "7 0 (SECRET)"), "8 U"},
		{"an offset outside it", stm(3, "/Type /ObjStm /N 1 /First 400", pair), "8 U"},
		{"an index that is not numbers", stm(3, objStm, "x y (SECRET)"), "8 U"},
		{"half a pair", stm(3, "/Type /ObjStm /N 1 /First 2", pair), "8 U"},
		{"an index that does not lex", stm(3, "/Type /ObjStm /N 1 /First 4", ")))) (SECRET)"), "8 U"},
		{"a filter nobody has", stm(3, objStm+" /Filter /Nope", pair), "8 U"},
		{"a stream of another type with an index", stm(3, "/Type /Other /N 1 /First 4", pair), "8 U"},
		{"a stream of another type with none", stm(3, "/Type /Other", pair), "8 D"},
		{"a stream of no type that is no object stream", stm(3, "", pair), "8 D"},
		{"a stream with no end", "3 0 obj\n<< /Length 4 >>\nstream\n8 0 (SECRET)", "8 U"},
		{"an object that cannot be read", "3 0 obj << /Z 5-3 >> endobj", "8 D"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
			b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
			b.obj(9, "(nine)")
			b.offsets[8] = 0
			b.buf.WriteString(c.text + "\n")
			d := opened(t, b.table("/Root 1 0 R"))
			// The entry is put in after the reading, so that a rebuild does not
			// take what the text defines.
			d.xref[8] = xrefEntry{kind: 'n'}
			delete(d.cache, 8)
			d.repaired = true
			_, reports := split(t, d)
			var got []string
			for i, m := range marks(reports) {
				if reports[i].Ref.Num == 8 && !errors.Is(reports[i].Err, ErrNotUsed) {
					got = append(got, m)
				}
			}
			if !slices.Equal(got, []string{c.want}) {
				t.Errorf("reports %q, want %q", got, c.want)
			}
		})
	}
}

func TestObjectSourcesReportsAHeaderTheRebuildCannotNumber(t *testing.T) {
	head := "%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"
	for _, c := range []struct {
		name, text string
		want       []string
	}{
		{"nothing", "", nil},
		{"a comment before the keyword", "5 0 %c\nobj (SECRET) endobj\n", []string{"0 X"}},
		{"a comment between the numbers", "5 %c\n0 obj (SECRET) endobj\n", []string{"0 X"}},
		{"a number too long to read", "00000000005 0 obj (SECRET) endobj\n", []string{"0 X"}},
		{"a number taken from a comment", "7 %x 3\n0 obj (SECRET) endobj\n", []string{"0 X"}},
		{"inside an object", "5 0 obj (a obj %c obj) endobj\n", nil},
		{"part of a name", "/Nobj\n", nil},
		{"part of a word", "objects\n", nil},
		{"at the start of a line", "%c\n5 0 obj (SECRET) endobj\n", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, reports := split(t, opened(t, []byte(head+c.text)))
			wantMarks(t, reports, c.want...)
		})
	}
}

// A /W of more than three widths: only three are read, so a fourth that is not
// zero puts the rows somewhere else than the writer did.
func TestObjectSourcesReportsWidthsItDoesNotRead(t *testing.T) {
	for _, c := range []struct {
		name, widths string
		want         []string
	}{
		{"three", "1 4 2", nil},
		{"a fourth of nothing", "1 4 2 0", nil},
		{"a fourth", "1 4 2 1", []string{"0 X"}},
		{"a fourth that is no number", "1 4 2 /x", []string{"0 X"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
			b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
			at := b.buf.Len()
			var rows []byte
			for _, off := range []int{0, b.offsets[1], b.offsets[2], at} {
				kind := byte(1)
				if off == 0 {
					kind = 0
				}
				rows = append(rows, kind, 0, 0, byte(off>>8), byte(off), 0, 0)
			}
			b.streamObj(3, "/Type /XRef /Size 4 /Root 1 0 R /W ["+c.widths+"]", rows)
			fmt.Fprintf(&b.buf, "startxref\n%d\n%%%%EOF\n", at)
			d := opened(t, b.buf.Bytes())
			_, reports := split(t, d)
			wantMarks(t, reports, c.want...)
		})
	}
}

// A /Type written as a name is the caller's to read: only what a reference
// names is said here.
func TestTypeByReferenceLeavesAWrittenNameToItsCaller(t *testing.T) {
	d := &Document{}
	src, is := d.typeByReference(7, &Stream{Dict: Dict{"Type": Name("ObjStm")}})
	if is || src.Err != nil {
		t.Fatalf("is = %v, err = %v; want neither", is, src.Err)
	}
}
