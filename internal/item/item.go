// Package item describes what the shop sells.
package item

import (
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
)

const (
	Bomb   = "bomb"   // paints everything around it
	Shield = "shield" // for a while, only its team can paint there
	// Cancel is not for sale. It makes sure that an order which has not arrived
	// yet never will, so that its price can be paid back.
	Cancel = "cancel"
	// Repair is not for sale either. It is how a moderator undoes vandalism: it
	// gives back the pixels it lists, and no shield stops it.
	Repair = "repair"
)

// PixelsPerCoin is how much painting earns one coin.
const PixelsPerCoin = 10

type Info struct {
	Price  int           `json:"price"`
	Radius int           `json:"radius"`
	Lasts  time.Duration `json:"-"`
}

var Catalog = map[string]Info{
	Bomb:   {Price: 15, Radius: 12},
	Shield: {Price: 25, Radius: 20, Lasts: time.Minute},
}

// Covers reports whether a circle covers a pixel.
func Covers(cx, cy, r, x, y int) bool {
	dx, dy := x-cx, y-cy
	return dx*dx+dy*dy <= r*r
}

// Chunks returns the chunks a circle touches. Each has its own owner, so an item
// on a border is delivered in several parts.
func Chunks(cx, cy, r int) (ids []int) {
	for id := range canvas.NumChunks {
		x0, y0 := canvas.Corner(id)
		// the pixel of this chunk that is closest to the centre
		x := min(max(cx, x0), x0+canvas.ChunkSize-1)
		y := min(max(cy, y0), y0+canvas.ChunkSize-1)
		if Covers(cx, cy, r, x, y) {
			ids = append(ids, id)
		}
	}
	return ids
}
