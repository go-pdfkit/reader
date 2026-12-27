package reader

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"runtime/metrics"
	"slices"
	"strings"
	"testing"
	"time"
)

// THE ORACLE. Rounds 2 to 10 each found a path that allocated or scanned more
// than the account said, because each fix bounded the site its reviewer had
// named. This test does not name a site. It opens a file under a fresh
// Document with a hook that counts every byte charged, drives every public
// entry point over it, and asserts that what the process ALLOCATED stays within
// a stated multiple of what was CHARGED, and that the wall time does too:
//
//	allocated <= oracleK * charged + oracleC
//	wall      <= oracleNsPerByte * charged + oracleWall
//
// A path that retains, rebuilds or rescans without charging makes the left
// side grow with the file while the right side does not, and the oracle goes
// red whatever the path is. The charges counted are the Document's hook calls
// (decoded bytes, lexed bytes, parsed nodes); the entry points that take no
// Document are given their own account, publicParseLimit(file), as the charge.
const (
	// oracleK: the worst ratio measured over the round 8-10 repros is 4.6 (the
	// nested-string file, whose account is the 8 MiB ceiling times 16); 16 leaves
	// room for garbage a GC has not collected,
	// slices that grew by doubling and the error values.
	//
	// Round 11: measured over every repro, with the whole API driven, the worst
	// is 5.9x (the failing-string files); 8 keeps 35 % over it.
	oracleK = 8
	// oracleC: the fixed cost of a Document (maps, decryptor tables, the
	// runtime's own bookkeeping seen through the allocation counter).
	oracleC = 16 << 20
	// oracleNsPerByte: the lexer runs at about 5 ns per byte, a decode at about
	// 2 ns; 200 leaves a factor of 40 for a loaded machine.
	oracleNsPerByte = 200
	// oracleWall: the fixed time allowance.
	oracleWall = 2 * time.Second
	// oracleNsPerFileByte and oracleFileWall: time against the file's size.
	// The worst measured is 4.6 us per file byte (nested open 16000: 0.84 s for
	// 181 KB); 20 us is 4x that, and the floor covers a tiny file that charges
	// a fixed few MiB.
	oracleNsPerFileByte = 20_000
	oracleFileWall      = 500 * time.Millisecond
	// oracleLimit is the decode ceiling the oracle opens files under, small
	// enough that a refusal is reached in a test's time.
	oracleLimit = 8 << 20
)

