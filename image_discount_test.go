package reader

import (
	"errors"
	"testing"
)

// imageFile is a file holding one picture w x h of one 8-bit gray sample per
// pixel, every sample 0 (what a clean scan of a white sheet is): it compresses
// a thousand to one, far past what any other content does.
func imageFile(t *testing.T, w, h int, declaredW, declaredH int) ([]byte, Ref) {
	t.Helper()
	wr := NewWriter("1.7")
	pagesRef := wr.Reserve()
	pic := wr.Add(&Stream{Dict: Dict{
		"Type": Name("XObject"), "Subtype": Name("Image"),
		"Width": Integer(declaredW), "Height": Integer(declaredH),
		"ColorSpace": Name("DeviceGray"), "BitsPerComponent": Integer(8),
		"Filter": Name("FlateDecode"),
	}, Raw: flateOf(t, make([]byte, w*h))})
	wr.Put(pagesRef, Dict{"Type": Name("Pages"), "Kids": Array{}, "Count": Integer(0)})
	root := wr.Add(Dict{"Type": Name("Catalog"), "Pages": pagesRef})
	b, err := wr.Finish(Dict{"Root": root})
	if err != nil {
		t.Fatal(err)
	}
	return b, pic
}

func decodeNTimes(t *testing.T, doc *Document, ref Ref, n int) (done int, err error) {
	t.Helper()
	o, gerr := doc.Get(ref)
	if gerr != nil {
		t.Fatal(gerr)
	}
	s := o.(*Stream)
	for ; done < n; done++ {
		if _, _, err = doc.DecodeStream(s); err != nil {
			return done, err
		}
	}
	return done, nil
}

// A clean scan is accepted: a sheet of white is the most compressible picture
// there is, and the pages of one document are all alike.
func TestACleanScanIsDelivered(t *testing.T) {
	const w, h = 2500, 3300 // letter at 300 DPI, 8.2 MB decoded
	file, ref := imageFile(t, w, h, w, h)
	doc, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if ratio := w * h / len(file); ratio < 100 {
		t.Fatalf("the fixture compresses %d:1, not past what 32:1 allowed: it measures nothing", ratio)
	}
	if n, err := decodeNTimes(t, doc, ref, 1); err != nil {
		t.Fatalf("decode %d of a clean scan: %v", n+1, err)
	}
}

// The discount is for the first decode of a picture in a scope. One picture
// shared by N pages and decoded N times is N times the work: a repeat is charged
// in full, so the bound holds for the TOTAL decoded, not for unique pictures.
func TestARepeatDecodeOfAPictureIsChargedInFull(t *testing.T) {
	const w, h = 2500, 3300
	file, ref := imageFile(t, w, h, w, h)
	doc, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	n, err := decodeNTimes(t, doc, ref, 100)
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("%d decodes of one picture: err=%v, want ErrOverBudget", n, err)
	}
	if total := int64(n) * w * h; total > 2*doc.deliveryCeiling() {
		t.Fatalf("%d decodes = %d bytes decoded, past twice the ceiling %d", n, total, doc.deliveryCeiling())
	}
	// A new scope forgives it: the next operation is held to the same bound as the first.
	doc.BeginOperation()
	if n, err := decodeNTimes(t, doc, ref, 1); err != nil {
		t.Fatalf("first decode of a new scope: n=%d err=%v", n, err)
	}
}

// Sabotage control: with the discount off the same scan is refused, so the
// test above holds because of it.
func TestACleanScanIsRefusedWithoutTheDiscount(t *testing.T) {
	const w, h = 2500, 3300
	file, ref := imageFile(t, w, h, w, h)
	doc, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	imageDiscountOn = false
	defer func() { imageDiscountOn = true }()
	if n, err := decodeNTimes(t, doc, ref, 8); !errors.Is(err, ErrOverBudget) {
		t.Fatalf("%d decodes at full price: err=%v, want ErrOverBudget: the control measures nothing", n, err)
	}
}

// The discount is a price, not a pass: the same picture decoded over and over
// from a tiny file is refused, a bounded number of pictures in.
func TestAPictureDecodedOverAndOverIsRefused(t *testing.T) {
	const w, h = 2500, 3300
	file, ref := imageFile(t, w, h, w, h)
	doc, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	n, err := decodeNTimes(t, doc, ref, 100000)
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("%d decodes of one picture (%d MB of pixels from a %d byte file): err=%v, want ErrOverBudget", n, n*w*h>>20, len(file), err)
	}
	if work := int64(n) * w * h; work > imageDiscount*doc.deliveryCeiling()+w*h {
		t.Fatalf("the picture bought %d bytes of work past a bound of %d", work, imageDiscount*doc.deliveryCeiling())
	}
}

