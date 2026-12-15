package reader

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"
)

// THE STACK ORACLE. A Go stack overflow is a fatal error no recover can catch,
// so a document that recurses once per link of a chain kills the process, and
// the allocation and time oracle cannot see it (it never returns). Each deep
// shape below is opened and driven through the whole API (oracleExercise) in a
// child process whose stack is capped at stackOracleBytes, and the child must
// finish: a refusal is a pass, a crash is a failure naming the shape.
//
// Round 11: a chain of streams whose /Length is the next stream recursed once
// per link (Get -> parseIndirect -> streamLength -> Resolve -> Get), 1.3 KB of
// stack per 76-byte link, fatal at K ~ 7000 under 8 MiB; nothing but d.loading
// (cycles only) was in the way.

// stackOracleBytes is the child's stack cap: far below the 1 GiB default, far
// above what the documented depth bounds (maxParseDepth 256, maxLoadDepth 64,
// maxRefDepth 64) need: the control in the round-11 report shows the shapes
// fail at this cap with the load bound removed and pass with it.
const stackOracleBytes = 2 << 20

// stackLengthChain: k streams, each one's /Length the next stream. With table
// the objects are in a cross-reference table (the stack is used by Get); without
// it the rebuild finds them (repair.go walks every object through Get).
func stackLengthChain(k int, table bool) []byte {
	var f bytes.Buffer
	f.WriteString("%PDF-1.7\n")
	offs := map[int]int{}
	obj := func(n int, body string) {
		offs[n] = f.Len()
		fmt.Fprintf(&f, "%d 0 obj%sendobj\n", n, body)
	}
	obj(1, "<</Type/Catalog/Pages 2 0 R/X 3 0 R>>")
	obj(2, "<</Type/Pages/Kids[]/Count 0>>")
	for i := 0; i < k; i++ {
		obj(3+i, fmt.Sprintf("<</Length %d 0 R>>stream\nx\nendstream ", 4+i))
	}
	if !table {
		f.WriteString("trailer<</Root 1 0 R>>\n")
		return f.Bytes()
	}
	at := f.Len()
	fmt.Fprintf(&f, "xref\n0 %d\n0000000000 65535 f \n", k+3)
	for n := 1; n < k+3; n++ {
		fmt.Fprintf(&f, "%010d 00000 n \n", offs[n])
	}
	fmt.Fprintf(&f, "trailer<</Root 1 0 R/Size %d>>\nstartxref\n%d\n%%%%EOF\n", k+3, at)
	return f.Bytes()
}

// stackShapes are the deep documents, one per way a parser or a walker can be
// made to recurse.
func stackShapes() map[string][]byte {
	const n = 200_000
	const k = 10_000 // 5x what 2 MiB of stack holds at 1.3 KB per link
	wrap := func(obj string) []byte {
		return []byte("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R/X 4 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n3 0 obj<</Type/Page/Parent 2 0 R/Contents 5 0 R>>endobj\n4 0 obj" + obj + "endobj\n5 0 obj<</Length 0>>stream\n\nendstream endobj\ntrailer<</Root 1 0 R>>\n")
	}
	chain := func(head string, line func(i int) string, tail string) []byte {
		var f bytes.Buffer
		f.WriteString(head)
		for i := 0; i < k; i++ {
			f.WriteString(line(i))
		}
		f.WriteString(tail)
		return f.Bytes()
	}
	return map[string][]byte{
		"arrays":                 wrap(strings.Repeat("[", n) + strings.Repeat("]", n)),
		"dicts":                  wrap(strings.Repeat("<</A", n) + " 1" + strings.Repeat(">>", n)),
		"parens":                 wrap(strings.Repeat("(", n) + strings.Repeat(")", n)),
		"open array":             wrap(strings.Repeat("[", n)),
		"length chain (rebuilt)": stackLengthChain(k, false),
		"length chain (table)":   stackLengthChain(k, true),
		"page tree": chain("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 10 0 R>>endobj\n",
			func(i int) string {
				return fmt.Sprintf("%d 0 obj<</Type/Pages/Kids[%d 0 R]/Count 1>>endobj\n", 10+i, 11+i)
			}, fmt.Sprintf("%d 0 obj<</Type/Page>>endobj\ntrailer<</Root 1 0 R>>\n", 10+k)),
		"parent chain": chain("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n3 0 obj<</Type/Page/Parent 10 0 R>>endobj\n",
			func(i int) string {
				return fmt.Sprintf("%d 0 obj<</Type/Pages/Parent %d 0 R>>endobj\n", 10+i, 11+i)
			}, "trailer<</Root 1 0 R>>\n"),
		"reference chain": chain("%PDF-1.7\n1 0 obj<</Type/Catalog/Pages 2 0 R/X 10 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[]/Count 0>>endobj\n",
			func(i int) string { return fmt.Sprintf("%d 0 obj %d 0 R endobj\n", 10+i, 11+i) },
			"trailer<</Root 1 0 R>>\n"),
	}
}

// TestStackOracleChild is the child: it does nothing unless the parent sets
// STACK_ORACLE_SHAPE.
func TestStackOracleChild(t *testing.T) {
	name := os.Getenv("STACK_ORACLE_SHAPE")
	if name == "" {
		t.Skip("child only")
	}
	debug.SetMaxStack(stackOracleBytes)
	file, ok := stackShapes()[name]
	if !ok {
		t.Fatalf("no shape %q", name)
	}
	oracleExercise(file)
	fmt.Println("stack oracle done")
}

func TestStackOracle(t *testing.T) {
	for name := range stackShapes() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run", "^TestStackOracleChild$", "-test.v")
			cmd.Env = append(os.Environ(), "STACK_ORACLE_SHAPE="+name, "GOMEMLIMIT=2GiB")
			out, err := cmd.CombinedOutput()
			s := string(out)
			if err != nil || !strings.Contains(s, "stack oracle done") {
				if len(s) > 1800 {
					s = s[:900] + "\n...\n" + s[len(s)-900:]
				}
				t.Errorf("shape %q did not finish under a %d KiB stack: %v\n%s", name, stackOracleBytes>>10, err, s)
			}
		})
	}
}

// TestLoadDepthRefused is the in-process witness of the cap: a /Length chain
// longer than maxLoadDepth is refused with ErrNestingTooDeep inside Get, and
// the stream still loads through the endstream scan.
func TestLoadDepthRefused(t *testing.T) {
	d, err := Open(stackLengthChain(4*maxLoadDepth, true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Get(Ref{Num: 3}); err != nil {
		t.Fatalf("Get through a long /Length chain: %v", err)
	}
	d.loading = map[int]bool{}
	for i := 0; i < maxLoadDepth; i++ {
		d.loading[1000+i] = true
	}
	if _, err := d.Get(Ref{Num: 3 + 3*maxLoadDepth}); !errors.Is(err, ErrNestingTooDeep) || !errors.Is(err, ErrOverBudget) {
		t.Fatalf("Get at the depth cap = %v, want ErrNestingTooDeep wrapping ErrOverBudget", err)
	}
}
