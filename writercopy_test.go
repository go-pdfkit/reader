package reader

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

// ⛔ objectSize is what emit charges BEFORE it builds the bytes, so it has to be
// the length AppendObject writes, for every kind of object.
func TestObjectSizeIsExact(t *testing.T) {
	big := Dict{}
	for i := 0; i < 20; i++ {
		big[Name(fmt.Sprintf("K%d", i))] = Integer(i)
	}
	objs := []Object{
		nil, Null{}, Bool(true), Bool(false), Integer(0), Integer(-123456789),
		Real(0), Real(math.NaN()), Real(math.Inf(1)), Real(-0.5), Real(1e300), Real(3.14159),
		String("plain"), String("par(en)\\ \n\r\t"), String([]byte{0, 1, 2, 200, 255}),
		String("\x00\x01\x02\x03\x04"), String(""),
		Name("Plain"), Name("a b#c/d(e)\x00\xff"), Name(""),
		Ref{Num: 12, Gen: 3}, Array{}, Array{Integer(1), Name("x"), Array{}}, Dict{}, big,
		Dict{"A": Array{big, String("z")}, "B": Ref{Num: 1}},
		&Stream{Dict: Dict{}, Raw: []byte("raw")},
		&Stream{Dict: Dict{"Length": Integer(99999), "Filter": Name("FlateDecode")}, Raw: bytes.Repeat([]byte("x"), 1234)},
		&Stream{Raw: nil},
	}
	for i, o := range objs {
		if got, want := objectSize(o), int64(len(AppendObject(nil, o))); got != want {
			t.Errorf("object %d (%T): objectSize = %d, AppendObject wrote %d", i, o, got, want)
		}
	}
}

// bigDirect builds a direct dictionary of n entries; each call is a NEW map.
func bigDirect(n int) Dict {
	d := Dict{}
	for i := 0; i < n; i++ {
		d[Name(fmt.Sprintf("G%d", i))] = Integer(i)
	}
	return d
}

// ⛔ A big direct container reached again — an inherited /Resources, a shared
// /Annots — is copied twice and referenced after that, whatever the number of
// pages that name it.
func TestCopySharesBigDirectContainers(t *testing.T) {
	t.Run("dictionary", func(t *testing.T) {
		w := NewWriter("")
		src := bigDirect(100)
		first := w.Copy(nil, src)
		if _, ok := first.(Dict); !ok {
			t.Fatalf("the first sight is a %T, want the dictionary inline", first)
		}
		second := w.Copy(nil, src)
		ref, ok := second.(Ref)
		if !ok {
			t.Fatalf("the second sight is a %T, want a reference", second)
		}
		for i := 0; i < 50; i++ {
			if got := w.Copy(nil, src); got != ref {
				t.Fatalf("sight %d = %v, want %v", i, got, ref)
			}
		}
		if w.next != 2 { // one object: the shared one
			t.Errorf("%d objects reserved, want 1", w.next-1)
		}
	})

	t.Run("array", func(t *testing.T) {
		w := NewWriter("")
		src := make(Array, 40)
		for i := range src {
			src[i] = Integer(i)
		}
		if _, ok := w.Copy(nil, src).(Array); !ok {
			t.Fatal("the first sight is not the array inline")
		}
		ref, ok := w.Copy(nil, src).(Ref)
		if !ok || w.Copy(nil, src) != Object(ref) {
			t.Fatal("later sights do not share one reference")
		}
	})

	t.Run("a caller changing the first copy cannot change the shared one", func(t *testing.T) {
		w := NewWriter("")
		src := bigDirect(10)
		first := w.Copy(nil, src).(Dict)
		first["Evil"] = Integer(1)
		delete(first, "G0")
		ref := w.Copy(nil, src).(Ref)
		w.Put(w.Reserve(), Null{}) // keep numbering moving
		out, err := w.Finish(Dict{})
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(out, []byte("/Evil")) || !bytes.Contains(out, []byte("/G0 0")) {
			t.Errorf("object %v followed the caller's edit:\n%s", ref, out)
		}
	})

	t.Run("a small container stays inline", func(t *testing.T) {
		w := NewWriter("")
		src := bigDirect(memoMin - 1)
		for i := 0; i < 5; i++ {
			if _, ok := w.Copy(nil, src).(Dict); !ok {
				t.Fatal("a small dictionary was made indirect")
			}
		}
	})

	t.Run("two equal dictionaries are two", func(t *testing.T) {
		w := NewWriter("")
		w.Copy(nil, bigDirect(20))
		if _, ok := w.Copy(nil, bigDirect(20)).(Dict); !ok {
			t.Fatal("equal content was taken for the same object")
		}
	})
}

