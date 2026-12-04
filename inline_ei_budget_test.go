package reader

import (
	"bytes"
	"errors"
	"testing"
)

// An inline image whose data holds many EI candidates is tried once per
// candidate, and a trial that produces no output used to cost nothing to the
// budget: K candidates over W bytes were K*W work, none of it charged. The
// input of every trial is charged now.
func eiQuadratic(w, k int) []byte {
	var b bytes.Buffer
	b.WriteString("BI /W 1 /H 1 /CS /G /BPC 8 /F /AHx ID ")
	b.Write(bytes.Repeat([]byte{' '}, w))
	b.Write(bytes.Repeat([]byte(" EI"), k))
	b.WriteString("\n")
	return b.Bytes()
}

func TestInlineEISearchChargesItsInput(t *testing.T) {
	data := eiQuadratic(64<<10, 8<<10)
	var charged int64
	bud := DecodeBudget{Limit: 1 << 20, Charge: func(n int64) error { charged += n; return nil }}
	_, err := OperationsBudget(data, bud)
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("a quadratic EI search was not refused: err=%v", err)
	}
	// The refusal comes as the budget is passed, not after the whole search.
	if charged > 2<<20 {
		t.Fatalf("charged %d bytes for a 1 MiB limit", charged)
	}
}

func TestInlineEISearchOfOrdinaryDataIsNotRefused(t *testing.T) {
	data := []byte("BI /W 2 /H 1 /CS /G /BPC 8 /F /AHx ID 0102> EI\nQ\n")
	bud := DecodeBudget{Limit: 1 << 20}
	if _, err := OperationsBudget(data, bud); err != nil {
		t.Fatal(err)
	}
}
