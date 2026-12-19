package reader

import (
	"errors"
	"fmt"
)

// DefaultDecodeLimit is the most one filter of a chain may produce when the
// caller names no budget: 64 MiB.
//
// Why this number. The package used to default to 1 GiB, and that default was
// the root of four review rounds: any consumer (a font loader, a text
// extractor, a renderer) that forgot to pass its own limit was unbounded for
// practical purposes, one call site away from the last fix. 64 MiB holds a
// 8192 x 8192 eight-bit image (64 MiB exactly), far more than any content
// stream, font program or CMap a real file carries, and is small enough that a
// forgotten limit costs a bounded amount. A caller with a larger legitimate
// stream says so, explicitly, through [DecodeBudget.Limit]. Changing the
// default is a breaking change, made in a MINOR release below v1.
const DefaultDecodeLimit int64 = 64 << 20

// hardDecodeLimit is the ceiling no budget may raise: 1 GiB, the old default.
const hardDecodeLimit int64 = 1 << 30

// maxFilterChain is the longest /Filter chain a stream may name. ISO 32000-1
// 7.4.1 sets no bound, but real producers use one to three filters (for example
// ASCII85 over Flate, or Flate over DCT), and every extra stage is another
// buffer of up to the whole budget held at once. Eight is more than twice
// anything seen in practice and bounds the chain a hostile file can stack.
const maxFilterChain = 8

// ErrOverBudget is wrapped by every error a filter returns because its output
// would pass the decoded-size budget, or because the charge hook refused. A
// caller can tell "over budget" from "damaged" with errors.Is.
var ErrOverBudget = errors.New("reader: decode budget exceeded")

// A DecodeBudget bounds what the filters of one stream may produce.
//
// There is no unlimited budget: a zero field means the default for that field,
// never "no bound". The zero DecodeBudget therefore is the default limit with no
// hook, and a Limit-only budget has no hook. A scanner made by
// [Document.ContentScanner] stays bound to the document's delivery ceiling and
// limit whatever it is given ([ContentScanner.SetDecodeBudget] can narrow the
// limit and replace the hook, not shed them). Every byte any filter stage
// produces is charged to the document's ceiling, whether the chain succeeds, is
// refused or fails.
type DecodeBudget struct {
	// Limit is the most bytes any one filter of a chain may produce. Zero (or a
	// negative value) means [DefaultDecodeLimit]; a value above 1 GiB means 1 GiB.
	Limit int64

	// Charge, when set, is called IN FLIGHT, before each growth of a filter's
	// output is made, with the number of bytes about to be produced. Returning an
	// error refuses the growth: the filter stops there, and the error wraps both
	// [ErrOverBudget] and the hook's own error. The total passed to Charge never
	// exceeds what the filters actually produced.
	Charge func(n int64) error

	// produced, when set, is the running total of every byte any filter stage
	// produced under this budget, whatever the outcome of the chain. It is how
	// the document charges the WORK a chain did, not only what it delivered.
	produced *int64
}

func (b DecodeBudget) limit() int64 {
	switch {
	case b.Limit < 1:
		return DefaultDecodeLimit
	case b.Limit > hardDecodeLimit:
		return hardDecodeLimit
	}
	return b.Limit
}

// meter is the budget as one filter sees it: a ceiling and a running count of
// what this filter has produced so far.
type meter struct {
	limit  int64
	charge func(int64) error
	out    int64 // bytes of output produced
	aux    int64 // bytes of working memory held

	produced *int64 // the budget's tally of every stage's output, or nil
}

func newMeter(b DecodeBudget) *meter {
	return &meter{limit: b.limit(), charge: b.Charge, produced: b.produced}
}

// limitMeter is a meter with a ceiling and no hook (the old *Limit entry points).
func limitMeter(limit int64) *meter { return &meter{limit: limit} }

// reset starts counting a new filter's output.
func (m *meter) reset() { m.out, m.aux = 0, 0 }

// room is how many more bytes this filter may produce.
func (m *meter) room() int64 { return m.limit - m.out }

// grow accounts for n more bytes of output, before they are made.
func (m *meter) grow(n int64) error {
	if err := m.take(n, m.out+n > m.limit); err != nil {
		return err
	}
	m.out += n
	if m.produced != nil {
		*m.produced += n
	}
	return nil
}

// scratch accounts for n bytes a filter holds while it works (the LZW
// dictionary, the predictor's two rows) before they are allocated. They go
// through the same hook as the output, so a filter cannot hide memory in its
// working set, and are bounded by twice the ceiling: a dictionary or a pair of
// rows is about as large as what it helps to produce, so a result of exactly
// the limit stays possible, while working memory can never run away from it.
func (m *meter) scratch(n int64) error {
	if err := m.take(n, m.aux+n > 2*m.limit); err != nil {
		return err
	}
	m.aux += n
	return nil
}

// release stops counting n bytes of working memory that were dropped.
func (m *meter) release(n int64) { m.aux -= n }

func (m *meter) take(n int64, over bool) error {
	if n < 0 || over {
		return errDecodedLimit(m.limit)
	}
	if m.charge != nil && n > 0 {
		if err := m.charge(n); err != nil {
			return fmt.Errorf("%w: %w", ErrOverBudget, err)
		}
	}
	return nil
}

// errDecodedLimit is the one error every filter returns when its output would
// pass the budget. It is raised IN FLIGHT, before the bytes that would pass the
// budget are made, and never with a prefix.
func errDecodedLimit(limit int64) error {
	return fmt.Errorf("reader: decoded stream exceeds %d bytes: %w", limit, ErrOverBudget)
}

// SetDecodeBudget sets the budget every decode made through this document
// uses: [Document.DecodeStream], the page-content accessors, and every filter
// they run. Call it before decoding; it is not safe to change concurrently.
func (d *Document) SetDecodeBudget(b DecodeBudget) {
	if d.acct != nil {
		// The document's account follows the budget: what it has used stays
		// used, its ceiling and its hook are the new budget's.
		d.acct.left += d.allowance(b) - d.allowance(d.budget)
		d.acct.charge = b.Charge
	}
	d.budget = b
}

// DecodeBudget returns the budget the document decodes under.
func (d *Document) DecodeBudget() DecodeBudget { return d.budget }

// An OpenOption configures [OpenWithOptions].
type OpenOption func(*openConfig)

type openConfig struct {
	password string
	budget   DecodeBudget
}

// WithPassword sets the password to try.
func WithPassword(p string) OpenOption { return func(c *openConfig) { c.password = p } }

// WithDecodeBudget sets the document's decode budget from the start, so that
// even the decoding Open itself does (cross-reference and object streams) is
// charged to it.
func WithDecodeBudget(b DecodeBudget) OpenOption { return func(c *openConfig) { c.budget = b } }

// OpenWithOptions is [Open] with options.
func OpenWithOptions(b []byte, opts ...OpenOption) (*Document, error) {
	var c openConfig
	for _, o := range opts {
		o(&c)
	}
	return openDoc(b, c)
}
