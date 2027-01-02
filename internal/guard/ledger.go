package guard

import (
	"cmp"
	"context"
	"slices"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/world"
)

// Ledger reads the event log and knows who painted every pixel last. Given a
// vandal, it also knows what each of their pixels would be if they had never come.
type Ledger struct {
	Vandal string // whose pixels to take back; empty if we only want to look
	Since  int64  // and from when on, in Unix milliseconds

	replay world.Replay
	cells  []cell // one for every pixel
}

type cell struct {
	who   string
	team  uint8 // what it is now
	under uint8 // what it was before the vandal
	bad   bool  // the vandal painted it last
}

func (l *Ledger) prepare() {
	if l.cells == nil {
		l.cells = make([]cell, canvas.Size*canvas.Size)
	}
}

func (l *Ledger) read(id int, data []byte) {
	l.prepare()
	s := l.replay.Read(id, data)
	for _, p := range s.Points {
		c := &l.cells[p.Y*canvas.Size+p.X]
		c.who, c.team = s.Player, s.Team
		if s.Item == item.Repair {
			c.who = ""
		}
		if c.bad = c.who != "" && c.who == l.Vandal && s.At >= l.Since; !c.bad {
			c.under = s.Team
		}
	}
}

// Load reads everything that is in the log at this moment.
func (l *Ledger) Load(ctx context.Context, log eventlog.Log) error {
	l.prepare()
	start, end, err := log.Bounds(ctx)
	if err != nil {
		return err
	}
	from, left := map[int]int64{}, int64(0)
	for id := range start {
		from[id] = start[id]
		left += end[id] - start[id]
	}
	if left == 0 {
		return nil
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	f := log.Follow()
	f.Add(from)
	err = f.Run(ctx, func(id int, off int64, data []byte) {
		if off >= end[id] || left == 0 {
			return
		}
		l.read(id, data)
		if left--; left == 0 {
			stop()
		}
	})
	if left == 0 {
		return nil
	}
	return err
}

// Painter is someone with pixels in an area.
type Painter struct {
	ID     string
	Pixels int
}

// Who lists the people behind the pixels in a circle, the biggest painter first.
func (l *Ledger) Who(x, y, r int) (out []Painter) {
	n := map[string]int{}
	for py := max(0, y-r); py <= min(canvas.Size-1, y+r); py++ {
		for px := max(0, x-r); px <= min(canvas.Size-1, x+r); px++ {
			if c := l.cells[py*canvas.Size+px]; c.who != "" && item.Covers(x, y, r, px, py) {
				n[c.who]++
			}
		}
	}
	for id, k := range n {
		out = append(out, Painter{id, k})
	}
	slices.SortFunc(out, func(a, b Painter) int { return cmp.Or(b.Pixels-a.Pixels, cmp.Compare(a.ID, b.ID)) })
	return out
}

// Repair gives some pixels of one chunk back to one team.
type Repair struct {
	Chunk  int
	Team   uint8 // 0 makes them empty again
	Points []canvas.Point
}

// Repairs is what it takes to undo the vandal. Pixels that others have painted over
// since are left alone.
func (l *Ledger) Repairs() (out []Repair) {
	for id := range canvas.NumChunks {
		x0, y0 := canvas.Corner(id)
		var byTeam [canvas.Teams + 1][]canvas.Point
		for y := y0; y < y0+canvas.ChunkSize; y++ {
			for x := x0; x < x0+canvas.ChunkSize; x++ {
				if c := l.cells[y*canvas.Size+x]; c.bad && c.team != c.under {
					byTeam[c.under] = append(byTeam[c.under], canvas.Point{X: x, Y: y})
				}
			}
		}
		for team, points := range byTeam {
			if len(points) > 0 {
				out = append(out, Repair{id, uint8(team), points})
			}
		}
	}
	return out
}
