// Copyright (c) 2026, the go-pdfkit/reader authors
// All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

package reader

import (
	"bytes"
	"compress/flate"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

// A chain one filter over the cap is refused though every filter of it would
// have decoded: the refusal is the cap's, not a filter's failure.
func TestAChainOverTheCapIsRefusedWhoseFiltersAllDecode(t *testing.T) {
	data := []byte("A")
	var chain Array
	for i := 0; i <= maxFilterChain; i++ {
		data = append([]byte(hex.EncodeToString(data)), '>')
		chain = append(chain, Name("ASCIIHexDecode"))
	}
	// Peeled from the outside in, each layer is a hex string ending in '>'.
	if _, _, err := DecodeBudgeted(Dict{"Filter": chain[:maxFilterChain]}, data, nil, DecodeBudget{}); err != nil {
		t.Fatalf("a chain at the cap: %v", err)
	}
	if _, _, err := DecodeBudgeted(Dict{"Filter": chain}, data, nil, DecodeBudget{}); err == nil {
		t.Fatal("a chain over the cap was applied")
	}
}

func deflateRaw(t *testing.T, payload []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := flate.NewWriter(&b, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A bare deflate bomb past the budget ends the search with the budget's error,
// whichever start point met it.
func TestABareDeflateBombEndsTheSearchOverBudget(t *testing.T) {
	bomb := deflateRaw(t, make([]byte, 1<<20))
	for _, lead := range []string{"", "\n", "\r\n", "\n\n\n"} {
		h := &hook{}
		out, err := flateDecodeMeter(append([]byte(lead), bomb...), newMeter(DecodeBudget{Limit: 1000, Charge: h.charge}))
		if !errors.Is(err, ErrOverBudget) || out != nil {
			t.Errorf("lead %q: %d bytes, %v", lead, len(out), err)
		}
		if h.total > 1000 {
			t.Errorf("lead %q: charged %d past the 1000 limit", lead, h.total)
		}
	}
}

// The first start to pass the budget is the last one tried: the others would
// inflate the same bomb again, each charged.
func TestTheSearchDoesNotInflateABombAgainFromAnotherStart(t *testing.T) {
	bomb := flateOf(t, make([]byte, 1<<20)) // zlib-wrapped
	for _, lead := range []string{"", "\n", "\r\n\r\n"} {
		h := &hook{}
		_, err := flateDecodeMeter(append([]byte(lead), bomb...), newMeter(DecodeBudget{Limit: 1000, Charge: h.charge}))
		if !errors.Is(err, ErrOverBudget) {
			t.Fatalf("lead %q: %v", lead, err)
		}
		if h.total > 1000 {
			t.Errorf("lead %q: charged %d, a second start inflated again", lead, h.total)
		}
	}
}

// A cross-reference stream whose filter fails after a good prefix is refused,
// though the prefix alone would have been a usable section.
func TestAnXrefStreamThatFailsMidwayIsRefused(t *testing.T) {
	good := "01 00000037 0000"
	d := &Document{
		buf:  xrefStreamWith("/Size 2 /W [1 4 2] /Index [1 1] /Filter /ASCIIHexDecode", []byte(good+">")),
		xref: map[int]xrefEntry{},
	}
	if err := d.loadXref(); err != nil || d.xref[1].offset != 0x37 {
		t.Fatalf("the control, a clean stream: %v %v", err, d.xref)
	}
	d = &Document{
		buf:  xrefStreamWith("/Size 2 /W [1 4 2] /Index [1 1] /Filter /ASCIIHexDecode", []byte(good+"zz>")),
		xref: map[int]xrefEntry{},
	}
	if err := d.loadXref(); err == nil {
		t.Fatalf("a failed decode was read as a section: %v", d.xref)
	}
}

// within runs f and fails the test, rather than hanging the suite, if it does
// not return in time: a loop that lost its exit would otherwise take the whole
// run with it.
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			// A guard that is gone makes the code after it panic; report that as
			// the failed assertion it is, so one crash does not hide the others.
			if r := recover(); r != nil {
				t.Errorf("panicked: %v", r)
			}
		}()
		f()
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("did not return: a loop lost its exit")
	}
}

type endless struct{ err error }

func (e endless) Read(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// A reader that never ends is stopped by the budget, and one that fails is
// stopped by its failure.
func TestTheMeteredReadStopsOnTheBudgetAndOnAnError(t *testing.T) {
	within(t, func() {
		out, err := readAllMetered(endless{}, limitMeter(100))
		if !errors.Is(err, ErrOverBudget) || out != nil {
			t.Errorf("an endless reader: %d bytes, %v", len(out), err)
		}
	})
	boom := errors.New("boom")
	within(t, func() {
		if _, err := readAllMetered(endless{boom}, limitMeter(100)); !errors.Is(err, boom) {
			t.Errorf("a failing reader: %v", err)
		}
	})
	within(t, func() {
		m := newMeter(DecodeBudget{Limit: 100, Charge: func(int64) error { return errors.New("full") }})
		if _, err := readAllMetered(endless{}, m); !errors.Is(err, ErrOverBudget) {
			t.Errorf("a hook that refuses: %v", err)
		}
	})
	within(t, func() {
		if err := limitMeter(10).grow(-1); !errors.Is(err, ErrOverBudget) {
			t.Errorf("a negative growth: %v", err)
		}
	})
}

// A hook that refuses only the dictionary entry's charge stops the decode there.
func TestAnLZWDictionaryEntryRefusedByTheHookStopsTheDecode(t *testing.T) {
	c := bombs(t)["LZW"]
	var refused int
	dec := DecodeRecoveringBudget(streamDict(c.filter, c.parm), c.raw, nil, DecodeBudget{Limit: 1 << 20, Charge: func(n int64) error {
		if n == 2 {
			refused++
			return errors.New("no room for an entry")
		}
		return nil
	}})
	if refused == 0 || !errors.Is(dec.Cause, ErrOverBudget) {
		t.Fatalf("refused %d times, cause %v", refused, dec.Cause)
	}
	if refused != 1 {
		t.Errorf("the decode went on after the refusal: %d", refused)
	}
}
