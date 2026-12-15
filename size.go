package reader

// Size reports how many bytes of file the document was read from: the unit an
// output budget is scaled by (see [Writer.SetBudget]).
func (d *Document) Size() int { return len(d.buf) }
