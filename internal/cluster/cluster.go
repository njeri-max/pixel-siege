// Package cluster makes several canvas nodes look like one canvas.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

// ErrOffline means the pixel's part of the canvas has no working server.
var ErrOffline = errors.New("this part of the canvas is offline, try again")

// Keepalive is how often idle connections are checked. Without it, a node that
// freezes without closing its connection would look alive for many minutes.
const Keepalive = 5 * time.Second

// Cluster follows who owns what and sends each pixel to the right node.
type Cluster struct {
	ctx context.Context

	mu     sync.RWMutex
	routes [canvas.NumChunks]*node // nil while nobody owns the chunk
	nodes  map[string]*node        // by address
}

// New returns a cluster with no nodes. Connections close when ctx ends.
func New(ctx context.Context) *Cluster {
	return &Cluster{ctx: ctx, nodes: map[string]*node{}}
}

// Update changes the routes to match what is written in etcd.
func (c *Cluster) Update(s coord.State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	used := map[string]bool{}
	for name, addr := range s.Members { // connect early, before they own anything
		used[addr] = true
		c.connect(name, addr)
	}
	for id, cl := range s.Claims {
		if c.routes[id] = nil; cl.Addr != "" {
			used[cl.Addr] = true
			c.routes[id] = c.connect(cl.Node, cl.Addr)
		}
	}
	for addr, n := range c.nodes {
		if !used[addr] {
			slog.Info("node is gone", "node", n.name)
			n.stop()
			delete(c.nodes, addr)
		}
	}
}

// Dial opens a connection to one of our own services.
func Dial(addr string, more ...grpc.DialOption) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()), // private network only
		// gRPC looks for its settings in DNS as well as the address. We have none
		// there, and on some networks that lookup hangs for seconds.
		grpc.WithDisableServiceConfig(),
		grpc.WithChainUnaryInterceptor(telemetry.Client),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: Keepalive, Timeout: 3 * time.Second}),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoffConfig, MinConnectTimeout: 2 * time.Second}),
	}, more...)...)
}

// connect must be called with mu held. It returns nil if the address is unusable.
func (c *Cluster) connect(name, addr string) *node {
	if n := c.nodes[addr]; n != nil {
		return n
	}
	conn, err := Dial(addr)
	if err != nil {
		slog.Error("bad node address", "node", name, "addr", addr, "err", err)
		return nil
	}
	ctx, stop := context.WithCancel(c.ctx)
	n := &node{name: name, conn: conn, rpc: pb.NewCanvasClient(conn), stop: stop}
	c.nodes[addr] = n
	go func() {
		n.run(ctx)
		conn.Close()
	}()
	return n
}

func (c *Cluster) Place(ctx context.Context, player string, x, y int, team uint8, done func(uint64, error)) {
	if err := canvas.Validate(x, y, team); err != nil {
		done(0, err)
		return
	}
	req := &pb.PlaceRequest{X: uint32(x), Y: uint32(y), Team: uint32(team), Player: player, Trace: telemetry.Pack(ctx)}
	c.mu.RLock()
	n := c.routes[canvas.ChunkOf(x, y)]
	c.mu.RUnlock()
	if n == nil {
		done(0, ErrOffline)
		return
	}
	n.place(req, done)
}

// Use delivers a purchase to the owner of its chunk. An error means we do not know
// what happened, and the thing to do is to try again.
func (c *Cluster) Use(ctx context.Context, req *pb.UseRequest) (landed bool, err error) {
	if req.Chunk >= canvas.NumChunks {
		return false, fmt.Errorf("no chunk %d", req.Chunk)
	}
	c.mu.RLock()
	n := c.routes[req.Chunk]
	c.mu.RUnlock()
	if n == nil {
		return false, ErrOffline
	}
	reply, err := n.rpc.Use(ctx, req)
	return reply.GetLanded(), err
}

