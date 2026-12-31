package canvas

import (
	"errors"
	"testing"
)

func at(seq uint64, x, y int, team uint8) Event {
	return Event{Chunk: ChunkOf(x, y), Seq: seq, X: x, Y: y, Team: team}
}

func TestApplyAndSnapshot(t *testing.T) {
	c := New()
	points := [][2]int{{0, 0}, {127, 128}, {128, 127}, {1023, 1023}, {700, 3}}
	for i, p := range points {
		c.Apply(at(1, p[0], p[1], uint8(i%Teams+1)), nil)
	}
	snap := c.Snapshot()
	for i, p := range points {
		if got := snap[p[1]*Size+p[0]]; got != uint8(i%Teams+1) {
			t.Errorf("pixel %v = %d", p, got)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, p := range [][2]int{{-1, 0}, {0, -1}, {Size, 0}, {0, Size}} {
		if err := Validate(p[0], p[1], 1); !errors.Is(err, ErrOutOfBounds) {
			t.Errorf("%v: got %v", p, err)
		}
	}
	for _, team := range []uint8{0, Teams + 1} {
		if err := Validate(0, 0, team); !errors.Is(err, ErrBadTeam) {
			t.Errorf("team %d: got %v", team, err)
		}
	}
}

func TestReplayIsIdempotent(t *testing.T) {
	c := New()
	commits := 0
	count := func(Event) { commits++ }
	c.Apply(at(1, 5, 5, 1), count)
	c.Apply(at(2, 5, 5, 2), count)
	c.Apply(at(1, 5, 5, 1), count) // an old event must not undo a newer one
	if got := c.Snapshot()[5*Size+5]; got != 2 || commits != 2 {
		t.Fatalf("pixel %d, commits %d", got, commits)
	}
}

func TestBadEventAdvancesWithoutPainting(t *testing.T) {
	c := New()
	c.Apply(Event{Chunk: 3, Seq: 1}, func(Event) { t.Error("committed a bad event") })
	if c.Seq(3) != 1 {
		t.Fatal("bad event must still advance the chunk")
	}
}

func TestExportRestore(t *testing.T) {
	a, b := New(), New()
	a.Apply(at(9, 200, 300, 3), nil)
	id := ChunkOf(200, 300)
	seq, px := a.Export(id)
	b.Restore(id, seq, px)
	if b.Seq(id) != 9 || b.Snapshot()[300*Size+200] != 3 {
		t.Fatal("restored chunk differs")
	}
}
