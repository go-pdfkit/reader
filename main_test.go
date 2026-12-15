// Copyright (c) 2026, the go-pdfkit/reader authors
// All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

package reader

import (
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"testing"
	"time"
)

// suiteDeadline is what the suite is given on a machine as fast as the one the
// reference below was measured on: four times its 31 s. A decode loop that lost
// its exit, as a broken budget check makes it, would otherwise hold the run until
// go test's own ten minutes; it ends in a panic that names the cause.
const suiteDeadline = 2 * time.Minute

// calibrationReference is how long calibrate() takes natively (measured on the
// development machine, amd64 and arm64 alike within 2x).
const calibrationReference = 40 * time.Millisecond

// calibrate runs a fixed amount of the work the suite is made of (allocation,
// map and slice growth, byte scanning) and returns how many times slower this
// run is than calibrationReference. Under an instruction-set emulator (the
// riscv64, loong64, ppc64le and s390x lanes run under qemu-user) the same suite
// takes ten times as long, and a fixed two minutes then reports a healthy suite
// as hung (go-pdfkit/reader#82: it panicked at 120.1 s, no test slow in itself).
// The factor is never below 1, so a noisy fast machine keeps the full two
// minutes, and a real hang is still caught: the deadline stays a multiple of the
// measured speed, and go test's own timeout bounds it from above.
//
// One sample is at the mercy of a scheduling hiccup (a pause read as a slow
// machine stretches every wall bound), so calibrate takes the MINIMUM of
// calibrationSamples runs, and caps the factor at maxSlowdown (an emulator is
// about 10x; a larger reading is noise, and an uncapped factor would let a real
// hang or a real regression hide behind it). TestMain logs both the raw and
// the capped factor.
const (
	calibrationSamples = 5
	maxSlowdown        = 20.0
)

func calibrate() (slowdown float64, d time.Duration) {
	d = calibrateOnce()
	for i := 1; i < calibrationSamples; i++ {
		if s := calibrateOnce(); s < d {
			d = s
		}
	}
	slowdown = float64(d) / float64(calibrationReference)
	if slowdown < 1 {
		slowdown = 1
	}
	if slowdown > maxSlowdown {
		slowdown = maxSlowdown
	}
	return slowdown, d
}

func calibrateOnce() time.Duration {
	start := time.Now()
	sum := 0
	for r := 0; r < 20; r++ {
		m := make(map[int][]byte)
		for i := 0; i < 5000; i++ {
			m[i] = make([]byte, 64+i%64)
			sum += len(m[i])
		}
		b := make([]byte, 0)
		for i := 0; i < 50000; i++ {
			b = append(b, byte(i))
			if b[len(b)-1] == '(' {
				sum++
			}
		}
		sum += len(b)
	}
	d := time.Since(start)
	if sum == 0 {
		panic("unreachable")
	}
	return d
}

// suiteSlowdown is calibrate()'s factor for this run; the oracle scales its
// wall-time bound (never its allocation bound) by it.
var suiteSlowdown = 1.0

func TestMain(m *testing.M) {
	// ⛔ The flags are read HERE, so they must be parsed here: Lookup on an
	// unparsed set sees every value empty, and the watchdog then killed each
	// -fuzz run at two minutes (round 14).
	flag.Parse()
	// A fuzzing run is long on purpose and is bounded by its own -fuzztime.
	if f := flag.Lookup("test.fuzz"); f == nil || f.Value.String() == "" {
		slow, took := calibrate()
		suiteSlowdown = slow
		limit := time.Duration(float64(suiteDeadline) * slow)
		// Printed on purpose: a deadline that moved must be visible in the log.
		fmt.Fprintf(os.Stderr, "reader tests: calibration %v (raw %.1fx the reference, used %.1fx, cap %.0fx), watchdog %v\n", took, float64(took)/float64(calibrationReference), slow, maxSlowdown, limit.Round(time.Second))
		// All goroutines, so that the panic names the test that is stuck.
		debug.SetTraceback("all")
		time.AfterFunc(limit, func() {
			panic(fmt.Sprintf("reader tests: no end in %v (%.1fx calibrated), a loop lost its exit", limit.Round(time.Second), slow))
		})
	}
	os.Exit(m.Run())
}
