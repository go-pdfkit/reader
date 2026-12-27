package reader

import "testing"

// Where the text stops being readable is where the object's bytes end: nothing
// after it is taken, not even an endobj, and the object is not whole.
func TestObjectEndStopsWhereTheTextCannotBeRead(t *testing.T) {
	l := newLexer([]byte(" ) endobj"), 0, newParseMeter(1<<20, nil))
	if got, whole := objectEnd(&l); got != 2 || whole {
		t.Errorf("the end is %d, whole %v, want 2, false", got, whole)
	}
}
