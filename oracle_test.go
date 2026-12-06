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
	oracleK = 16
	// oracleC: the fixed cost of a Document (maps, decryptor tables, the
	// runtime's own bookkeeping seen through the allocation counter).
	oracleC = 16 << 20
	// oracleNsPerByte: the lexer runs at about 5 ns per byte, a decode at about
	// 2 ns; 200 leaves a factor of 40 for a loaded machine.
	oracleNsPerByte = 200
	// oracleWall: the fixed time allowance.
	oracleWall = 2 * time.Second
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
	if d, err := OpenWithOptions(file, WithDecodeBudget(DecodeBudget{Limit: oracleLimit, Charge: hook})); err == nil {
		nums := make([]int, 0, len(d.xref))
		for n := range d.xref {
			nums = append(nums, n)
		}
		slices.Sort(nums)
		for _, n := range nums {
			o, _ := d.Get(Ref{Num: n})
			if s, ok := ToStream(o); ok {
				d.DecodeStreamRecovering(s)
			}
		}
		_, _ = d.Catalog()
		for i := 0; i < d.PageCount() && i < 16; i++ {
			_, _ = d.Page(i)
			_, _ = d.PageOperations(i)
		}
	}
	// The entry points that take no Document draw on their own account.
	own := publicParseLimit(file)
	_, _, _ = ParseObject(file)
	_, _, _, _ = ParseIndirectObject(file, nil)
	_, _ = Operations(file)
	return charged + 3*own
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
