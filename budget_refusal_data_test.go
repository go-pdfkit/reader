package reader

import (
	"errors"
	"testing"
)

// dies returns n zero bytes together with err, as a damaged stream does.
type dies struct {
	n   int
	err error
}

func (d dies) Read(p []byte) (int, error) {
	n := min(d.n, len(p))
	return n, d.err
}

// A stream that dies one byte past the limit is refused as over budget, with no
// data, and not as the error that ended it.
func TestAStreamDyingPastTheLimitIsRefusedWithoutData(t *testing.T) {
	boom := errors.New("boom")
	within(t, func() {
		out, err := readAllMetered(dies{101, boom}, limitMeter(100))
		if out != nil || !errors.Is(err, ErrOverBudget) || errors.Is(err, boom) {
			t.Errorf("past the limit: %d bytes, %v", len(out), err)
		}
	})
}

// The 'z' shorthand grows the output by four bytes, and a refused growth hands
// back no data.
func TestAscii85ZPastTheLimitIsRefusedWithoutData(t *testing.T) {
	within(t, func() {
		out, err := ascii85DecodeMeter([]byte("zz~>"), limitMeter(4))
		if out != nil || !errors.Is(err, ErrOverBudget) {
			t.Errorf("z past the limit: %q, %v", out, err)
		}
	})
}