// Snapshot asks every owner for its chunks at the same time and joins them up.
// Chunks change hands in a fraction of a second, so it retries for a moment.
func (c *Cluster) Snapshot(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for {
		px, err := c.snapshot(ctx)
		if err == nil {
			return px, nil
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (c *Cluster) snapshot(ctx context.Context) ([]byte, error) {
	owned := map[*node][]uint32{}
	c.mu.RLock()
	for id, n := range c.routes {
		if n == nil {
			c.mu.RUnlock()
			return nil, fmt.Errorf("chunk %d has no owner", id)
		}
		owned[n] = append(owned[n], uint32(id))
	}
	c.mu.RUnlock()

	out := make([]byte, canvas.Size*canvas.Size)
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for n, chunks := range owned {
		wg.Go(func() {
			if err := n.fetch(ctx, chunks, out); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", n.name, err))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return out, errors.Join(errs...)
}

// fetch copies chunks from a node into world. Chunks never overlap, so several
// nodes can be copied at once.
func (n *node) fetch(ctx context.Context, chunks []uint32, world []byte) error {
	reply, err := n.rpc.GetChunks(ctx, &pb.GetChunksRequest{Chunks: chunks})
	if err != nil {
		return err
	}
	if len(reply.Chunks) != len(chunks) {
		return fmt.Errorf("sent %d chunks, want %d", len(reply.Chunks), len(chunks))
	}
	for i, ch := range reply.Chunks {
		if ch.Id != chunks[i] || len(ch.Pixels) != canvas.ChunkSize*canvas.ChunkSize {
			return fmt.Errorf("malformed chunk %d", ch.Id)
		}
		canvas.Blit(world, int(ch.Id), ch.Pixels)
	}
	return nil
}

// node is the gateway's connection to one canvas node.
type node struct {
	name string
	conn *grpc.ClientConn
	rpc  pb.CanvasClient
	stop func()

	mu      sync.Mutex
	out     chan *pb.PlaceRequest // nil while offline
	pending map[uint64]waiting
	nextID  uint64
	// silent is set when a node leaves pixels unanswered and says nothing else
	// either. New pixels are then refused at once, until it speaks again. It will
	// if it recovers, as it still has the earlier pixels to answer.
	silent  bool
	replied time.Time
}

type waiting struct {
	done  func(uint64, error)
	since time.Time
}

const (
	// patience is how long a player waits for one pixel. A frozen node never
	// says no, and without a limit it would tie up everyone who touches its part
	// of the canvas. The pixel may still have been saved, and then it appears.
	patience = time.Second
	// queueSize is how many pixels may wait to be sent to one node. When it is
	// full, new ones are refused at once: a quick no beats a long wait.
	queueSize = 4096
)

// place never blocks, whatever state the node is in.
func (n *node) place(req *pb.PlaceRequest, done func(uint64, error)) {
	n.mu.Lock()
	if n.silent {
		n.mu.Unlock()
		done(0, ErrOffline)
		return
	}
	n.nextID++
	req.Id = n.nextID
	select {
	case n.out <- req: // sending on a nil channel is never ready
		n.pending[req.Id] = waiting{done, time.Now()}
		n.mu.Unlock()
	default:
		n.mu.Unlock()
		done(0, ErrOffline)
	}
}

// finish answers a pixel once; later calls for the same id do nothing.
func (n *node) finish(id, seq uint64, err error) {
	n.mu.Lock()
	w, ok := n.pending[id]
	delete(n.pending, id)
	n.mu.Unlock()
	if ok {
		w.done(seq, err)
	}
}

// giveUp answers every pixel that has waited since before a moment.
func (n *node) giveUp(before time.Time) {
	n.mu.Lock()
	var late []waiting
	for id, w := range n.pending {
		if w.since.Before(before) {
			late = append(late, w)
			delete(n.pending, id)
		}
	}
	if len(late) > 0 && n.replied.Before(before) && !n.silent {
		n.silent = true
		slog.Warn("canvas node is not answering", "node", n.name)
	}
	n.mu.Unlock()
	for _, w := range late {
		w.done(0, ErrOffline)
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
	out := make(chan *pb.PlaceRequest, queueSize)
	n.mu.Lock()
	n.out, n.pending, n.silent, n.replied = out, map[uint64]waiting{}, false, time.Now()
	n.mu.Unlock()
	go func() { // the only sender on this stream
		for {
			select {
			case <-ctx.Done():
				return
			case req := <-out:
				if stream.Send(req) != nil {
					return // Recv below fails as well
				}
			}
		}
	}()
	go func() {
		t := time.NewTicker(patience / 10)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				n.giveUp(time.Now().Add(-patience))
			}
		}
	}()
	for {
		var r *pb.PlaceReply
		if r, err = stream.Recv(); err != nil {
			break
		}
		n.mu.Lock()
		n.silent, n.replied = false, time.Now()
		n.mu.Unlock()
		var failed error
		if r.Error != "" {
			failed = errors.New(r.Error)
		}
		n.finish(r.Id, r.Seq, failed)
	}
	// Nobody will answer these now. Some may have been saved, which is fine:
	// they show up when the next owner replays the log.
	n.mu.Lock()
	n.out = nil
	n.mu.Unlock()
	n.giveUp(time.Now().Add(time.Hour))
	return err
}

// Owners returns the name of the node that looks after each chunk.
func (c *Cluster) Owners() (names [canvas.NumChunks]string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for id, n := range c.routes {
		if n != nil {
			names[id] = n.name
		}
	}
	return names
}

// Ready reports whether every part of the canvas has an owner we can reach.
func (c *Cluster) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, n := range c.routes {
		if n == nil || !n.up() {
			return false
		}
	}
	return true
}

func (n *node) up() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.out != nil
}
