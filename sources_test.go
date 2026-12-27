package reader

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// sourcesOf maps object number to the bytes [Document.ObjectSources] gives for
// the definition the document reads, leaving the reports to [split]'s callers.
func sourcesOf(t testing.TB, d *Document) map[int]string {
	t.Helper()
	clean, _ := split(t, d)
	return clean
}

func opened(t testing.TB, b []byte) *Document {
	t.Helper()
	d, err := Open(b)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func wantSources(t testing.TB, got, want map[int]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%d objects, want %d: %v", len(got), len(want), got)
	}
	for num, w := range want {
		if got[num] != w {
			t.Errorf("object %d: %q, want %q", num, got[num], w)
		}
	}
}

func TestObjectSourcesOfAPlainFile(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(3, "0.10000000000000000000000001")
	b.streamObj(4, "", []byte("BT endobj ET"))
	b.obj(5, "null")
	b.offsets[6] = b.buf.Len()
	b.buf.WriteString("6 7 obj\nendobj\n")
	d := opened(t, b.table("/Root 1 0 R"))
	wantSources(t, sourcesOf(t, d), map[int]string{
		1: "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		2: "2 0 obj\n<< /Type /Pages /Kids [] /Count 0 >>\nendobj",
		3: "3 0 obj\n0.10000000000000000000000001\nendobj",
		4: "4 0 obj\n<<  /Length 12 >>\nstream",
		5: "5 0 obj\nnull\nendobj",
		6: "6 7 obj\nendobj",
	})
	srcs, err := d.ObjectSources()
	if err != nil {
		t.Fatal(err)
	}
	if got := srcs[5]; got.Ref != (Ref{Num: 6, Gen: 7}) || got.InObjectStream {
		t.Errorf("object 6 is %+v", got.Ref)
	}
}

