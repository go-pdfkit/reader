package reader

import (
	"errors"
	"strconv"
	"testing"
)

// refusing makes d.Get refuse ref num with ErrNestingTooDeep, the package's own
// refusal that wraps ErrOverBudget: the object is in the cross-reference table
// and the load stack is full, so Get reaches the depth check. Objects already in
// the cache still read, which is how a fixture keeps its other keys.
func refusing(d *Document, num int) {
	d.xref[num] = xrefEntry{kind: 'n', offset: 0}
	for i := 1; i <= maxLoadDepth; i++ {
		d.loading[-i] = true
	}
}

// relieve empties the load stack, so the same Get succeeds afterwards.
func relieve(d *Document) {
	for k := range d.loading {
		delete(d.loading, k)
	}
}

func TestR20TheFixtureRefusesWithTheBudgetError(t *testing.T) {
	d := bareDoc(nil, nil, nil)
	refusing(d, 5)
	if _, err := d.Get(Ref{Num: 5}); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("the seam does not refuse: %v", err)
	}
}

// ⛔ A REFUSED PARENT IS NOT AN ABSENT ONE: pushInherited returned the page
// without its inherited attributes and a nil error.
func TestR20PushInheritedReturnsTheRefusal(t *testing.T) {
	d := bareDoc(nil, nil, nil)
	refusing(d, 2)
	page := Dict{"Type": Name("Page"), "Parent": Ref{Num: 2}}
	got, err := d.pushInherited(Ref{Num: 1}, page)
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("a refused parent was taken for an absent one: %v", err)
	}
	if got != nil {
		t.Errorf("a partial page came back with the refusal: %v", got)
	}
}

func TestR20TheEmissionCarriesTheRefusalOfTheInheritedWalk(t *testing.T) {
	d := bareDoc(nil, []Ref{{Num: 1}}, map[int]Object{1: Dict{"Type": Name("Page"), "Parent": Ref{Num: 2}}})
	d.buf = []byte("%PDF-1.7\n")
	refusing(d, 2)
	p := &Partition{
		Of:              map[int]Part{1: PartFirstPage},
		Pages:           [][]int{{1}},
		PageObjects:     []int{1},
		Shared:          [][]int{nil},
		FirstPageObject: 1,
	}
	_, err := d.linearizeFrom(p)
	if !errors.Is(err, ErrCannotLinearize) || !errors.Is(err, ErrOverBudget) {
		t.Fatalf("the refusal was swallowed or lost its kind: %v", err)
	}
}

func TestR20TheEmissionKeepsTheRefusalOfAnObjectItCannotRead(t *testing.T) {
	d := bareDoc(nil, nil, nil)
	d.buf = []byte("%PDF-1.7\n")
	refusing(d, 1)
	p := &Partition{
		Of:              map[int]Part{1: PartCatalog},
		Pages:           [][]int{{1}},
		PageObjects:     []int{1},
		Shared:          [][]int{nil},
		FirstPageObject: 1,
	}
	_, err := d.linearizeFrom(p)
	if !errors.Is(err, ErrCannotLinearize) || !errors.Is(err, ErrOverBudget) {
		t.Fatalf("the refusal of Get became prose: %v", err)
	}
}

// ⛔ childRefs memoised a refused Get as "no kids", so the next walk laid the
// document out without what the object names.
func TestR20ChildRefsDoesNotMemoiseARefusal(t *testing.T) {
	d := bareDoc(nil, nil, nil)
	refusing(d, 2)
	if _, err := d.childRefs(Ref{Num: 2}); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("the refusal was not returned: %v", err)
	}
	if _, memo := d.childRefsMemo[2]; memo {
		t.Fatalf("the refusal was memoised as an object with no kids")
	}
	relieve(d)
	d.cache[2] = Dict{"K": Ref{Num: 7}}
	kids, err := d.childRefs(Ref{Num: 2})
	if err != nil || len(kids) != 1 || kids[0].Num != 7 {
		t.Fatalf("after the refusal the object does not read: %v, %v", kids, err)
	}
}

