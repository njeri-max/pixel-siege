package world

import (
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/record"
)

// Replay reads the log for its history and serves nobody. It follows the very same
// rules as a World, so it ends up with the very same canvas.
type Replay struct {
	chunks [canvas.NumChunks]struct {
		latest  uint64
		effects effects
	}
}

// Step is what one record did.
type Step struct {
	At     int64 // Unix milliseconds; never goes back within a chunk, 0 if unknown
	Team   uint8
	Item   string
	Player string         // who did it; empty for old pixels and for repairs
	Points []canvas.Point // the pixels it painted
}

// Read takes the next record of a chunk. Every chunk must be read in order, from
// the start.
func (p *Replay) Read(id int, data []byte) Step {
	c := &p.chunks[id]
	if c.effects.Orders == nil {
		c.effects.load(nil)
	}
	r, err := record.Decode(data)
	if err != nil || !r.Counts(c.latest) {
		return Step{At: c.effects.Clock}
	}
	c.latest = max(c.latest, r.Epoch)
	points, _ := c.effects.apply(id, r)
	return Step{At: c.effects.Clock, Team: r.Team, Item: r.Item, Player: r.Player, Points: points}
}