func TestObjectSourcesEndOfADamagedObject(t *testing.T) {
	cases := []struct{ name, text, want string }{
		{"no endobj, another object follows", "3 0 obj 12 4 0 obj null endobj", "3 0 obj 12 4 0 "},
		{"no endobj before the end of the file", "3 0 obj 12", "3 0 obj 12"},
		{"words before endobj", "3 0 obj 12 junk (x) endobj 5", "3 0 obj 12 junk (x) endobj"},
	}
	head := "%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"
	for _, c := range cases {
		d := opened(t, []byte(head+c.text))
		if got := sourcesOf(t, d)[3]; got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// Nothing ends an object the text stops being readable after: it is
	// reported, with everything from its header on.
	d := opened(t, []byte(head+"3 0 obj 12 ) endobj"))
	clean, reports := split(t, d)
	wantMarks(t, reports, "3 U")
	if _, ok := clean[3]; ok || len(reports) != 1 || string(reports[0].Bytes) != "3 0 obj 12 ) endobj" {
		t.Errorf("object 3 read as %q, reported %v", clean[3], reports)
	}
}

func TestObjectSourcesAfterAnUpdate(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(3, "(old)")
	first := b.table("/Root 1 0 R")
	prev := bytes.LastIndex(first, []byte("\nxref\n")) + 1
	var f bytes.Buffer
	f.Write(first)
	off := f.Len()
	f.WriteString("3 0 obj (new) endobj\n")
	at := f.Len()
	fmt.Fprintf(&f, "xref\n3 1\n%010d 00000 n \ntrailer\n<< /Size 4 /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", off, prev, at)
	d := opened(t, f.Bytes())
	if d.Repaired() {
		t.Fatal("the file was rebuilt")
	}
	if got := sourcesOf(t, d)[3]; got != "3 0 obj (new) endobj" {
		t.Errorf("object 3: %q", got)
	}
}

// A wrong offset met only while every object is being read rebuilds the file,
// and the bytes come from the rebuilt tables.
func TestObjectSourcesRebuildsAsTheDocumentDoes(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	b.obj(3, "(three)")
	b.obj(4, "(9 0 obj (inside a string) endobj)")
	b.offsets[3] = b.offsets[2]
	d := opened(t, b.table("/Root 1 0 R"))
	if d.Repaired() {
		t.Fatal("already rebuilt")
	}
	got := sourcesOf(t, d)
	if !d.Repaired() {
		t.Fatal("not rebuilt")
	}
	wantSources(t, got, map[int]string{
		1: "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		2: "2 0 obj\n<< /Type /Pages /Kids [] /Count 0 >>\nendobj",
		3: "3 0 obj\n(three)\nendobj",
		4: "4 0 obj\n(9 0 obj (inside a string) endobj)\nendobj",
	})
}

// Entries the document reads nothing from have no bytes.
func TestObjectSourcesLeavesOutWhatIsNotRead(t *testing.T) {
	d := opened(t, onePage())
	// An entry pointing outside the file is left out, not a crash.
	for _, off := range []int64{-1, int64(len(d.buf)), int64(len(d.buf)) + 1} {
		func() {
			defer func() {
				if recover() != nil {
					t.Errorf("offset %d: the lookup crashed", off)
				}
			}()
			if _, ok, err := d.fileSource(9, off); ok || err != nil {
				t.Errorf("offset %d: %v, %v", off, ok, err)
			}
		}()
	}
	if _, ok, err := d.fileSource(9, d.xref[1].offset); ok || err != nil {
		t.Errorf("another object's header: %v, %v", ok, err)
	}
	head := "%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"
	for _, text := range []string{
		"3 0 obj <</Length 4>> stream\nabcd", // a stream with no end
		"3 0 obj (never closed",
	} {
		r := opened(t, []byte(head+text))
		if got, ok := sourcesOf(t, r)[3]; ok {
			t.Errorf("%q: %q", text, got)
		}
	}
}

func TestObjectSourcesOfObjectStreams(t *testing.T) {
	d := opened(t, xrefStreamFile())
	got := sourcesOf(t, d)
	wantSources(t, map[int]string{1: got[1], 2: got[2], 3: got[3]}, map[int]string{
		1: "<< /Type /Catalog /Pages 2 0 R >> ",
		2: "<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 200 100] >> ",
		3: "<< /Type /Page /Parent 2 0 R >> ",
	})
	if len(got) != 5 {
		t.Errorf("%d objects: %v", len(got), got)
	}
	srcs, err := d.ObjectSources()
	if err != nil {
		t.Fatal(err)
	}
	if !srcs[0].InObjectStream || srcs[3].InObjectStream {
		t.Errorf("in an object stream: %v, %v", srcs[0].InObjectStream, srcs[3].InObjectStream)
	}
}

// A pair inside the span of an earlier one is not an object, and the later pair
// of a repeated number wins, exactly as [Document.Get] has it.
func TestObjectSourcesFollowsTheIndexAsGetDoes(t *testing.T) {
	// 10 at 0, 11 inside it, 12 twice.
	idx := "10 0 11 2 12 8 12 12 "
	d := opened(t, pbObjStmFile(t, 4, len(idx), []byte(idx+"[1 2 3] (a) (b) ")))
	got := sourcesOf(t, d)
	if got[10] != "[1 2 3] " || got[12] != "(b) " {
		t.Errorf("got %v", got)
	}
	if s, ok := got[11]; ok {
		t.Errorf("object 11 is inside object 10, yet has bytes %q", s)
	}
}

// A comment in an object stream's index does not move the objects: the offsets
// are the ones the document's own reading of the index gives.
func TestObjectSourcesWithACommentInTheIndex(t *testing.T) {
	idx := "7%x y\n1 8 70 "
	const long = "[0000000001.330000000000000000000000000000000000000 0 0 1 0 0]"
	// The array is at offset 1, object 8 at offset 70.
	body := "(" + long + strings.Repeat(" ", 69-len(long)) + "5"
	d := opened(t, pbObjStmFile(t, 2, len(idx), []byte(idx+body)))
	got := sourcesOf(t, d)
	if !strings.HasPrefix(got[7], long) || got[8] != "5" {
		t.Errorf("got %q and %q", got[7], got[8])
	}
	held, err := d.Get(Ref{Num: 7})
	if err != nil {
		t.Fatal(err)
	}
	read, _, err := ParseObject([]byte(got[7]))
	if err != nil || !reflect.DeepEqual(held, read) {
		t.Errorf("the document holds %v, the bytes read %v (%v)", held, read, err)
	}
}

// What holds no object, or is not a stream, gives its entries no bytes.
func TestObjectSourcesOfAnEmptyObjectStream(t *testing.T) {
	d := opened(t, xrefStreamFile())
	d.xref[9] = xrefEntry{kind: 'o', strmNum: 4} // the stream does not hold it
	d.xref[8] = xrefEntry{kind: 'o', strmNum: 1} // not a stream
	got := sourcesOf(t, d)
	if len(got) != 5 {
		t.Errorf("%d objects: %v", len(got), got)
	}
}

func TestObjectSourcesUndecodableObjectStream(t *testing.T) {
	for name, filter := range map[string]string{
		"not what its filter says": "/FlateDecode",
		"an image filter":          "/DCTDecode",
	} {
		d := opened(t, xrefStreamFile())
		o, err := d.Get(Ref{Num: 4})
		if err != nil {
			t.Fatal(err)
		}
		s, ok := ToStream(o)
		if !ok {
			t.Fatal("object 4 is not a stream")
		}
		// The objects were read while the stream was whole.
		for num := 1; num <= 3; num++ {
			if _, err := d.Get(Ref{Num: num}); err != nil {
				t.Fatal(err)
			}
		}
		s.Dict["Filter"] = Name(filter[1:])
		s.Raw = []byte("not compressed")
		srcs, err := d.ObjectSources()
		if err == nil || srcs != nil || !strings.Contains(err.Error(), "object stream 4 cannot be decoded") {
			t.Errorf("%s: %d sources, %v", name, len(srcs), err)
		}
	}
}

func TestObjectSourcesReportsARefusal(t *testing.T) {
	boom := errors.New("enough")

	t.Run("met earlier", func(t *testing.T) {
		d := opened(t, onePage())
		if err := d.readEveryObject(); err != nil {
			t.Fatal(err)
		}
		d.account().refused = boom
		if srcs, err := d.ObjectSources(); !errors.Is(err, boom) || srcs != nil {
			t.Errorf("%d sources, %v", len(srcs), err)
		}
	})
	t.Run("structure ceiling", func(t *testing.T) {
		d := opened(t, onePage())
		d.structural = d.deliveryCeiling() + 1
		if srcs, err := d.ObjectSources(); !errors.Is(err, ErrOverBudget) || srcs != nil {
			t.Errorf("%d sources, %v", len(srcs), err)
		}
		d.structural = d.deliveryCeiling()
		if _, err := d.ObjectSources(); err != nil {
			t.Errorf("at the ceiling: %v", err)
		}
	})
	// An object [Document.Get] fails on fails the call: it is not left out.
	t.Run("an object Get fails on", func(t *testing.T) {
		d := opened(t, onePage())
		for i := range maxLoadDepth {
			d.loading[1000+i] = true
		}
		if srcs, err := d.ObjectSources(); !errors.Is(err, ErrNestingTooDeep) || srcs != nil {
			t.Errorf("%d sources, %v", len(srcs), err)
		}
	})
	// Once refused, nothing more is read: the hook is not asked again for the
	// object stream that follows.
	t.Run("nothing is read after a refusal", func(t *testing.T) {
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
		b.obj(3, "["+strings.Repeat("1 ", 1<<16)+"]")
		b.streamObj(4, "/Type /ObjStm /N 1 /First 5", []byte("10 0 (a)"))
		d := opened(t, b.table("/Root 1 0 R"))
		d.xref[10] = xrefEntry{kind: 'o', strmNum: 4}
		if err := d.readEveryObject(); err != nil {
			t.Fatal(err)
		}
		asked := 0
		d.SetDecodeBudget(DecodeBudget{Charge: func(int64) error { asked++; return boom }})
		if _, err := d.ObjectSources(); !errors.Is(err, boom) || asked != 1 {
			t.Errorf("asked %d times: %v", asked, err)
		}
	})
	// The refusal is the call's answer even when an object stream that cannot be
	// decoded follows: that one is not reached.
	t.Run("a refusal ends the call", func(t *testing.T) {
		b := newBuilder()
		b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
		b.obj(3, "["+strings.Repeat("1 ", 1<<16)+"]")
		b.streamObj(4, "/Type /ObjStm /N 1 /First 5 /Filter /DCTDecode", []byte("10 0 (a)"))
		d := opened(t, b.table("/Root 1 0 R"))
		d.xref[10] = xrefEntry{kind: 'o', strmNum: 4}
		if err := d.readEveryObject(); err != nil {
			t.Fatal(err)
		}
		d.SetDecodeBudget(DecodeBudget{Charge: func(int64) error { return boom }})
		if srcs, err := d.ObjectSources(); !errors.Is(err, boom) || srcs != nil {
			t.Errorf("%d sources, %v", len(srcs), err)
		}
	})
	// An object stream that cannot be loaded is an error, not an empty one.
	t.Run("an object stream Get fails on", func(t *testing.T) {
		d := opened(t, xrefStreamFile())
		delete(d.cache, 4)
		delete(d.objStms, 4)
		for i := range maxLoadDepth {
			d.loading[1000+i] = true
		}
		if srcs, err := d.streamSources(4, []int{1}); !errors.Is(err, ErrNestingTooDeep) || srcs != nil {
			t.Errorf("%d sources, %v", len(srcs), err)
		}
	})
	// The second reading asks the Charge hook again; its refusal is the call's,
	// whether it comes while reading a large object, an object stream or at the
	// end.
	for name, file := range map[string]func() []byte{
		"large object": func() []byte {
			b := newBuilder()
			b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
			b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
			b.obj(3, "["+strings.Repeat("1 ", 1<<16)+"]")
			return b.table("/Root 1 0 R")
		},
		"large object stream": func() []byte {
			idx := "10 0 "
			return pbObjStmFile(t, 1, len(idx), []byte(idx+"["+strings.Repeat("1 ", 1<<14)+"]"))
		},
		"small file": onePage,
	} {
		t.Run(name, func(t *testing.T) {
			d := opened(t, file())
			if err := d.readEveryObject(); err != nil {
				t.Fatal(err)
			}
			d.SetDecodeBudget(DecodeBudget{Charge: func(int64) error { return boom }})
			// A refusal while a stream decodes is reported as the document
			// reports it, by the structure ceiling it cut the decode with.
			if srcs, err := d.ObjectSources(); !errors.Is(err, ErrOverBudget) || srcs != nil {
				t.Errorf("%d sources, %v", len(srcs), err)
			}
		})
	}
}

// nestedHeaders is n headers each opening a string that holds the next, so that
// every one of them reads to the end of the file.
func nestedHeaders(n int) (*builder, []int) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [] /Count 0 >>")
	var offs []int
	for i := range n {
		offs = append(offs, b.buf.Len())
		fmt.Fprintf(&b.buf, "%d 0 obj (", 10+i)
	}
	b.buf.WriteString(strings.Repeat(")", n) + " endobj\n")
	return b, offs
}

