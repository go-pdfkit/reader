package reader

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"
)

// descending is a file with no table whose n objects are written from the
// highest number to the lowest, so that reading them by number goes backwards
// through the file.
func descending(n int) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	for i := n; i > 2; i-- {
		fmt.Fprintf(&b, "%d 0 obj 0 endobj\n", i)
	}
	b.WriteString("2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\ntrailer<</Root 1 0 R>>\n")
	return b.Bytes()
}

// What one read records must not cost more as more has been read: each record
// once rebuilt the list of every span after it.
func TestReadingARebuiltFileBackwardsIsNotQuadratic(t *testing.T) {
	const n = 20000
	file := descending(n)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	// The rebuild reads every object by number, to find the object streams.
	d, err := Open(file)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Repaired() {
		t.Fatal("the file was not rebuilt")
	}
	// About 1 KiB an object is used; the quadratic record added 160 KiB.
	if got := (after.TotalAlloc - before.TotalAlloc) / n; got > 4096 {
		t.Errorf("%d bytes allocated per object read", got)
	}
	for i := 3; i <= n; i++ {
		o, err := d.Get(Ref{Num: i})
		if err != nil {
			t.Fatal(err)
		}
		if o != Integer(0) {
			t.Fatalf("object %d is %v", i, o)
		}
	}
}
