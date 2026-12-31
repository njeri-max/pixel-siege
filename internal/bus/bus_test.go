package bus

import (
	"testing"

	"github.com/njeri-max/pixel-siege/internal/pb"
)

func TestGapsAreNoticed(t *testing.T) {
	var in Inbox
	for i, step := range []struct {
		node, boot string
		n          uint64
		reload     bool
	}{
		{"a", "1", 7, false}, // joining halfway through is fine
		{"a", "1", 8, false},
		{"b", "1", 1, false}, // nodes are counted separately
		{"a", "1", 9, false},
		{"a", "1", 11, true}, // 10 went missing
		{"a", "1", 12, false},
		{"a", "2", 1, false}, // restarted
		{"a", "2", 2, false},
	} {
		if _, got := in.Open(&pb.Batch{Node: step.node, Boot: step.boot, Number: step.n}); got != step.reload {
			t.Errorf("step %d: reload = %v", i, got)
		}
	}
}

func TestUpdatesFromADeposedOwnerAreSkipped(t *testing.T) {
	var in Inbox
	send := func(node string, epoch uint64, data string, resync bool) (string, bool) {
		u, reload := in.Open(&pb.Batch{Node: node, Sections: []*pb.Section{
			{Chunk: 3, Epoch: epoch, Updates: []byte(data), Resync: resync}}, Boot: data})
		return string(u), reload
	}
	if u, r := send("old", 5, "one", false); u != "one" || r {
		t.Fatal(u, r)
	}
	if u, r := send("new", 9, "two", true); u != "two" || !r {
		t.Fatal(u, r)
	}
	if u, _ := send("old", 5, "late", false); u != "" {
		t.Fatalf("a deposed owner reached players: %q", u)
	}
	in.Saw(3, 12)
	if u, _ := send("new", 9, "late", false); u != "" {
		t.Fatal("a claim learned from etcd was ignored")
	}
}
