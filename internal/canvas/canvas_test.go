package canvas

import (
	"errors"
	"sync"
	"testing"
)

func TestPlaceAndSnapshot(t *testing.T) {
	c := New()
	points := [][2]int{{0, 0}, {127, 128}, {128, 127}, {1023, 1023}, {700, 3}}
	for i, p := range points {
		if _, err := c.Place(p[0], p[1], uint8(i%Teams+1), nil); err != nil {
			t.Fatal(err)
		}
	}
	snap := c.Snapshot()
	for i, p := range points {
		if got := snap[p[1]*Size+p[0]]; got != uint8(i%Teams+1) {
			t.Errorf("pixel %v = %d", p, got)
		}
	}
}

func TestRejectsInvalid(t *testing.T) {
	c := New()
	for _, p := range [][2]int{{-1, 0}, {0, -1}, {Size, 0}, {0, Size}} {
		if _, err := c.Place(p[0], p[1], 1, nil); !errors.Is(err, ErrOutOfBounds) {
			t.Errorf("%v: got %v", p, err)
		}
	}
	for _, team := range []uint8{0, Teams + 1} {
		if _, err := c.Place(0, 0, team, nil); !errors.Is(err, ErrBadTeam) {
			t.Errorf("team %d: got %v", team, err)
		}
	}
}

// Many players fight over one pixel. Commits must arrive in sequence order and
// the last one must match the stored state.
func TestConcurrentWritesAreOrdered(t *testing.T) {
	c := New()
	var last Event
	var wg sync.WaitGroup
	const players, shots = 16, 500
	for p := range players {
		wg.Go(func() {
			for range shots {
				c.Place(5, 5, uint8(p%Teams+1), func(e Event) {
					if e.Seq != last.Seq+1 {
						t.Errorf("seq jumped from %d to %d", last.Seq, e.Seq)
					}
					last = e
				})
			}
		})
	}
	wg.Wait()
	if last.Seq != players*shots {
		t.Fatalf("last seq = %d", last.Seq)
	}
	if got := c.Snapshot()[5*Size+5]; got != last.Team {
		t.Fatalf("stored %d, last commit %d", got, last.Team)
	}
}
