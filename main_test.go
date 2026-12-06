// Copyright (c) 2026, the go-pdfkit/reader authors
// All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

package reader

import (
	"flag"
	"os"
	"testing"
	"time"
)

// suiteDeadline is far past what the suite takes (seconds). A decode loop that
// lost its exit, as a broken budget check makes it, would otherwise hold the run
// until go test's own ten minutes; it ends in a panic that names the cause.
const suiteDeadline = 2 * time.Minute

func TestMain(m *testing.M) {
	// A fuzzing run is long on purpose and is bounded by its own -fuzztime.
	if f := flag.Lookup("test.fuzz"); f == nil || f.Value.String() == "" {
		time.AfterFunc(suiteDeadline, func() {
			panic("reader tests: no end in two minutes, a loop lost its exit")
		})
	}
	os.Exit(m.Run())
}
