package reader

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
)

// nestedStreams is a file with no table holding n stream headers inside one
// another, the innermost having the lowest number, so that reading them by
// number goes from the inside out. Every /Length is true and reaches the one
// endstream at the end, so no read scans for it.
func nestedStreams(n int) []byte {
	const w = len("0000003 0 obj<</Length 000000000>>stream\n")
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	for i := n; i > 2; i-- {
		fmt.Fprintf(&b, "%07d 0 obj<</Length %09d>>stream\n", i, w*(i-3)+1)
	}
	b.WriteString("x\nendstream endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\ntrailer<</Root 1 0 R>>\n")
	return b.Bytes()
}

// Recording a read must not write again what the reads inside it wrote: the
// work of a whole rebuild is bounded by the file, not by the reads times the
// file.
func TestRecordingNestedReadsIsLinear(t *testing.T) {
	// Writing every read in full took 32, 128 and 513 million words.
	for _, n := range []int{10000, 20000, 40000} {
		file := nestedStreams(n)
		d, err := Open(file)
		if err != nil {
			t.Fatal(err)
		}
		if !d.Repaired() {
			t.Fatal("the file was not rebuilt")
		}
		o, err := d.Get(Ref{Num: n})
		if err != nil {
			t.Fatal(err)
		}
		if o.Kind() != KindStream {
			t.Fatalf("the outermost object is %v", o.Kind())
		}
		// Each word is filled once, and each read adds a few visits of its own.
		limit := len(file)/64 + 4*n
		t.Logf("n=%d: %d words visited, limit %d", n, d.spanWork, limit)
		if d.spanWork > limit {
			t.Errorf("n=%d: %d words visited, at most %d expected", n, d.spanWork, limit)
		}
	}
}

// Jumping over full words changes no answer: an offset is inside when some read
// holds it strictly, in whatever order and however the reads lie.
func TestInsideReadAgreesWithEveryRead(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 3000 {
		size := 1 + r.IntN(1500)
		d := &Document{buf: make([]byte, size)}
		want := make([]bool, size+1)
		var reads [][2]int
		for k := range 1 + r.IntN(20) {
			start := r.IntN(size)
			end := start + r.IntN(size-start+1)
			if k > 0 && r.IntN(3) == 0 {
				// Touching, or around, an earlier read.
				old := reads[r.IntN(k)]
				start = max(0, old[0]-r.IntN(3))
				end = min(size, old[1]+r.IntN(130))
			}
			reads = append(reads, [2]int{start, end})
			d.noteRead(start, end)
			for off := start + 1; off < end; off++ {
				want[off] = true
			}
		}
		for off := range want {
			if got := d.insideRead(off); got != want[off] {
				t.Fatalf("after %v of %d bytes, insideRead(%d) = %v", reads, size, off, got)
			}
		}
	}
}
