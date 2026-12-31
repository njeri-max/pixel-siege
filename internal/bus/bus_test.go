package bus

import (
	"testing"

	"github.com/njeri-max/pixel-siege/internal/pb"
)

func TestGaps(t *testing.T) {
	var g Gaps
	for i, step := range []struct {
		node, boot string
		n          uint64
		missed     bool
	}{
		{"a", "1", 7, false}, // joining halfway through is fine
		{"a", "1", 8, false},
		{"b", "1", 1, false}, // nodes are counted separately
		{"a", "1", 9, false},
		{"a", "1", 11, true}, // 10 went missing
		{"a", "1", 12, false},
		{"a", "2", 13, true}, // restarted
		{"a", "2", 14, false},
	} {
		if got := g.Missed(&pb.Batch{Node: step.node, Boot: step.boot, Number: step.n}); got != step.missed {
			t.Errorf("step %d: missed = %v", i, got)
		}
	}
}
