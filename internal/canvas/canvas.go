// Package canvas holds the authoritative pixel state of the world.
//
// The world is split into square chunks. A chunk is the unit of locking today
// and becomes the unit of sharding, logging and failover in later milestones.
package canvas

import (
	"errors"
	"sync"
)

const (
	Size      = 1024 // pixels per side of the world
	ChunkSize = 128  // pixels per side of a chunk
	PerSide   = Size / ChunkSize
	NumChunks = PerSide * PerSide
	Teams     = 4 // valid teams are 1..Teams; 0 means unclaimed
)

var (
	ErrOutOfBounds = errors.New("pixel is outside the canvas")
	ErrBadTeam     = errors.New("unknown team")
)

// Event records one accepted pixel. Seq increases by one per chunk, so events
// in the same chunk have a total order; events in different chunks do not.
type Event struct {
	Chunk int
	Seq   uint64
	X, Y  int
	Team  uint8
}

type chunk struct {
	mu  sync.RWMutex
	seq uint64
	px  [ChunkSize * ChunkSize]uint8
}

type Canvas struct {
	chunks [NumChunks]chunk
}

func New() *Canvas { return &Canvas{} }

// ChunkOf maps an in-bounds pixel to its chunk.
func ChunkOf(x, y int) int { return (y/ChunkSize)*PerSide + x/ChunkSize }

func offset(x, y int) int { return (y%ChunkSize)*ChunkSize + x%ChunkSize }

// Place applies a pixel. commit runs while the chunk is still locked, so
// observers receive a chunk's events in exactly the order they were applied.
// It must not block.
func (c *Canvas) Place(x, y int, team uint8, commit func(Event)) (Event, error) {
	if x < 0 || y < 0 || x >= Size || y >= Size {
		return Event{}, ErrOutOfBounds
	}
	if team < 1 || team > Teams {
		return Event{}, ErrBadTeam
	}
	id := ChunkOf(x, y)
	ch := &c.chunks[id]
	ch.mu.Lock()
	defer ch.mu.Unlock()
	ch.seq++
	ch.px[offset(x, y)] = team
	ev := Event{Chunk: id, Seq: ch.seq, X: x, Y: y, Team: team}
	if commit != nil {
		commit(ev)
	}
	return ev, nil
}

// Snapshot copies the world in row-major order, one byte per pixel. Each chunk
// is internally consistent, but chunks are copied at slightly different times.
func (c *Canvas) Snapshot() []byte {
	out := make([]byte, Size*Size)
	for id := range c.chunks {
		ch := &c.chunks[id]
		x0, y0 := (id%PerSide)*ChunkSize, (id/PerSide)*ChunkSize
		ch.mu.RLock()
		for row := 0; row < ChunkSize; row++ {
			copy(out[(y0+row)*Size+x0:], ch.px[row*ChunkSize:(row+1)*ChunkSize])
		}
		ch.mu.RUnlock()
	}
	return out
}
