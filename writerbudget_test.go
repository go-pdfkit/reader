package reader

import (
	"errors"
	"strings"
	"testing"
)

// ⛔ ONE BUDGET PER WRITE. Bytes put into the file and units a walk charges draw
// on the same number, and a writer that has run out refuses instead of writing.
func TestWriterBudget(t *testing.T) {
	t.Run("no budget never refuses", func(t *testing.T) {
		w := NewWriter("")
		if !w.Spend(1<<62) || w.Spent() {
			t.Fatal("a writer with no budget refused")
		}
	})

	t.Run("a charge past the budget is refused and reported", func(t *testing.T) {
		w := NewWriter("")
		w.SetBudget(10)
		if !w.Spend(10) {
			t.Fatal("the whole budget was refused")
		}
		if w.Spend(1) {
			t.Fatal("a charge past the budget was accepted")
		}
		if !w.Spent() || !errors.Is(w.Err(), ErrOutputBudget) {
			t.Fatalf("not reported: %v", w.Err())
		}
	})

	t.Run("a negative charge is refused", func(t *testing.T) {
		w := NewWriter("")
		w.SetBudget(10)
		if w.Spend(-1) {
			t.Fatal("a negative charge was accepted")
		}
	})

	t.Run("objects are charged by their bytes and refused when it is gone", func(t *testing.T) {
		for _, pack := range []bool{false, true} {
			w := NewWriter("")
			if pack {
				w = NewPackedWriter("")
			}
			w.SetBudget(2000)
			for i := 0; i < 100; i++ {
				w.Add(Dict{"K": String(strings.Repeat("x", 100))})
			}
			if _, err := w.Finish(Dict{}); !errors.Is(err, ErrOutputBudget) {
				t.Fatalf("pack=%v: Finish = %v, want the budget error", pack, err)
			}
		}
	})

	t.Run("a spent writer keeps nothing more", func(t *testing.T) {
		w := NewPackedWriter("")
		w.SetBudget(200)
		for i := 0; i < 1000; i++ {
			w.Add(Dict{"K": String(strings.Repeat("x", 100))})
		}
		if len(w.pending) > 2 {
			t.Fatalf("%d objects kept after the budget was gone", len(w.pending))
		}
	})

	t.Run("a document reports the size of its file", func(t *testing.T) {
		file := []byte("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\ntrailer<</Root 1 0 R>>\n")
		d, err := Open(file)
		if err != nil {
			t.Fatal(err)
		}
		if d.Size() != len(file) {
			t.Fatalf("Size = %d, want %d", d.Size(), len(file))
		}
	})

	t.Run("a write inside its budget is untouched", func(t *testing.T) {
		w := NewWriter("")
		w.SetBudget(1 << 20)
		w.Add(Dict{"K": Integer(1)})
		if _, err := w.Finish(Dict{}); err != nil {
			t.Fatal(err)
		}
	})
}
