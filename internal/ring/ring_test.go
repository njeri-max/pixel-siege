package ring

import (
	"slices"
	"testing"
)

var three = []string{"canvas-1", "canvas-2", "canvas-3"}

func TestEveryoneAgreesWhateverTheOrder(t *testing.T) {
	if !slices.Equal(Assign(three, 64), Assign([]string{"canvas-3", "canvas-1", "canvas-2"}, 64)) {
		t.Fatal("order of the node list changed the answer")
	}
}

func TestLoadIsBalanced(t *testing.T) {
	owners := Assign(three, 64)
	total := 0
	for _, n := range three {
		got := len(Owned(owners, n))
		total += got
		t.Logf("%s owns %d chunks", n, got)
		if got > 25 { // 64/3 plus 15%, rounded up
			t.Errorf("%s is overloaded", n)
		}
	}
	if total != 64 {
		t.Fatalf("%d chunks have an owner", total)
	}
}

func TestLosingANodeMovesFewChunks(t *testing.T) {
	moved := func(before, after []string) (n int) {
		for i := range before {
			if before[i] != after[i] {
				n++
			}
		}
		return n
	}
	mod := func(nodes int) []string {
		out := make([]string, 64)
		for i := range out {
			out[i] = three[i%nodes]
		}
		return out
	}
	ring := moved(Assign(three, 64), Assign(three[:2], 64))
	naive := moved(mod(3), mod(2))
	t.Logf("3 to 2 nodes: ring moves %d of 64 chunks, modulo moves %d", ring, naive)
	if ring >= naive || ring > 32 {
		t.Fatalf("ring moved %d chunks", ring)
	}
}

func TestNoNodes(t *testing.T) {
	if got := Assign(nil, 3); !slices.Equal(got, []string{"", "", ""}) {
		t.Fatal(got)
	}
}