func TestR20ReachAndPartitionCarryTheRefusal(t *testing.T) {
	d := bareDoc(nil, nil, nil)
	refusing(d, 2)
	if _, err := d.reach([]Object{Ref{Num: 2}}, nil); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("reach swallowed the refusal: %v", err)
	}

	d = bareDoc(Dict{"Root": Ref{Num: 1}, "Info": Ref{Num: 9}}, []Ref{{Num: 3}}, map[int]Object{
		1: Dict{"Type": Name("Catalog"), "Pages": Ref{Num: 2}},
		2: Dict{"Type": Name("Pages"), "Count": Integer(1), "Kids": Array{Ref{Num: 3}}},
		3: Dict{"Type": Name("Page"), "Parent": Ref{Num: 2}},
	})
	refusing(d, 9)
	if _, err := d.Partition(); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("Partition swallowed the trailer sweep's refusal: %v", err)
	}
}

// ⛔ THE HINT TABLE KEPT ITS CAUSE BY %v: the refusal became prose and
// errors.Is could no longer see ErrOverBudget.
func TestR20HintTableKeepsTheRefusal(t *testing.T) {
	const head = "%PDF-1.7\n"
	t.Run("the stream does not decode", func(t *testing.T) {
		raw := deflate(make([]byte, 1<<16))
		d := bareDoc(nil, nil, nil)
		d.buf = []byte(head + "9 0 obj\n<< /Length " + itoa(len(raw)) + " /Filter /FlateDecode >>\nstream\n" +
			string(raw) + "\nendstream\nendobj\n")
		d.SetDecodeBudget(DecodeBudget{Limit: 100})
		_, err := d.readHintTables(&Linearization{HintOffset: len(head)})
		if !errors.Is(err, errHintTable) || !errors.Is(err, ErrOverBudget) {
			t.Fatalf("the decode refusal lost its kind: %v", err)
		}
	})
}

func itoa(n int) string { return strconv.Itoa(n) }

// ⛔ An image filter's result is accepted whatever its length: the inline-image
// end search must not hold it to /W*/H*/BPC's byte count, which a JPX stream
// does not have.
func TestR20AnImageFilterIsNotHeldToTheSampleCount(t *testing.T) {
	if !inlineDataDecodes(Dict{"Filter": Name("JPXDecode")}, []byte("x"), 99, true) {
		t.Fatal("an image-filter result was held to the raw sample count")
	}
}

func TestR20ANilTrailerReachesNothing(t *testing.T) {
	d := bareDoc(nil, nil, nil)
	got, err := d.reachFromTrailer()
	if err != nil || len(got) != 0 || got == nil {
		t.Fatalf("a nil trailer reached %v, %v", got, err)
	}
}

// ⛔ first + offset WRAPPED on a 32-bit int: an offset near the maximum became
// a small or negative slice bound. It is now measured in int64 and refused.
func TestR20AHugeObjectStreamOffsetIsRefusedNotWrapped(t *testing.T) {
	b := newBuilder()
	b.obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	b.obj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	b.obj(3, "<< /Type /Page /MediaBox [0 0 10 10] >>")
	index := "10 9223372036854775807 11 0 "
	b.streamObj(4, "/Type /ObjStm /N 2 /First "+itoa(len(index)), []byte(index+"<< /Say 42 >>"))
	d, err := Open(b.table("/Root 1 0 R"))
	if err != nil {
		t.Fatal(err)
	}
	objs, err := d.objectStream(4)
	if err != nil {
		t.Fatalf("objectStream: %v", err)
	}
	if _, bad := objs[10]; bad {
		t.Errorf("an object at offset 2^63-1 was read")
	}
	if _, ok := objs[11]; !ok {
		t.Errorf("the well-formed object next to it was lost: %v", objs)
	}
}
