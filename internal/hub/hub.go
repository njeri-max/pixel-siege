// Package hub fans pixel updates out to every connected player.
package hub

import (
	"encoding/binary"
	"sync"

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
		c.drop()
	}
}

func (c *Client) drop() { c.once.Do(func() { close(c.Done) }) }

// Batch collects pixel updates so they can be sent together. Batching turns
// "pixels x players" small writes a second into "ticks x players" larger ones.
type Batch struct {
	mu  sync.Mutex
	buf []byte
}

// Add queues an update. It never waits for the network.
func (b *Batch) Add(e canvas.Event) {
	b.mu.Lock()
	b.buf = binary.BigEndian.AppendUint16(b.buf, uint16(e.X))
	b.buf = binary.BigEndian.AppendUint16(b.buf, uint16(e.Y))
	b.buf = append(b.buf, e.Team)
	b.mu.Unlock()
}

// Take returns everything added since the last call, or nil.
func (b *Batch) Take() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.buf
	b.buf = nil
	return out
}

type Hub struct {
	mu      sync.RWMutex
	clients map[*Client]struct{}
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

func (h *Hub) Broadcast(m Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		c.Send(m)
	}
}

// DropAll disconnects everyone. Their browsers rejoin with a fresh canvas, which
// is how players recover after this server has missed an update.
func (h *Hub) DropAll() {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		c.drop()
	}
}
