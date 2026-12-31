package keeper

import (
	"testing"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/ring"
)

func members(names ...string) coord.State {
	s := coord.State{Revision: 100, Members: map[string]string{}}
	for _, n := range names {
		s.Members[n] = n + ":9000"
	}
	return s
}

func held(int) bool { return true }

func TestClaimsOnlyItsShare(t *testing.T) {
	s := members("a", "b")
	claim, leave, drop := plan(s, "a", nil, held)
	want := ring.Owned(ring.Assign([]string{"a", "b"}, canvas.NumChunks), "a")
	if len(claim) != len(want) || len(leave)+len(drop) != 0 {
		t.Fatalf("claim %d of %d, leave %v, drop %v", len(claim), len(want), leave, drop)
	}
	// Chunks somebody else still holds must be left alone until they let go.
	for id := range s.Claims {
		s.Claims[id] = coord.Claim{Node: "b", Epoch: 5}
	}
	if claim, _, _ := plan(s, "a", nil, held); len(claim) != 0 {
		t.Fatal("took chunks that were not free")
	}
	// Our own from before a restart can be taken back at once.
	for id := range s.Claims {
		s.Claims[id].Node = "a"
	}
	if claim, _, _ := plan(s, "a", nil, held); len(claim) != len(want) {
		t.Fatal("did not take back its own chunks")
	}
}

func TestReactsToChange(t *testing.T) {
	s := members("a")
	owned := map[int]uint64{}
	for id := range s.Claims {
		s.Claims[id] = coord.Claim{Node: "a", Epoch: 7}
		owned[id] = 7
	}
	if c, l, d := plan(s, "a", owned, held); len(c)+len(l)+len(d) != 0 {
		t.Fatal("a settled cluster should be left alone")
	}
	s.Members["b"] = "b:9000"
	if _, leave, _ := plan(s, "a", owned, held); len(leave) == 0 || len(leave) == canvas.NumChunks {
		t.Fatalf("gives %d chunks to a new node", len(leave))
	}
	delete(s.Members, "b")
	s.Claims[4] = coord.Claim{Node: "b", Epoch: 50}
	if _, _, drop := plan(s, "a", owned, held); len(drop) != 1 || drop[0] != 4 {
		t.Fatalf("drop = %v", drop)
	}
	owned[4] = 101 // claimed after this state was read
	if _, _, drop := plan(s, "a", owned, held); len(drop) != 0 {
		t.Fatal("acted on out-of-date news")
	}
}