// Entries that overlap are refused when reading them all would cost more than
// the account allows.
func TestObjectSourcesRefusesOverlappingEntries(t *testing.T) {
	b, offs := nestedHeaders(4000)
	for i, off := range offs {
		b.offsets[10+i] = off
	}
	d := opened(t, b.table("/Root 1 0 R"))
	srcs, err := d.ObjectSources()
	if !errors.Is(err, ErrOverBudget) || srcs != nil {
		t.Errorf("%d sources, %v", len(srcs), err)
	}
}

// The same headers in a rebuilt file are one object's text, read once.
func TestObjectSourcesOfHeadersInsideAnObject(t *testing.T) {
	b, _ := nestedHeaders(4000)
	d := opened(t, b.bytesOf())
	got := sourcesOf(t, d)
	if len(got) != 3 || !strings.HasPrefix(got[10], "10 0 obj (11 0 obj (") {
		t.Errorf("%d objects", len(got))
	}
}

// The call leaves the document's own account, count and object streams alone.
func TestObjectSourcesLeavesTheDocumentAsItWas(t *testing.T) {
	d := opened(t, xrefStreamFile())
	if err := d.readEveryObject(); err != nil {
		t.Fatal(err)
	}
	acct, structural := d.account(), d.structural
	left, memos := *acct, len(d.objStms)
	for range 3 {
		if _, err := d.ObjectSources(); err != nil {
			t.Fatal(err)
		}
	}
	if d.acct != acct || !reflect.DeepEqual(*d.acct, left) || d.structural != structural || len(d.objStms) != memos || d.rec != nil {
		t.Errorf("account %+v then %+v, structure %d then %d", left, *d.acct, structural, d.structural)
	}
}

