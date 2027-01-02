// Package canvas holds the current pixels of the world in memory.
//
// It is a view, not the truth: the event log is the truth, and a canvas can
// always be rebuilt by applying the log in order. The world is split into square
// chunks, and each chunk has its own lock and its own partition in the log.
package canvas

import (
	"encoding/binary"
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

// Event is one pixel read back from the log. Seq is the event's position in its
// chunk's partition plus one, so it is also the next position to read. Events in
// the same chunk have a total order; events in different chunks do not.
type Event struct {
	Chunk int
	Seq   uint64
	X, Y  int
	Team  uint8
	Epoch uint64 // which claim on the chunk it was written under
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

// Corner returns the top left pixel of a chunk.
func Corner(id int) (x, y int) { return (id % PerSide) * ChunkSize, (id / PerSide) * ChunkSize }

func offset(x, y int) int { return (y%ChunkSize)*ChunkSize + x%ChunkSize }

// Validate reports whether a pixel may be written to the log.
func Validate(x, y int, team uint8) error {
	if x < 0 || y < 0 || x >= Size || y >= Size {
		return ErrOutOfBounds
	}
	if team < 1 || team > Teams {
		return ErrBadTeam
	}
	return nil
}

// Apply moves a chunk forward by one event. Events it has already seen are
// ignored, which makes replaying the log safe. An invalid event advances the
// chunk without painting, so one bad record cannot block recovery.
//
// commit runs while the chunk is still locked, so observers receive events in
// exactly the order they were applied. It must not block.
func (c *Canvas) Apply(ev Event, commit func(Event)) {
	ch := &c.chunks[ev.Chunk]
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ev.Seq <= ch.seq {
		return
	}
	ch.seq = ev.Seq
	if Validate(ev.X, ev.Y, ev.Team) != nil || ChunkOf(ev.X, ev.Y) != ev.Chunk {
		return
	}
	ch.px[offset(ev.X, ev.Y)] = ev.Team
	if commit != nil {
		commit(ev)
	}
}

// Point is a position on the canvas.
type Point struct{ X, Y int }

// PackCells writes down pixels of one chunk as 2 bytes each.
func PackCells(points []Point) []byte {
	out := make([]byte, 0, 2*len(points))
	for _, p := range points {
		out = binary.BigEndian.AppendUint16(out, uint16(offset(p.X, p.Y)))
	}
	return out
}

// UnpackCells is the reverse. Anything that is not a pixel of the chunk is skipped.
func UnpackCells(id int, cells []byte) (points []Point) {
	x0, y0 := Corner(id)
	for ; len(cells) >= 2; cells = cells[2:] {
		if i := int(binary.BigEndian.Uint16(cells)); i < ChunkSize*ChunkSize {
			points = append(points, Point{x0 + i%ChunkSize, y0 + i/ChunkSize})
		}
	}
	return points
}

// ApplyMany moves a chunk forward by one event that paints several pixels, all of
// which must be inside it.
func (c *Canvas) ApplyMany(ev Event, points []Point, commit func(Event)) {
	ch := &c.chunks[ev.Chunk]
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ev.Seq <= ch.seq {
		return
	}
	ch.seq = ev.Seq
	for _, p := range points {
		if ch.px[offset(p.X, p.Y)] == ev.Team {
			continue
		}
		ch.px[offset(p.X, p.Y)] = ev.Team
		if commit != nil {
			ev.X, ev.Y = p.X, p.Y
			commit(ev)
		}
	}
}

// Seq returns how far a chunk has got through its log.
func (c *Canvas) Seq(id int) uint64 {
	ch := &c.chunks[id]
	ch.mu.RLock()
	defer ch.mu.RUnlock()
	return ch.seq
}

// Export copies one chunk together with the log position it reflects.
func (c *Canvas) Export(id int) (seq uint64, px []byte) {
	ch := &c.chunks[id]
	ch.mu.RLock()
	defer ch.mu.RUnlock()
	return ch.seq, append([]byte(nil), ch.px[:]...)
}

// Restore replaces one chunk. px must hold ChunkSize*ChunkSize bytes.
func (c *Canvas) Restore(id int, seq uint64, px []byte) {
	ch := &c.chunks[id]
	ch.mu.Lock()
	defer ch.mu.Unlock()
	ch.seq = seq
	copy(ch.px[:], px)
}

// Snapshot copies the world in row-major order, one byte per pixel. Each chunk
// is internally consistent, but chunks are copied at slightly different times.
func (c *Canvas) Snapshot() []byte {
	out := make([]byte, Size*Size)
	for id := range c.chunks {
		ch := &c.chunks[id]
		ch.mu.RLock()
		Blit(out, id, ch.px[:])
		ch.mu.RUnlock()
	}
	return out
}

// Blit copies one chunk's pixels into its place in a full row-major world.
func Blit(world []byte, id int, px []byte) {
	x0, y0 := Corner(id)
	for row := range ChunkSize {
		copy(world[(y0+row)*Size+x0:], px[row*ChunkSize:(row+1)*ChunkSize])
	}
}
