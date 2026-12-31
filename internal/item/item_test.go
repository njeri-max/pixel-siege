package item

import (
	"slices"
	"testing"

	"github.com/njeri-max/pixel-siege/internal/canvas"
)

func TestChunksAreExactlyTheOnesTouched(t *testing.T) {
	for _, c := range [][3]int{{64, 64, 12}, {128, 128, 12}, {0, 0, 20}, {1023, 500, 20}, {120, 60, 12}, {115, 60, 12}, {119, 119, 12}} {
		touched := map[int]bool{}
		for y := range canvas.Size {
			for x := range canvas.Size {
				if Covers(c[0], c[1], c[2], x, y) {
					touched[canvas.ChunkOf(x, y)] = true
				}
			}
		}
		got := Chunks(c[0], c[1], c[2])
		if len(got) != len(touched) || slices.ContainsFunc(got, func(id int) bool { return !touched[id] }) {
			t.Errorf("%v: got %v, want %v", c, got, touched)
		}
	}
}
