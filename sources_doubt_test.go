package reader

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// verdictOn8 is what is reported for object 8, whose entry is at the offset
// place gives for the size of a file that holds text after a few objects.
func verdictOn8(t *testing.T, text string, place func(size int64) int64) []string {
	t.Helper()
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(7, "/Foo")
	b.obj(9, "(nine)")
	b.offsets[8] = 0
	b.buf.WriteString(text + "\n")
	d := opened(t, b.table("/Root 1 0 R"))
	// The entry is put in after the reading, so that a rebuild does not take
	// what the text defines.
	d.xref[8] = xrefEntry{kind: 'n', offset: place(int64(len(d.buf)))}
	delete(d.cache, 8)
	d.repaired = true
	_, reports := split(t, d)
	var got []string
	for i, m := range marks(reports) {
		if reports[i].Ref.Num == 8 && !errors.Is(reports[i].Err, ErrNotUsed) {
			got = append(got, m)
		}
	}
	return got
}

func plainStream(num int, dict, data string) string {
	return fmt.Sprintf("%d 0 obj\n<< %s /Length %d >>\nstream\n%s\nendstream\nendobj", num, dict, len(data), data)
}

// Only an entry that points at no byte of the file, for a number nothing in it
// could define, is [ErrNoDefinition].
func TestObjectSourcesDoubtsWhatItCannotProveUndefined(t *testing.T) {
	const pair = "8 0 (SECRET)"
	stm := func(dict string) string { return plainStream(3, dict, pair) }
	// Object 4 is inside the data of object 3, whose /Length is right about
	// where an endstream follows.
	inner := plainStream(4, "/Type /ObjStm /N 1 /First 4", pair)
	for _, c := range []struct {
		name, text, want string
	}{
		{"nothing", "", "8 D"},
		{"an object stream of another type", stm("/Type /Foo /N 1 /First 4"), "8 U"},
		{"a misspelt type", stm("/Type /Objstm /N 1 /First 4"), "8 U"},
		{"a type that refers to another name", stm("/Type 7 0 R /N 1 /First 4"), "8 U"},
		{"another type and no /First", stm("/Type /Foo /N 1"), "8 U"},
		{"another type and no /N", stm("/Type /Foo /First 4"), "8 U"},
		{"no type and no /N", stm("/First 4"), "8 U"},
		{"an index shorter than /N", plainStream(3, "/Type /ObjStm /N 2 /First 4", "7 0 (SECRET)"), "8 U"},
		{"no /N", plainStream(3, "/Type /ObjStm /First 4", "7 0 (SECRET)"), "8 U"},
		{"an index with a comment in it", plainStream(3, "/Type /ObjStm /N 1 /First 7", "7 0 %x\n(SECRET)"), "8 U"},
		{"an index number no object has", plainStream(3, "/Type /ObjStm /N 1 /First 13", "4294967304 0 (SECRET)"), "8 U"},
		{"an index number that is no integer", plainStream(3, "/Type /ObjStm /N 1 /First 23", "99999999999999999999 0 (SECRET)"), "8 U"},
		{"an index number that does not lex", plainStream(3, "/Type /ObjStm /N 1 /First 403", strings.Repeat("9", 400)+" 0 (SECRET)"), "8 U"},
		{"a number that does not lex after the last pair", plainStream(3, "/Type /ObjStm /N 1 /First 405", "7 0 "+strings.Repeat("9", 400)+" (SECRET)"), "8 U"},
		{"no /First and an /N of nought", stm("/Type /Foo /N 0"), "8 U"},
		{"no /N and an empty index", stm("/Type /Foo /First 0"), "8 U"},
		{"an escape that spells another letter", "3 0 obj /#41bj endobj", "8 D"},
		{"an escaped letter of another word", "3 0 obj /#6Fne endobj", "8 D"},
		{"a header behind a comment sign", "% 3 0 obj (x) endobj", "8 U"},
		{"an object stream inside another object", fmt.Sprintf("3 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj", len(inner), inner), "8 U"},
		{"a number stuck to another", "8-7 0 obj (SECRET) endobj", "8 U"},
		{"a number after a name's slash", "/7 0 obj (SECRET) endobj", "8 U"},
		{"a number past any object's", "4294967304 0 obj (SECRET) endobj", "8 U"},
		{"obj spelt with an escape", "8 0 ob#6a (SECRET) endobj", "8 U"},
		{"obj spelt with escapes only", "8 0 #6F#62#6a (SECRET) endobj", "8 U"},
		{"a letter after obj", "8 0 objx (SECRET) endobj", "8 U"},
		// Whatever number stands before it: no reader is known to skip the letter.
		{"a letter after the obj of another number", "3 0 objx (SECRET) endobj", "8 U"},
		{"a generation stuck to a sign, in stream data", plainStream(3, "", "8 0-0 obj"), "8 U"},
		{"obj as a word inside an object", "3 0 obj (an obj here) endobj", "8 U"},
		{"a header inside an object, naming another", "3 0 obj (a 7 0 obj) endobj", "8 D"},
		{"a wrong /Length", "3 0 obj\n<< /Length 999 >>\nstream\nabc\nendstream\nendobj", "8 U"},
		{"no /Length", "3 0 obj\n<< >>\nstream\nabc\nendstream\nendobj", "8 U"},
		{"# that spells nothing", "3 0 obj /a#20b#6 endobj", "8 D"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := verdictOn8(t, c.text, func(int64) int64 { return 0 }); !slices.Equal(got, []string{c.want}) {
				t.Errorf("reports %q, want %q", got, c.want)
			}
		})
	}
}

