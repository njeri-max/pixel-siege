// Package cluster makes several canvas nodes look like one canvas.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/ring"
)

// ErrOffline means the pixel's part of the canvas has no working server.
var ErrOffline = errors.New("this part of the canvas is offline, try again")

// Keepalive is how often idle connections are checked. Without it, a node that
// freezes without closing its connection would look alive for many minutes.
const Keepalive = 5 * time.Second

type Cluster struct {
	owners []*node // indexed by chunk
	nodes  []*node
}

// New prepares to talk to nodes, given as name -> address.
func New(addrs map[string]string) (*Cluster, error) {
	var names []string
	for name := range addrs {
		names = append(names, name)
	}
	byName := map[string]*node{}
	c := &Cluster{}
	owners := ring.Assign(names, canvas.NumChunks)
	for name, addr := range addrs {
		conn, err := grpc.NewClient(addr,
			grpc.WithTransportCredentials(insecure.NewCredentials()), // private network only
			grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: Keepalive, Timeout: 3 * time.Second}),
			grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoffConfig, MinConnectTimeout: 2 * time.Second}))
		if err != nil {
			return nil, err
		}
		n := &node{name: name, conn: conn, rpc: pb.NewCanvasClient(conn)}
		for _, id := range ring.Owned(owners, name) {
			n.chunks = append(n.chunks, uint32(id))
		}
		byName[name] = n
		c.nodes = append(c.nodes, n)
	}
	for _, name := range owners {
		c.owners = append(c.owners, byName[name])
	}
	return c, nil
}

// Run keeps a stream open to every node until ctx ends.
func (c *Cluster) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, n := range c.nodes {
		wg.Go(func() { n.run(ctx) })
	}
	wg.Wait()
	for _, n := range c.nodes {
		n.conn.Close()
	}
}

func (c *Cluster) Place(x, y int, team uint8, done func(uint64, error)) {
	if err := canvas.Validate(x, y, team); err != nil {
		done(0, err)
		return
	}
	req := &pb.PlaceRequest{X: uint32(x), Y: uint32(y), Team: uint32(team)}
	c.owners[canvas.ChunkOf(x, y)].place(req, done)
}

// Snapshot asks every node for its chunks at the same time and joins them up.
func (c *Cluster) Snapshot(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := make([]byte, canvas.Size*canvas.Size)
	errs := make([]error, len(c.nodes))
	var wg sync.WaitGroup
	for i, n := range c.nodes {
		wg.Go(func() {
			reply, err := n.rpc.GetChunks(ctx, &pb.GetChunksRequest{Chunks: n.chunks})
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", n.name, err)
				return
			}
			if len(reply.Chunks) != len(n.chunks) {
				errs[i] = fmt.Errorf("%s: sent %d chunks, want %d", n.name, len(reply.Chunks), len(n.chunks))
				return
			}
			for j, ch := range reply.Chunks {
				if ch.Id != n.chunks[j] || len(ch.Pixels) != canvas.ChunkSize*canvas.ChunkSize {
					errs[i] = fmt.Errorf("%s: malformed chunk %d", n.name, ch.Id)
					return
				}
				canvas.Blit(out, int(ch.Id), ch.Pixels) // chunks never overlap
			}
		})
	}
	wg.Wait()
	return out, errors.Join(errs...)
}

// node is the gateway's connection to one canvas node.
type node struct {
	name   string
	chunks []uint32
	conn   *grpc.ClientConn
	rpc    pb.CanvasClient

	sendMu sync.Mutex // serialises Send, which may block while the node is busy

	mu      sync.Mutex
	stream  grpc.BidiStreamingClient[pb.PlaceRequest, pb.PlaceReply] // nil while offline
	pending map[uint64]func(uint64, error)
	nextID  uint64
}

func (n *node) place(req *pb.PlaceRequest, done func(uint64, error)) {
	n.sendMu.Lock()
	defer n.sendMu.Unlock()
	n.mu.Lock()
	stream := n.stream
	if stream == nil {
		n.mu.Unlock()
		done(0, ErrOffline)
		return
	}
	n.nextID++
	req.Id = n.nextID
	n.pending[req.Id] = done
	n.mu.Unlock()
	if stream.Send(req) != nil {
		n.finish(req.Id, 0, ErrOffline)
	}
}

// finish answers a pixel once; later calls for the same id do nothing.
func (n *node) finish(id, seq uint64, err error) {
	n.mu.Lock()
	done := n.pending[id]
	delete(n.pending, id)
	n.mu.Unlock()
	if done != nil {
		done(seq, err)
	}
}

func (n *node) run(ctx context.Context) {
	for wait := minWait; ctx.Err() == nil; {
		began := time.Now()
		err := n.play(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > 5*time.Second {
			wait = minWait // it was working, so this is a new problem
		}
		slog.Warn("canvas node offline", "node", n.name, "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(wait/2 + rand.N(wait/2)): // jitter keeps gateways out of step
		}
		wait = min(wait*2, maxWait)
	}
}

// play opens one stream and matches replies to players until it breaks.
func (n *node) play(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := n.rpc.Play(ctx, grpc.WaitForReady(true))
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.stream, n.pending = stream, map[uint64]func(uint64, error){}
	n.mu.Unlock()
	for {
		var r *pb.PlaceReply
		if r, err = stream.Recv(); err != nil {
			break
		}
		var failed error
		if r.Error != "" {
			failed = errors.New(r.Error)
		}
		n.finish(r.Id, r.Seq, failed)
	}
	// Nobody will answer these now. Some may have been saved, which is fine:
	// they show up when the node comes back and replays the log.
	n.mu.Lock()
	n.stream = nil
	orphans := n.pending
	n.pending = nil
	n.mu.Unlock()
	for _, done := range orphans {
		done(0, ErrOffline)
	}
	return err
}

// Ready reports whether every part of the canvas is online.
func (c *Cluster) Ready() bool {
	for _, n := range c.nodes {
		n.mu.Lock()
		up := n.stream != nil
		n.mu.Unlock()
		if !up {
			return false
		}
	}
	return true
}

// ParseNodes reads "name=host:port,name=host:port".
func ParseNodes(s string) (map[string]string, error) {
	nodes := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		name, addr, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || name == "" || addr == "" || nodes[name] != "" {
			return nil, fmt.Errorf("bad node %q: want name=host:port, each name once", part)
		}
		nodes[name] = addr
	}
	return nodes, nil
}
