// Items from the shop.
//
// Whether a bomb lands is decided while reading the log, like everything else, and
// only from what is in the log. In particular the time comes from the records and
// not from a clock on the wall: otherwise replaying the log tomorrow would find
// every shield expired and give a different canvas.

package world

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/record"
)

var (
	ErrShielded = errors.New("another team has a shield here")
	ErrBadItem  = errors.New("no such item")
)

// remember is how long an order's result is kept, to answer repeated deliveries.
// The shop gives up on an order long before this.
const remember = 24 * time.Hour

// Order is one part of a purchase: its effect on one chunk.
type Order struct {
	ID, Item, Player string
	Chunk, X, Y, R   int
	Team             uint8
	Lasts            time.Duration
	Cells            []byte // only for a repair, which may also make pixels empty again
}

type shield struct {
	X     int   `json:"x"`
	Y     int   `json:"y"`
	R     int   `json:"r"`
	Team  uint8 `json:"team"`
	Until int64 `json:"until"`
}

type result struct {
	Landed bool  `json:"landed"`
	At     int64 `json:"at"`
}

// effects is what a chunk knows besides its pixels. It is saved with them.
type effects struct {
	Clock   int64             `json:"clock"` // time of the latest record; never goes back
	Shields []shield          `json:"shields,omitempty"`
	Orders  map[string]result `json:"orders,omitempty"`
}

func (e *effects) load(data []byte) {
	*e = effects{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, e); err != nil {
			slog.Error("unreadable effects in snapshot", "err", err) // the checksum was right, so this is a bug
		}
	}
	if e.Orders == nil {
		e.Orders = map[string]result{}
	}
}

func (e *effects) save() []byte {
	b, _ := json.Marshal(e) // numbers, strings and booleans only: cannot fail
	return b
}

// tick moves the chunk's clock and forgets what has expired. The time comes from
// whichever node wrote the record, and those clocks differ a little.
func (e *effects) tick(at int64) {
	if at <= e.Clock {
		return
	}
	e.Clock = at
	e.Shields = slices.DeleteFunc(e.Shields, func(s shield) bool { return s.Until <= at })
	maps.DeleteFunc(e.Orders, func(_ string, r result) bool { return r.At < at-remember.Milliseconds() })
}

// blocked reports whether another team's shield covers a pixel.
func (e *effects) blocked(x, y int, team uint8, now int64) bool {
	for _, s := range e.Shields {
		if s.Team != team && s.Until > now && item.Covers(s.X, s.Y, s.R, x, y) {
			return true
		}
	}
	return false
}

// apply works out which pixels a record paints, if any. The record must have
// passed the fence. The error says why a pixel was refused.
func (e *effects) apply(id int, r record.Record) ([]canvas.Point, error) {
	e.tick(r.At)
	if r.Item != "" {
		return e.use(id, r), nil
	}
	if !r.Pixel() || canvas.Validate(r.X, r.Y, r.Team) != nil || canvas.ChunkOf(r.X, r.Y) != id {
		return nil, nil
	}
	// Pixels from before shields existed have no time, and no shields either.
	if e.blocked(r.X, r.Y, r.Team, e.Clock) {
		return nil, ErrShielded
	}
	return []canvas.Point{{X: r.X, Y: r.Y}}, nil
}

// use applies an item record and returns the pixels it paints. The first record of
// an order decides; later ones are repeated deliveries and change nothing. That
// goes for cancelling as well: if the bomb was first it is too late to cancel, and
// if the cancellation was first the bomb will never go off.
func (e *effects) use(id int, r record.Record) (points []canvas.Point) {
	if _, again := e.Orders[r.Order]; again {
		return nil
	}
	x0, y0 := canvas.Corner(id)
	var free []canvas.Point
	covered := 0
	for y := max(y0, r.Y-r.R); y <= min(y0+canvas.ChunkSize-1, r.Y+r.R); y++ {
		for x := max(x0, r.X-r.R); x <= min(x0+canvas.ChunkSize-1, r.X+r.R); x++ {
			if !item.Covers(r.X, r.Y, r.R, x, y) {
				continue
			}
			covered++
			if !e.blocked(x, y, r.Team, e.Clock) {
				free = append(free, canvas.Point{X: x, Y: y})
			}
		}
	}
	landed := false
	switch r.Item {
	case item.Repair:
		if r.Team <= canvas.Teams {
			points = canvas.UnpackCells(id, r.Cells)
		}
		landed = len(points) > 0
	case item.Bomb:
		points, landed = free, len(free) > 0
	case item.Shield:
		// You cannot shield what another team is already shielding.
		if landed = covered > 0 && len(free) == covered; landed {
			e.Shields = append(e.Shields, shield{r.X, r.Y, r.R, r.Team, e.Clock + r.Lasts})
		}
	}
	e.Orders[r.Order] = result{landed, e.Clock}
	return points
}

// Use delivers an order. done learns whether it had an effect. It is safe to call
// again with the same order after an error, however often: it only counts once.
func (w *World) Use(ctx context.Context, o Order, done func(landed bool, err error)) {
	known := o.Item == item.Bomb || o.Item == item.Shield || o.Item == item.Cancel || o.Item == item.Repair
	team := o.Team
	if o.Item == item.Repair && team == 0 {
		team = 1 // only here is "nobody" a fine answer
	}
	if !known || o.ID == "" || o.Chunk < 0 || o.Chunk >= canvas.NumChunks || o.R < 0 || o.R > canvas.ChunkSize ||
		canvas.Validate(o.X, o.Y, team) != nil {
		done(false, ErrBadItem)
		return
	}
	c := &w.chunks[o.Chunk]
	look := func() (result, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.state != ready && c.state != leaving {
			return result{}, false
		}
		r, ok := c.effects.Orders[o.ID]
		return r, ok
	}
	if r, ok := look(); ok {
		done(r.Landed, nil)
		return
	}
	w.append(ctx, o.Chunk, nil, record.Record{X: o.X, Y: o.Y, Team: o.Team, Player: o.Player, Item: o.Item, Order: o.ID,
		R: o.R, Lasts: o.Lasts.Milliseconds(), Cells: o.Cells}, func(_ uint64, err error) {
		if err != nil {
			done(false, err)
			return
		}
		r, ok := look()
		if !ok { // handed over in this very moment; the next owner knows
			done(false, ErrNotOwner)
			return
		}
		done(r.Landed, nil)
	})
}
