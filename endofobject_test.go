package reader

import "testing"

// Where the text stops being readable is where the object's bytes end: nothing
// after it is taken, not even an endobj, and the object is not whole.
func TestObjectEndStopsWhereTheTextCannotBeRead(t *testing.T) {
	l := newLexer([]byte(" ) endobj"), 0, newParseMeter(1<<20, nil))
	var stopped error
	if got := objectEnd(&l, &stopped); got != 2 || stopped == nil {
		t.Errorf("the end is %d, stopped %v, want 2 and why", got, stopped)
	}
}
