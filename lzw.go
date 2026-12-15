package reader

import "fmt"

// LZW code points that are not table entries.
const (
	lzwClear = 256
	lzwEOD   = 257
	lzwFirst = 258
	lzwMax   = 4096
)

// lzwDecode expands PDF's variable-code-width LZW.
//
// The standard library's compress/lzw cannot be used here: PDF's /EarlyChange
// parameter defaults to 1, which widens the code one entry before the table
// actually fills, and compress/lzw implements neither that convention nor a
// way to ask for it. Getting this wrong does not fail — it silently produces
// plausible rubbish a few hundred bytes in.
func lzwDecode(data []byte, early bool) ([]byte, error) {
	return lzwDecodeLimit(data, early, maxDecodedSize)
}

// lzwDecodeLimit is lzwDecode refusing to expand past limit bytes. A code of 12
// bits can name a 4095-byte string, so the ratio is about 2500:1 and the check
// is made before each entry is appended, never after the buffer is built.
func lzwDecodeLimit(data []byte, early bool, limit int64) ([]byte, error) {
	return lzwDecodeMeter(data, early, limitMeter(limit))
}

func lzwDecodeMeter(data []byte, early bool, m *meter) ([]byte, error) {
	var table [lzwMax][]byte
	for i := 0; i < 256; i++ {
		table[i] = []byte{byte(i)}
	}
	next := lzwFirst
	width := 9
	bit := 0
	var out, prev []byte
	var held int64 // dictionary bytes charged since the last Clear

	for {
		if bit+width > len(data)*8 {
			// A truncated stream keeps what it managed to say.
			return out, nil
		}
		code := 0
		for k := 0; k < width; k++ {
			code = code<<1 | int(data[(bit+k)/8]>>(7-(bit+k)%8)&1)

		}
		bit += width

		switch code {
		case lzwEOD:
			return out, nil
		case lzwClear:
			// The dictionary is dropped, so its memory counts against the
			// ceiling no more (the hook, which cannot take a charge back, keeps
			// what it was told: the account is conservative).
			m.release(held)
			held = 0
			next, width, prev = lzwFirst, 9, nil
			continue
		}

		var entry []byte
		switch {
		case code < next && table[code] != nil:
			entry = table[code]
		case code == next && prev != nil:
			// The encoder may name the entry it is about to define. This copy is
			// the string the dictionary entry stored below is made of, and is
			// not charged twice; it is at most 4096 bytes and dies next turn.
			entry = append(append([]byte{}, prev...), prev[0])
		default:
			// What the stream did say is kept, with the reason it stopped.
			return out, fmt.Errorf("reader: LZWDecode: code %d is not in the table", code)
		}
		if err := m.grow(int64(len(entry))); err != nil {
			return nil, err
		}
		out = append(out, entry...)

		if prev != nil && next < lzwMax {
			// Each dictionary entry is a copy of up to 4095 bytes: charged before
			// it is made, so a dictionary of 4096 long entries (16 MiB) cannot be
			// built under a budget smaller than that.
			if err := m.scratch(int64(len(prev)) + 1); err != nil {
				return nil, err
			}
			held += int64(len(prev)) + 1
			table[next] = append(append([]byte{}, prev...), entry[0])
			next++
		}
		prev = entry

		// With EarlyChange the width grows one entry sooner. Both conventions
		// are the same comparison against a shifted count.
		count := next
		if early {
			count++
		}
		switch {
		case count >= 2048:
			width = 12
		case count >= 1024:
			width = 11
		case count >= 512:
			width = 10
		default:
			width = 9
		}
	}
}
