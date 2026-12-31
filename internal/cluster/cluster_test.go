package cluster

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/njeri-max/pixel-siege/internal/canvas"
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

// serve starts a node on l and returns a function that kills it.
func serve(t *testing.T, l net.Listener, log eventlog.Log, chunks []int) (kill func()) {
	ctx, cancel := context.WithCancel(context.Background())
	w := world.New(log, &snapshot.Memory{}, chunks, nil)
	go w.Run(ctx)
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
	c, err := New(addrs)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { c.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	eventually(t, "all nodes", c.Ready)

	place := func(id int, team uint8) error {
		done := make(chan error, 1)
		c.Place(id%canvas.PerSide*canvas.ChunkSize+1, id/canvas.PerSide*canvas.ChunkSize+2, team,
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
		if err := place(id, 2); err != nil {
			t.Fatal(err)
		}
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
	if _, err := c.Snapshot(ctx); err == nil {
		t.Fatal("a canvas with a hole in it must not look complete")
	}

	// Bring it back: it recovers from the log and the gateway reconnects.
	serve(t, listen(t, addrs["b"]), log, ring.Owned(owners, "b"))
	eventually(t, "node b to return", c.Ready)
	for _, id := range ring.Owned(owners, "b") {
		if err := place(id, 3); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "every chunk repainted", func() bool { return painted(3) })
}

func TestParseNodes(t *testing.T) {
	if got, err := ParseNodes("a=h:1, b=h:2"); err != nil || got["a"] != "h:1" || got["b"] != "h:2" {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "a", "=x", "a=1,a=2", "a=1,"} {
		if _, err := ParseNodes(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