// A header that starts the bytes has nothing before it to be stuck to.
func TestPlainHeaderAtTheStart(t *testing.T) {
	if !plainHeader([]byte("1 0 obj"), objectHeader{num: 1}) {
		t.Error("not plain")
	}
}

func TestObjectSourcesNeverCallsUndefinedAnEntryPointingAtBytes(t *testing.T) {
	for _, c := range []struct {
		name  string
		place func(size int64) int64
		want  string
	}{
		{"offset 0", func(int64) int64 { return 0 }, "8 D"},
		{"the first byte after", func(int64) int64 { return 1 }, "8 U"},
		{"a byte inside an object", func(int64) int64 { return 12 }, "8 U"},
		{"the last byte", func(n int64) int64 { return n - 1 }, "8 U"},
		{"the end of the file", func(n int64) int64 { return n }, "8 D"},
		{"past the end", func(n int64) int64 { return n + 100 }, "8 D"},
		{"before the start", func(int64) int64 { return -1 }, "8 U"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := verdictOn8(t, "", c.place); !slices.Equal(got, []string{c.want}) {
				t.Errorf("reports %q, want %q", got, c.want)
			}
		})
	}
}

// updatedFile has a catalogue, a page tree and then updates cross-reference
// streams, each listing the same count objects as held in one object stream.
func updatedFile(t *testing.T, count, updates int) []byte {
	t.Helper()
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n")
	var at [3]int
	for i, body := range []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [] /Count 0 >>"} {
		at[i+1] = f.Len()
		fmt.Fprintf(&f, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	row := func(rows []byte, kind byte, f2 uint32, f3 byte) []byte {
		rows = append(rows, kind)
		rows = binary.BigEndian.AppendUint32(rows, f2)
		return append(rows, f3)
	}
	prev := 0
	for u := range updates {
		var rows []byte
		rows = row(rows, 1, uint32(at[1]), 0)
		rows = row(rows, 1, uint32(at[2]), 0)
		for i := range count {
			rows = row(rows, 2, 3, byte(i))
		}
		data := deflate(rows)
		link := ""
		if u > 0 {
			link = fmt.Sprintf("/Prev %d", prev)
		}
		prev = f.Len()
		fmt.Fprintf(&f, "%d 0 obj\n<< /Type /XRef /Root 1 0 R %s /Size %d /W [1 4 1] /Index [1 2 10 %d] /Filter /FlateDecode /Length %d >>\nstream\n",
			4, link, count+10, count, len(data))
		f.Write(data)
		f.WriteString("\nendstream\nendobj\n")
	}
	fmt.Fprintf(&f, "startxref\n%d\n%%%%EOF\n", prev)
	return f.Bytes()
}

// What a file's updates replaced is for [Document.ObjectSources]; Open pays
// nothing for it.
func TestAFileOfManyFullUpdatesOpens(t *testing.T) {
	d, err := Open(updatedFile(t, 10000, 40))
	if err != nil {
		t.Fatal(err)
	}
	if d.repaired {
		t.Fatal("the file was rebuilt")
	}
	if len(d.listed) != 0 || len(d.shadowed) != 0 {
		t.Errorf("Open kept %d and %d entries it has no use for", len(d.listed), len(d.shadowed))
	}
}

func TestObjectSourcesHasAnErrorForMoreReplacedEntriesThanItCanKeep(t *testing.T) {
	d, err := Open(updatedFile(t, 10000, 40))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ObjectSources(); !errors.Is(err, ErrOverBudget) {
		t.Errorf("error %v, want the budget's", err)
	}
}
