package reader

import "testing"

// Where the text stops being readable is where the object's bytes end: nothing
// after it is taken, not even an endobj.
func TestObjectEndStopsWhereTheTextCannotBeRead(t *testing.T) {
	l := newLexer([]byte(" ) endobj"), 0, newParseMeter(1<<20, nil))
	if got := objectEnd(&l); got != 2 {
		t.Errorf("the end is %d, want 2", got)
	}
}
