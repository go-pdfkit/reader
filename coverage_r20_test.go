package reader

import (
	"bytes"
	"errors"
	"testing"
)

// A decode that fits in one chunk and fills more than half of it is handed
// back as read, not copied: the common case costs one allocation, not two. The
// limit is the output's exact size, so the last read never asks for a new chunk.
func TestReadAllMeteredKeepsAHalfFullChunk(t *testing.T) {
	want := bytes.Repeat([]byte{7}, readChunk*3/4)
	got, err := readAllMetered(bytes.NewReader(want), limitMeter(int64(len(want))))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, want %d", len(got), len(want))
	}
	if cap(got) != readChunk {
		t.Fatalf("cap %d: the chunk was copied, want it handed back (cap %d)", cap(got), readChunk)
	}
}

// A second, different picture decoded after the first has spent most of the
// ceiling is cut at what is LEFT times the discount, not at what its own
// dictionary declares.
func TestASecondPictureIsCutAtWhatIsLeft(t *testing.T) {
	wr := NewWriter("1.7")
	pagesRef := wr.Reserve()
	pic := func(w, h int) Ref {
		return wr.Add(&Stream{Dict: Dict{
			"Type": Name("XObject"), "Subtype": Name("Image"),
			"Width": Integer(w), "Height": Integer(h),
			"ColorSpace": Name("DeviceGray"), "BitsPerComponent": Integer(8),
			"Filter": Name("FlateDecode"),
		}, Raw: flateOf(t, make([]byte, w*h))})
	}
	first := pic(2500, 3300)
	second := pic(4000, 4000)
	wr.Put(pagesRef, Dict{"Type": Name("Pages"), "Kids": Array{}, "Count": Integer(0)})
	root := wr.Add(Dict{"Type": Name("Catalog"), "Pages": pagesRef})
	file, err := wr.Finish(Dict{"Root": root})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := decodeNTimes(t, doc, first, 1); err != nil {
		t.Fatalf("the first picture: n=%d err=%v", n, err)
	}
	spent := doc.delivered
	if _, err := decodeNTimes(t, doc, second, 1); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("the second picture (16 MB declared, %d bytes of ceiling left): err=%v, want ErrOverBudget", doc.deliveryCeiling()-spent, err)
	}
	if over := doc.delivered - doc.deliveryCeiling(); over > imageDiscount {
		t.Fatalf("the second picture was charged %d bytes past the ceiling", over)
	}
}
