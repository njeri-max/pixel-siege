package cluster

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	canvasnode "github.com/njeri-max/pixel-siege/internal/node"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/ring"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/world"
)

func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

var epoch uint64 // goes up with every node started

// serve starts a node on l and returns a function that kills it.
func serve(t *testing.T, l net.Listener, log eventlog.Log, chunks []int) (kill func()) {
	ctx, cancel := context.WithCancel(context.Background())
	w := world.New(log, &snapshot.Memory{}, world.Hooks{})
	go w.Run(ctx)
	epoch++
	var claims []world.Claim
	for _, id := range chunks {
		claims = append(claims, world.Claim{ID: id, Epoch: epoch})
	}
	if err := w.Own(ctx, claims); err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterCanvasServer(srv, &canvasnode.Server{World: w})
	go srv.Serve(l)
	kill = func() { srv.Stop(); cancel() }
	t.Cleanup(kill)
	return kill
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for", what)
		}
	}
}

func TestClusterActsAsOneCanvas(t *testing.T) {
	names := []string{"a", "b", "c"}
	log := eventlog.NewMemory(canvas.NumChunks)
	owners := ring.Assign(names, canvas.NumChunks)
	addrs, kill := map[string]string{}, map[string]func(){}
	for _, n := range names {
		l := listen(t, "127.0.0.1:0")
		addrs[n] = l.Addr().String()
		kill[n] = serve(t, l, log, ring.Owned(owners, n))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := New(ctx)
	state := coord.State{Members: addrs}
	for id, n := range owners {
		state.Claims[id] = coord.Claim{Node: n, Addr: addrs[n]}
	}
	c.Update(state)
	eventually(t, "all nodes", c.Ready)

	place := func(id int, team uint8) error {
		done := make(chan error, 1)
		c.Place(context.Background(), "tester", id%canvas.PerSide*canvas.ChunkSize+1, id/canvas.PerSide*canvas.ChunkSize+2, team,
			func(_ uint64, err error) { done <- err })
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			return errors.New("no answer")
		}
	}
	painted := func(team uint8) bool {
		px, err := c.Snapshot(ctx)
		if err != nil {
			return false
		}
		for id := range canvas.NumChunks {
			if px[(id/canvas.PerSide*canvas.ChunkSize+2)*canvas.Size+id%canvas.PerSide*canvas.ChunkSize+1] != team {
				return false
			}
		}
		return true
	}
	for id := range canvas.NumChunks {
		eventually(t, "chunk to accept pixels", func() bool { return place(id, 2) == nil })
	}
	eventually(t, "every chunk painted", func() bool { return painted(2) })

	// Lose one node: only its chunks stop working.
	kill["b"]()
	eventually(t, "node b to be noticed", func() bool { return !c.Ready() })
	for id, owner := range owners {
		if err := place(id, 3); (owner == "b") != errors.Is(err, ErrOffline) || (owner != "b" && err != nil) {
			t.Fatalf("chunk %d of %s: %v", id, owner, err)
		}
	}
	if _, err := c.snapshot(ctx); err == nil {
		t.Fatal("a canvas with a hole in it must not look complete")
	}

	// Nobody owns b's chunks for a moment, then a new node d takes them over.
	delete(addrs, "b")
	for _, id := range ring.Owned(owners, "b") {
		state.Claims[id] = coord.Claim{}
	}
	c.Update(state)
	if err := place(ring.Owned(owners, "b")[0], 3); !errors.Is(err, ErrOffline) {
		t.Fatalf("placed on a chunk without an owner: %v", err)
	}
	l := listen(t, "127.0.0.1:0")
	addrs["d"] = l.Addr().String()
	serve(t, l, log, ring.Owned(owners, "b"))
	for _, id := range ring.Owned(owners, "b") {
		state.Claims[id] = coord.Claim{Node: "d", Addr: addrs["d"]}
	}
	c.Update(state)
	eventually(t, "the new node", c.Ready)
	for _, id := range ring.Owned(owners, "b") {
		eventually(t, "the new owner to accept pixels", func() bool { return place(id, 3) == nil })
	}
	eventually(t, "every chunk repainted", func() bool { return painted(3) })
}

// stuck accepts connections and then never reads or answers, like a frozen node.
type stuck struct{ pb.UnimplementedCanvasServer }

func (stuck) Play(s grpc.BidiStreamingServer[pb.PlaceRequest, pb.PlaceReply]) error {
	s.SendHeader(nil)
	<-s.Context().Done()
	return nil
}

func TestFrozenNodeDoesNotHoldPlayersUp(t *testing.T) {
	l := listen(t, "127.0.0.1:0")
	srv := grpc.NewServer()
	pb.RegisterCanvasServer(srv, stuck{})
	go srv.Serve(l)
	defer srv.Stop()
	c := New(t.Context())
	state := coord.State{Members: map[string]string{"a": l.Addr().String()}}
	for id := range state.Claims {
		state.Claims[id] = coord.Claim{Node: "a", Addr: l.Addr().String()}
	}
	c.Update(state)
	eventually(t, "the node", c.Ready)

	const n = 20000 // far more than the network and the queue can hold
	answers := make(chan error, n)
	begin := time.Now()
	for i := range n {
		c.Place(context.Background(), "tester", i%canvas.Size, 0, 1, func(_ uint64, err error) { answers <- err })
	}
	if took := time.Since(begin); took > patience/2 {
		t.Errorf("placing blocked for %v", took)
	}
	for range n {
		select {
		case err := <-answers:
			if !errors.Is(err, ErrOffline) {
				t.Fatalf("err = %v", err)
			}
		case <-time.After(3 * patience):
			t.Fatal("some players never got an answer")
		}
	}

	// By now the node is known to be silent, so nobody waits for it any more.
	c.Place(context.Background(), "tester", 0, 0, 1, func(_ uint64, err error) { answers <- err })
	select {
	case <-answers:
	default:
		t.Fatal("still waiting for a silent node")
	}
}
