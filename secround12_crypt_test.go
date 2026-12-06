package reader

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// r12Encrypted builds a file whose /Encrypt declares the legacy handler with
// the given /V, /R and /Length.
func r12Encrypted(v, rev, length int) []byte {
	o := strings.Repeat("A", 32)
	return []byte(fmt.Sprintf("%%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"+
		"3 0 obj<</Filter/Standard/V %d/R %d/Length %d/O(%s)/U(%s)/P -1>>endobj\n"+
		"trailer<</Root 1 0 R/Encrypt 3 0 R/ID[(0123456789abcdef)(0123456789abcdef)]>>\n", v, rev, length, o, o))
}

// A /Length the MD5 digest cannot supply (136 bits, 256 bits) used to slice
// the 16-byte digest out of range and panic in Open (round 12, R12-A).
func TestR12LegacyKeyLength(t *testing.T) {
	for _, c := range []struct{ v, rev, length int }{
		{2, 3, 128}, {2, 3, 136}, {2, 3, 256}, {4, 4, 256}, {1, 2, 256},
		{2, 3, -8}, {2, 3, 0}, {2, 3, 1 << 40}, {2, 3, 41},
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("V=%d R=%d Length=%d: PANIC %v", c.v, c.rev, c.length, r)
				}
			}()
			_, _ = Open(r12Encrypted(c.v, c.rev, c.length))
		}()
	}
}

// The key length is bounded where it is used, whatever the caller derived.
func TestR12LegacyKeyBytesIsWithinTheDigest(t *testing.T) {
	for _, c := range []struct{ in, want int }{{-1, 5}, {0, 5}, {5, 5}, {16, 16}, {17, 16}, {32, 16}} {
		if got := legacyKeyBytes(c.in); got != c.want {
			t.Errorf("legacyKeyBytes(%d) = %d, want %d", c.in, got, c.want)
		}
	}
	pad := padPassword(nil)
	owner := []byte(strings.Repeat("O", 32))
	for _, n := range []int{-3, 0, 32, 1 << 20} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("n=%d: PANIC %v", n, r)
				}
			}()
			if k := legacyFileKey(pad, owner, nil, -1, n, 3, true); len(k) < 5 || len(k) > 16 {
				t.Errorf("n=%d: key of %d bytes", n, len(k))
			}
			userFromOwner(nil, owner, n, 3)
			userFromOwner(nil, owner, n, 2)
		}()
	}
}

// Open must never panic on an /Encrypt dictionary, whatever its entries hold.
func FuzzOpenEncrypted(f *testing.F) {
	for _, c := range [][3]int{{2, 3, 128}, {2, 3, 136}, {4, 4, 256}, {1, 2, 40}, {5, 5, 256}, {5, 6, 256}, {4, 4, -8}} {
		f.Add(c[0], c[1], c[2], strings.Repeat("A", 32), strings.Repeat("B", 48))
	}
	f.Add(2, 3, 128, "", "")
	f.Add(6, 6, 256, strings.Repeat("A", 127), strings.Repeat("B", 47))
	f.Fuzz(func(t *testing.T, v, rev, length int, owner, user string) {
		if strings.ContainsAny(owner+user, "()\\\r") {
			return
		}
		b := []byte(fmt.Sprintf("%%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n"+
			"3 0 obj<</Filter/Standard/V %d/R %d/Length %d/O(%s)/U(%s)/P -1/CF<</StdCF<</CFM/AESV2>>>>/StmF/StdCF/StrF/StdCF>>endobj\n"+
			"trailer<</Root 1 0 R/Encrypt 3 0 R/ID[(0123456789abcdef)(0123456789abcdef)]>>\n", v, rev, length, owner, user))
		_, _ = Open(b)
		_, _ = OpenWithPassword(b, "x")
	})
}

// r12SigFields: n signature fields, each with a DIRECT /V dictionary whose
// /ByteRange is one shared indirect array of a integers.
func r12SigFields(n, a int) []byte {
	return []byte("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R/AcroForm<</Fields 8 0 R>>>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n" +
		"8 0 obj[" + strings.Repeat("<</FT/Sig/V<</ByteRange 9 0 R>>>>", n) + "]endobj\n9 0 obj[" +
		strings.Repeat("0 ", a) + "]endobj\ntrailer<</Root 1 0 R>>\n")
}

// A /ByteRange of any length but four is refused before it is copied, so a
// shared array named by many fields retains nothing per field (R12-B).
func TestR12SignatureByteRangeIsNotCopiedPerField(t *testing.T) {
	d, err := Open(r12SigFields(500, 10_000))
	if err != nil {
		t.Fatal(err)
	}
	sigs, err := d.Signatures()
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range sigs {
		if s.ByteRange != nil || !errors.Is(s.Err, ErrByteRange) {
			t.Fatalf("signature %d: ByteRange %d entries, err %v", i, len(s.ByteRange), s.Err)
		}
	}
}