// The renderer wraps the same bytes in a new Stream for every use: the picture is
// known by its bytes, so a repeat through a rebuilt Stream is a repeat all the same.
func TestARepeatThroughARebuiltStreamIsChargedInFull(t *testing.T) {
	const w, h = 2500, 3300
	file, ref := imageFile(t, w, h, w, h)
	doc, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	o, _ := doc.Get(ref)
	s := o.(*Stream)
	n := 0
	for ; n < 100; n++ {
		if _, _, err = doc.DecodeStream(&Stream{Dict: s.Dict, Raw: s.Raw}); err != nil {
			break
		}
	}
	if !errors.Is(err, ErrOverBudget) || int64(n)*w*h > 2*doc.deliveryCeiling() {
		t.Fatalf("%d decodes through rebuilt streams: err=%v, want ErrOverBudget within twice the ceiling", n, err)
	}
}

// A picture whose dictionary says 10 x 10 is cut at that size: it cannot decode
// to a gigabyte on the strength of a price meant for the sizes it declares.
func TestAPictureIsCutAtItsDeclaredSize(t *testing.T) {
	file, ref := imageFile(t, 4096, 4096, 10, 10)
	doc, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	o, _ := doc.Get(ref)
	dec := doc.DecodeStreamRecovering(o.(*Stream))
	if len(dec.Data) > 100+imageSlack+1 {
		t.Fatalf("a 10 x 10 picture decoded %d bytes", len(dec.Data))
	}
}

// A size that is a reference the file cannot resolve (an object that is
// itself) is a picture whose size is unknown: it is charged in full.
func TestAnUnresolvableSizeIsNotTrusted(t *testing.T) {
	wr := NewWriter("1.7")
	pagesRef := wr.Reserve()
	loop := wr.Reserve()
	wr.Put(loop, loop)
	wr.Put(pagesRef, Dict{"Type": Name("Pages"), "Kids": Array{}, "Count": Integer(0)})
	root := wr.Add(Dict{"Type": Name("Catalog"), "Pages": pagesRef})
	b, err := wr.Finish(Dict{"Root": root})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Open(b)
	if err != nil {
		t.Fatal(err)
	}
	d := Dict{"Subtype": Name("Image"), "Width": loop, "Height": Integer(10), "ColorSpace": Name("DeviceGray")}
	if got, ok := doc.declaredImageBytes(d); ok || got != 0 {
		t.Fatalf("a size that does not resolve was trusted: %d,%v", got, ok)
	}
}

// With the discount off, a well-formed picture dictionary is not trusted.
func TestDeclaredImageBytesOffTrustsNothing(t *testing.T) {
	imageDiscountOn = false
	defer func() { imageDiscountOn = true }()
	d := Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceGray")}
	if got, ok := (&Document{}).declaredImageBytes(d); ok || got != 0 {
		t.Fatalf("trusted with the discount off: %d,%v", got, ok)
	}
}

func TestDeclaredImageBytes(t *testing.T) {
	doc := &Document{}
	cases := []struct {
		name string
		d    Dict
		want int64
		ok   bool
	}{
		{"not an image", Dict{"Subtype": Name("Form")}, 0, false},
		{"form that carries picture keys", Dict{"Subtype": Name("Form"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceGray")}, 0, false},
		{"no subtype but picture keys", Dict{"Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceGray")}, 0, false},
		{"subtype that is not a name", Dict{"Subtype": Integer(1), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceGray")}, 0, false},
		{"no size", Dict{"Subtype": Name("Image")}, 0, false},
		{"gray 8", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceGray")}, 100 + imageSlack, true},
		{"rgb 8", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceRGB"), "BitsPerComponent": Integer(8)}, 300 + imageSlack, true},
		{"cmyk 8", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceCMYK")}, 400 + imageSlack, true},
		{"mask", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ImageMask": Bool(true)}, 20 + imageSlack, true},
		{"1 bit gray", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceGray"), "BitsPerComponent": Integer(1)}, 20 + imageSlack, true},
		{"array space", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Array{Name("Indexed")}}, 400 + imageSlack, true},
		{"unknown space", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("Pattern")}, 0, false},
		{"bad depth", Dict{"Subtype": Name("Image"), "Width": Integer(10), "Height": Integer(10), "ColorSpace": Name("DeviceGray"), "BitsPerComponent": Integer(99)}, 0, false},
		{"huge", Dict{"Subtype": Name("Image"), "Width": Integer(1 << 30), "Height": Integer(10), "ColorSpace": Name("DeviceGray")}, 0, false},
	}
	for _, c := range cases {
		got, ok := doc.declaredImageBytes(c.d)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: %d,%v want %d,%v", c.name, got, ok, c.want, c.ok)
		}
	}
}