func TestObjectSourcesOfAnEncryptedFile(t *testing.T) {
	for _, packed := range []bool{false, true} {
		file := protectedFile(t, packed, Encryption{UserPassword: "hunter2"})
		d, err := OpenWithPassword(file, "hunter2")
		if err != nil {
			t.Fatal(err)
		}
		var all strings.Builder
		for _, s := range sourcesOf(t, d) {
			all.WriteString(s)
		}
		// The title is the /Info string: plain only inside an object stream,
		// which is decrypted as a whole.
		plain := strings.Contains(all.String(), "a secret title") ||
			strings.Contains(all.String(), "61207365637265742074697408C65")
		if plain != packed {
			t.Errorf("packed %v: the title is readable: %v, in %q", packed, plain, all.String())
		}
		if len(all.String()) == 0 {
			t.Errorf("packed %v: nothing", packed)
		}
	}
}

func FuzzObjectSources(f *testing.F) {
	f.Add(onePage())
	f.Add(xrefStreamFile())
	f.Add(withoutStartxref(xrefStreamFile()))
	nested, _ := nestedHeaders(3)
	f.Add(nested.bytesOf())
	f.Add(hybridFile(f, 3, "(SECRET)"))
	f.Add(tableFile("8 0 obj\n[5-3 (SECRET)]\nendobj"))
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := OpenWithOptions(b, WithDecodeBudget(DecodeBudget{Limit: 1 << 20}))
		if err != nil {
			return
		}
		srcs, err := d.ObjectSources()
		if err != nil {
			return
		}
		for i, s := range srcs {
			if i > 0 && s.Ref.Num < srcs[i-1].Ref.Num {
				t.Fatalf("object %d after object %d", s.Ref.Num, srcs[i-1].Ref.Num)
			}
			if s.Err != nil {
				if !errors.Is(s.Err, ErrUnreadable) && !errors.Is(s.Err, ErrNotUsed) && !errors.Is(s.Err, ErrObjectStream) && !errors.Is(s.Err, ErrCrossReference) && !errors.Is(s.Err, ErrNoDefinition) {
					t.Fatalf("object %d: no reason: %v", s.Ref.Num, s.Err)
				}
				continue
			}
			if i > 0 && s.Ref.Num == srcs[i-1].Ref.Num {
				t.Fatalf("object %d: the definition read is not first, or is read twice", s.Ref.Num)
			}
			e := d.xref[s.Ref.Num]
			if s.InObjectStream != (e.kind == 'o') {
				t.Fatalf("object %d: in a stream %v, entry %c", s.Ref.Num, s.InObjectStream, e.kind)
			}
			if !s.InObjectStream && !bytes.HasPrefix(b[e.offset:], s.Bytes) {
				t.Fatalf("object %d: bytes are not at its offset", s.Ref.Num)
			}
		}
	})
}
