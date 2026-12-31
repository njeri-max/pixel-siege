// Package hub fans pixel updates out to every connected player.
package hub

import (
	"context"
	"encoding/binary"
	"sync"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
)

// UpdateSize is the wire size of one pixel update: x, y (uint16 BE) and team.
const UpdateSize = 5

// Message is one WebSocket frame waiting to be sent.
type Message struct {
	Binary bool
	Data   []byte
}

// Client is one player's outbox. The outbox is bounded: a client that cannot
// keep up is disconnected rather than allowed to consume memory without limit.
type Client struct {
	Out  chan Message
	Done chan struct{} // closed when the hub drops the client
	once sync.Once
}

// Send queues a message without blocking and drops the client if it is full.
func (c *Client) Send(m Message) {
	select {
	case c.Out <- m:
	default:
		c.once.Do(func() { close(c.Done) })
	}
}

type Hub struct {
	mu      sync.RWMutex
	clients map[*Client]struct{}

	pmu     sync.Mutex
	pending []byte
}

func New() *Hub { return &Hub{clients: map[*Client]struct{}{}} }

func (h *Hub) Join(buffer int) *Client {
	c := &Client{Out: make(chan Message, buffer), Done: make(chan struct{})}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *Hub) Leave(c *Client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *Hub) Online() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// Publish adds an event to the next batch. It never waits for the network.
func (h *Hub) Publish(e canvas.Event) {
	h.pmu.Lock()
	h.pending = binary.BigEndian.AppendUint16(h.pending, uint16(e.X))
	h.pending = binary.BigEndian.AppendUint16(h.pending, uint16(e.Y))
	h.pending = append(h.pending, e.Team)
	h.pmu.Unlock()
}

func (h *Hub) Broadcast(m Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		c.Send(m)
	}
}

// Flush sends everything published since the last flush as a single frame.
func (h *Hub) Flush() {
	h.pmu.Lock()
	batch := h.pending
	h.pending = nil
	h.pmu.Unlock()
	if len(batch) > 0 {
		h.Broadcast(Message{Binary: true, Data: batch})
	}
}

// Run flushes on an interval until ctx ends. Batching turns "pixels x players"
// small writes per second into "ticks x players" larger ones.
func (h *Hub) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.Flush()
		}
	}
}