func heapAllocs() uint64 {
	s := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// oracleExercise runs every public entry point over file and returns the bytes
// charged to the hooks and accounts that guard them.
func oracleExercise(file []byte) (charged int64) {
	hook := func(n int64) error { charged += n; return nil }
	touch("OpenWithOptions")
	touch("WithDecodeBudget")
	touch("WithPassword")
	b := DecodeBudget{Limit: oracleLimit, Charge: hook}
	if d, err := OpenWithOptions(file, WithPassword(""), WithDecodeBudget(b)); err == nil {
		touch("Document.SetDecodeBudget")
		d.SetDecodeBudget(b)
		oracleDocument(d)
	}
	// The entry points that take no Document draw on their own account. Each
	// is run on an account of its own that the oracle holds, and what it
	// actually spent is what is added (not the ceiling it could have spent).
	own := publicParseLimit(file)
	touch("ParseObject")
	m1 := newParseMeter(own, nil) //budgetgate:ok the oracle's own meter, to read what a public parse spends
	_, _, _ = parseObjectWith(file, m1)
	touch("ParseIndirectObject")
	m2 := newParseMeter(own, nil) //budgetgate:ok as above
	_, _, _, _ = parseIndirectWith(file, nil, m2)
	_, _, _ = ParseObject(file)
	_, _, _, _ = ParseIndirectObject(file, nil)
	// Operations is bounded by maxOperationCost per operation and by the
	// list's own account; it is charged its ceiling, own.
	touch("Operations")
	_, _ = Operations(file)
	oracleFree(file)
	return charged + (own - m1.left) + (own - m2.left) + own
}

// oracleSeed is a small valid file every entry point can be driven over to see
// that it is reached (the coverage test).
const oracleSeed = "%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R/X[true null 1.5(s)]>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n" +
	"3 0 obj<</Type/Page/Parent 2 0 R/Contents 4 0 R>>endobj\n4 0 obj<</Length 8>>stream\n0 0 m 1 1 l\nendstream endobj\ntrailer<</Root 1 0 R>>\n"

// oracleDocument drives every Document method over d.
func oracleDocument(d *Document) {
	nums := make([]int, 0, len(d.xref))
	for n := range d.xref {
		nums = append(nums, n)
	}
	slices.Sort(nums)
	touch("Document.Get")
	touch("Document.Resolve")
	touch("Document.DecodeStreamRecovering")
	touch("ToStream")
	for _, n := range nums {
		o, _ := d.Get(Ref{Num: n})
		o, _ = d.Resolve(o)
		if s, ok := ToStream(o); ok {
			d.DecodeStreamRecovering(s)
			touch("Document.DecodeStream")
			_, _, _ = d.DecodeStream(s)
		}
		if o != nil {
			touch("FormatObject")
			_ = FormatObject(o)
			touch("TextString")
			_, _ = TextString(o)
			touch("NewWriter")
			touch("Writer.Copy")
			w := NewWriter("1.7")
			_ = w.Copy(d, o)
		}
	}
	touch("Document.Catalog")
	_, _ = d.Catalog()
	touch("Document.PageCount")
	for i := 0; i < d.PageCount() && i < 16; i++ {
		touch("Document.Page")
		_, _ = d.Page(i)
		touch("Document.PageOperations")
		_, _ = d.PageOperations(i)
		touch("Document.PageRef")
		_, _ = d.PageRef(i)
		touch("Document.PageContent")
		_, _ = d.PageContent(i)
		touch("Document.PageContentDecoded")
		_, _ = d.PageContentDecoded(i)
	}
	touch("Document.Repaired")
	_ = d.Repaired()
	touch("Document.Version")
	_ = d.Version()
	touch("Document.Size")
	_ = d.Size()
	touch("Document.ObjectSources")
	_, _ = d.ObjectSources()
	touch("Document.Signatures")
	_, _ = d.Signatures()
	touch("Document.Partition")
	_, _ = d.Partition()
	touch("Document.Linearize")
	_, _ = d.Linearize()
	touch("Document.Protection")
	if p, ok := d.Protection(); ok {
		_ = p
	}
	touch("Document.Encrypted")
	_ = d.Encrypted()
	touch("Document.Trailer")
	tr := d.Trailer()
	touch("Document.GetDict")
	_, _ = d.GetDict(tr, "Root")
	touch("Document.Resolver")
	res := d.Resolver()
	touch("Document.DecodeBudget")
	_ = d.DecodeBudget()
	touch("Document.PageContentDecodedLimit")
	_, _ = d.PageContentDecodedLimit(0, oracleLimit)
	touch("Document.SignedBytes")
	if sigs, err := d.Signatures(); err == nil {
		for _, s := range sigs {
			_, _ = d.SignedBytes(s)
		}
	}
	if part, err := d.Partition(); err == nil && part != nil {
		touch("Partition.Order")
		_, _ = part.Order()
		for _, p := range part.Of {
			touch("Part.String")
			_ = p.String()
			break
		}
	}
	for _, n := range nums {
		o, _ := d.Get(Ref{Num: n})
		oracleWalk(o, res, 0)
		if s, ok := ToStream(o); ok {
			touch("Document.DecodeStreamRecoveringLimit")
			_ = d.DecodeStreamRecoveringLimit(s, oracleLimit)
			// The decode wrappers that take no budget (DecodeStream, Decode,
			// DecodeRecovering, DecodeRecoveringLimit, DecodeStreamRecovering)
			// run on the seed in TestOracleCoversTheExportedAPI: here they
			// would allocate with no hook to count it.
			b := d.DecodeBudget()
			touch("DecodeBudgeted")
			_, _, _ = DecodeBudgeted(s.Dict, s.Raw, res, b)
			touch("DecodeRecoveringBudget")
			_ = DecodeRecoveringBudget(s.Dict, s.Raw, res, b)
		}
	}
}

// oracleWalk visits o and everything in it: the type methods and the To*
// accessors, bounded in depth (the parser's own bound is maxParseDepth).
func oracleWalk(o Object, res Resolver, depth int) {
	if o == nil || depth > 8 {
		return
	}
	touch("Resolve")
	_, _ = Resolve(o, res)
	touch("AppendObject")
	_ = AppendObject(nil, o)
	touch("ToArray")
	touch("ToBool")
	touch("ToDict")
	touch("ToFloat")
	touch("ToInt")
	touch("ToName")
	touch("ToString")
	_, _ = ToArray(o)
	_, _ = ToBool(o)
	_, _ = ToDict(o)
	_, _ = ToFloat(o)
	_, _ = ToInt(o)
	_, _ = ToName(o)
	_, _ = ToString(o)
	switch v := o.(type) {
	case Array:
		touch("Array.Kind")
		_ = v.Kind().String()
		for _, e := range v {
			oracleWalk(e, res, depth+1)
		}
	case Dict:
		touch("Dict.Kind")
		touch("Dict.Get")
		_ = v.Kind()
		for k, e := range v {
			if k == "Parent" {
				continue
			}
			_ = v.Get(k)
			touch("ImageFilter")
			_ = ImageFilter(k)
			oracleWalk(e, res, depth+1)
		}
	case *Stream:
		touch("Stream.Kind")
		_ = v.Kind()
		oracleWalk(v.Dict, res, depth+1)
	case Bool:
		touch("Bool.Kind")
		_ = v.Kind()
	case Integer:
		touch("Integer.Kind")
		_ = v.Kind()
	case Real:
		touch("Real.Kind")
		_ = v.Kind()
	case Name:
		touch("Name.Kind")
		_ = v.Kind()
	case Null:
		touch("Null.Kind")
		_ = v.Kind()
	case String:
		touch("String.Kind")
		_ = v.Kind()
	case Ref:
		touch("Ref.Kind")
		touch("Ref.String")
		_ = v.Kind()
		_ = v.String()
	}
}

// oracleFree drives the entry points that take bytes, not a Document.
func oracleFree(file []byte) {
	touch("Linearized")
	_, _ = Linearized(file)
	touch("CheckLinearized")
	_, _ = CheckLinearized(file)
	touch("NewContentScanner")
	touch("ContentScanner.Next")
	sc := NewContentScanner(file)
	touch("ContentScanner.SetDecodeBudget")
	sc.SetDecodeBudget(DecodeBudget{Limit: oracleLimit})
	for i := 0; i < 1000; i++ {
		if _, ok := sc.Next(); !ok {
			break
		}
	}
	touch("ContentScanner.Err")
	_ = sc.Err()
	touch("OperationsBudget")
	_, _ = OperationsBudget(file, DecodeBudget{Limit: oracleLimit})
	// The writers, over what the file's own objects make.
	for _, packed := range []bool{false, true} {
		var w *Writer
		if packed {
			touch("NewPackedWriter")
			w = NewPackedWriter("1.7")
		} else {
			w = NewWriter("1.7")
		}
		// A tight budget: what the file's own objects make cannot outgrow it.
		touch("Writer.SetBudget")
		w.SetBudget(1 << 20)
		touch("Writer.Spend")
		_ = w.Spend(1)
		touch("Writer.Spent")
		_ = w.Spent()
		touch("Writer.Reserve")
		ref := w.Reserve()
		touch("Writer.Put")
		w.Put(ref, Dict{"A": Integer(1)})
		touch("Writer.Add")
		page := w.Add(Dict{"Type": Name("Catalog")})
		touch("Writer.Encrypt")
		w.Encrypt(Encryption{UserPassword: "u", OwnerPassword: "o", Permissions: PermPrint})
		touch("Writer.Finish")
		_, _ = w.Finish(Dict{"Root": page})
		touch("Writer.Err")
		_ = w.Err()
	}
	touch("InlineImage.Expanded")
	_ = (&InlineImage{Dict: Dict{"W": Integer(1)}}).Expanded()
	touch("Permissions.Allows")
	touch("Permissions.String")
	_ = Permissions(0xfffff0c4).Allows(PermPrint)
	_ = Permissions(0xfffff0c4).String()
	touch("Kind.String")
	_ = KindNull.String()
	touch("SyntaxError.Error")
	_ = (&SyntaxError{}).Error()
}

// oracleCheck is the assertion. what names the input in a failure.
func oracleCheck(tb testing.TB, what string, file []byte) {
	tb.Helper()
	before := heapAllocs()
	start := time.Now()
	charged := oracleExercise(file)
	wall := time.Since(start)
	allocated := int64(heapAllocs() - before)
	if limit := oracleK*charged + oracleC; allocated > limit {
		tb.Errorf("%s (%d-byte file): allocated %d bytes, charged %d: more than %d*charged+%d = %d",
			what, len(file), allocated, charged, oracleK, int64(oracleC), limit)
	}
	// The wall-time bound is a bound on the work, so it is scaled by how much
	// slower than native this run measured itself (main_test.go: calibrate).
	// The allocation bound above is exact on every lane and is not scaled.
	limit := time.Duration(float64(oracleNsPerByte*time.Duration(charged)+oracleWall) * suiteSlowdown)
	if suiteSlowdown > 1.5 && testing.Verbose() {
		tb.Logf("%s: wall bound scaled %.1fx for this machine's measured speed", what, suiteSlowdown)
	}
	if wall > limit {
		tb.Errorf("%s (%d-byte file): took %v for %d bytes charged: more than %d ns/byte + %v = %v",
			what, len(file), wall, charged, oracleNsPerByte, oracleWall, limit)
	}
	// And proportional to the FILE, not only to what the account charged: an
	// account whose ceiling is far above what the file can legitimately cost
	// (round 11: 87 KB charged 705 MB, 7.3 s) satisfies the bound above while
	// being quadratic in the input.
	fileLimit := time.Duration(float64(oracleNsPerFileByte*time.Duration(len(file))+oracleFileWall) * suiteSlowdown)
	if wall > fileLimit {
		tb.Errorf("%s (%d-byte file): took %v: more than %d ns per file byte + %v = %v",
			what, len(file), wall, oracleNsPerFileByte, oracleFileWall, fileLimit)
	}
	if testing.Verbose() {
		tb.Logf("%s: file %d B, charged %d B, allocated %d B (%.1fx), wall %v", what, len(file), charged, allocated, float64(allocated)/float64(max(charged, 1)), wall)
	}
}

func oracleDeflate(tb testing.TB, b []byte) []byte {
	tb.Helper()
	var z bytes.Buffer
	w, _ := zlib.NewWriterLevel(&z, zlib.BestCompression)
	if _, err := w.Write(b); err != nil {
		tb.Fatal(err)
	}
	if err := w.Close(); err != nil {
		tb.Fatal(err)
	}
	return z.Bytes()
}

// oracleObjStmFile is a file whose object 3 is an object stream of n pairs
// whose decoded text is decoded and whose index is first bytes long.
func oracleObjStmFile(tb testing.TB, n, first int, decoded []byte) []byte {
	z := oracleDeflate(tb, decoded)
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n")
	fmt.Fprintf(&f, "3 0 obj<</Type/ObjStm/N %d/First %d/Filter/FlateDecode/Length %d>>stream\n", n, first, len(z))
	f.Write(z)
	f.WriteString("\nendstream endobj\ntrailer<</Root 1 0 R>>\n")
	return f.Bytes()
}

// oracleSameOffset: K pairs naming one array of m elements (round 9).
func oracleSameOffset(tb testing.TB, k, m int) []byte {
	var idx bytes.Buffer
	for i := 0; i < k; i++ {
		fmt.Fprintf(&idx, "%d 0 ", 1000+i)
	}
	body := "[" + strings.Repeat("1 ", m) + "]"
	return oracleObjStmFile(tb, k, idx.Len(), append(idx.Bytes(), body...))
}

// oracleFailingPairs: K pairs naming one offset where the parse fails after
// reading n bytes of fill (round 10, R10-1).
func oracleFailingPairs(tb testing.TB, k, n int, head string, fill byte) []byte {
	idx := bytes.Repeat([]byte("9 0 "), k)
	body := append([]byte(head), bytes.Repeat([]byte{fill}, n)...)
	return oracleObjStmFile(tb, k, len(idx), append(idx, body...))
}

// oracleNested: k plain objects whose strings nest, so that every header the
// rebuild's scan finds holds all the later ones (round 10, R10-2).
func oracleNested(k int, closed bool) []byte {
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n")
	for i := 0; i < k; i++ {
		fmt.Fprintf(&f, "%d 0 obj(", 10+i)
	}
	if closed {
		f.WriteString(strings.Repeat(")endobj\n", k))
	}
	f.WriteString("\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\ntrailer<</Root 1 0 R>>\n")
	return f.Bytes()
}

// oracleRepros are the files of rounds 8 to 10 that each beat a bound.
func oracleRepros(tb testing.TB) map[string][]byte {
	return map[string][]byte{
		"r9 same offset 50x200k":     oracleSameOffset(tb, 50, 200_000),
		"r9 same offset 100x400k":    oracleSameOffset(tb, 100, 400_000),
		"r10 failing comment":        oracleFailingPairs(tb, 10_000, 200_000, "%", 'a'),
		"r10 failing space":          oracleFailingPairs(tb, 10_000, 200_000, "", ' '),
		"r10 failing string":         oracleFailingPairs(tb, 10_000, 200_000, "(", 'a'),
		"r10 failing string (large)": oracleFailingPairs(tb, 20_000, 400_000, "(", 'a'),
		"r10 nested closed 4000":     oracleNested(4000, true),
		"r10 nested closed 8000":     oracleNested(8000, true),
		"r10 nested open 8000":       oracleNested(8000, false),
		"r10 nested open 16000":      oracleNested(16000, false),
		// Round 12: the oracle drove Signatures only over the seed, so a shared
		// /ByteRange array copied once per field passed unseen.
		"r12 signatures x shared array": r12SigFields(2000, 20_000),
		"r12 encrypt length 136":        r12Encrypted(2, 3, 136),
	}
}

func TestOracleOnTheRoundEightToTenRepros(t *testing.T) {
	for name, file := range oracleRepros(t) {
		oracleCheck(t, name, file)
	}
}

// FuzzOracle holds the same assertion for any input. Its seeds are the repros
// above and the small files other tests build.
func FuzzOracle(f *testing.F) {
	for _, file := range oracleRepros(f) {
		f.Add(file)
	}
	f.Add([]byte("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\ntrailer<</Root 1 0 R>>\n"))
	f.Fuzz(func(t *testing.T, file []byte) {
		oracleCheck(t, "fuzz", file)
	})
}