// copyBomb reports whether copying n pages' worth of one big direct dictionary
// stayed inside a budget of units, and what the writer said.
func copyBomb(budget int64, pages int) (spent bool, err error) {
	w := NewWriter("")
	w.SetBudget(budget)
	src := bigDirect(2000)
	for i := 0; i < pages; i++ {
		w.Copy(nil, src)
	}
	return w.Spent(), w.Err()
}

// ⛔ Copy charges what it is about to allocate, BEFORE allocating it.
func TestCopyChargesTheBudget(t *testing.T) {
	t.Run("distinct containers past the budget are refused", func(t *testing.T) {
		w := NewWriter("")
		w.SetBudget(10000)
		for i := 0; i < 20; i++ {
			w.Copy(nil, bigDirect(1000))
		}
		if !w.Spent() || !errors.Is(w.Err(), ErrOutputBudget) {
			t.Fatalf("not refused: %v", w.Err())
		}
	})

	t.Run("each kind of node is charged", func(t *testing.T) {
		for name, o := range map[string]Object{
			"array":  make(Array, 1000),
			"dict":   bigDirect(1000),
			"stream": &Stream{Dict: bigDirect(1000), Raw: []byte("x")},
		} {
			w := NewWriter("")
			w.SetBudget(100)
			if got := w.Copy(nil, o); !w.Spent() || got != (Null{}) {
				t.Errorf("%s: copied %T under a budget of 100 (spent=%v)", name, got, w.Spent())
			}
		}
	})

	t.Run("the walk goes red without the charge", func(t *testing.T) {
		defer func() { copyCharged = true }()
		for _, charged := range []bool{true, false} {
			copyCharged = charged
			w := NewWriter("")
			w.SetBudget(1000)
			w.Copy(nil, bigDirect(2000))
			if w.Spent() == !charged {
				t.Errorf("charged=%v: Spent = %v", charged, w.Spent())
			}
		}
	})

	t.Run("many pages cost two copies", func(t *testing.T) {
		// Without the sharing 500 pages need 500 × ~190 KB; with it, three.
		if spent, err := copyBomb(2<<20, 500); spent {
			t.Fatalf("500 sights of one dictionary outgrew 2 MiB: %v", err)
		}
	})

	t.Run("a refused node is Null and noted", func(t *testing.T) {
		w := NewWriter("")
		w.SetBudget(0)
		if got := w.Copy(nil, Dict{"A": Integer(1)}); got != (Null{}) || w.Err() == nil {
			t.Errorf("got %v, err %v", got, w.Err())
		}
	})
}

// emit refuses an object that does not fit BEFORE building its bytes.
func TestEmitRefusesBeforeBuilding(t *testing.T) {
	w := NewWriter("")
	w.SetBudget(100)
	w.Add(&Stream{Dict: Dict{}, Raw: []byte(strings.Repeat("x", 1<<20))})
	if !w.Spent() {
		t.Fatal("a megabyte went into a budget of 100")
	}
	if w.buf.Len() > 100 {
		t.Errorf("%d bytes were written", w.buf.Len())
	}
}

// compressStream deflates only a stream with no filter, and only when packing.
func TestCompressStreamGuard(t *testing.T) {
	w := NewWriter("")
	w.pack = true
	if got := w.compressStream(Integer(1)); got != Object(Integer(1)) {
		t.Errorf("a non-stream changed: %v", got)
	}
	filtered := &Stream{Dict: Dict{"Filter": Name("ASCIIHexDecode")}, Raw: []byte("41")}
	if got := w.compressStream(filtered); got != Object(filtered) {
		t.Error("a stream with a filter was recompressed")
	}
	plain := &Stream{Dict: Dict{}, Raw: bytes.Repeat([]byte("a"), 500)}
	out, ok := w.compressStream(plain).(*Stream)
	if !ok || out.Dict.Get("Filter") != Object(Name("FlateDecode")) || len(out.Raw) >= 500 {
		t.Errorf("an unfiltered stream was not deflated: %+v", out)
	}
	w.pack = false
	if got := w.compressStream(plain); got != Object(plain) {
		t.Error("deflated without packing")
	}
}
