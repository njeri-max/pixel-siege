// Package historian looks back at the war. It turns the event log into a timelapse
// and tells the story of what is going on.
package historian

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/binary"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/world"
)

const (
	Side      = 256 // pixels per side of the film, so it shows 1 in 16 of the real ones
	step      = canvas.Size / Side
	maxFrames = 300
	firstSlot = int64(10_000) // milliseconds per frame, until there are too many
	same      = 255           // this pixel did not change
)

// frame holds what changed during one slot of time.
type frame struct {
	at    int64 // when the slot began, in Unix milliseconds
	cells []uint8
}

// Film is the history of the canvas in at most maxFrames frames. When there are more,
// frames are joined in pairs, so memory stays the same however long the war lasts.
// Time when nobody painted takes up no frames.
//
// The chunks of the log are read side by side and not in order of time. That is
// fine, because a pixel belongs to one chunk: whichever chunk is read first, every
// pixel sees its own changes in the right order.
type Film struct {
	Log eventlog.Log

	mu     sync.Mutex
	replay world.Replay
	slot   int64
	frames []*frame // by time
	ready  bool
	left   int64 // records to go until we have caught up

	now     [Side * Side]uint8
	held    [canvas.Teams + 1]int // film pixels per team
	painted int                   // since the last Facts, like the rest
	bombs   int
	before  [canvas.Teams + 1]int

	body    []byte // what the browser gets
	made    time.Time
	changed bool
}

// Run reads the log until ctx ends. It always starts from the beginning: the film
// is only a view, and making it again is quick.
func (f *Film) Run(ctx context.Context) error {
	start, end, err := f.Log.Bounds(ctx)
	if err != nil {
		return err
	}
	from := map[int]int64{}
	f.mu.Lock()
	f.slot = firstSlot
	f.held[0] = Side * Side
	until := end
	for id := range start {
		from[id] = start[id]
		f.left += end[id] - start[id]
	}
	f.caughtUp()
	f.mu.Unlock()
	began, total := time.Now(), f.left
	slog.Info("reading the history", "records", total)
	follower := f.Log.Follow()
	follower.Add(from)
	return follower.Run(ctx, func(id int, off int64, data []byte) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.add(f.replay.Read(id, data))
		if !f.ready && off < until[id] {
			f.left--
			if f.caughtUp(); f.ready {
				slog.Info("caught up", "records", total, "took", time.Since(began).Round(time.Millisecond), "frames", len(f.frames))
			}
		}
	})
}

// caughtUp starts the story from here: old battles are not news.
func (f *Film) caughtUp() {
	if f.left <= 0 && !f.ready {
		f.ready = true
		f.painted, f.bombs, f.before = 0, 0, f.held
	}
}

func (f *Film) add(s world.Step) {
	if s.Item == item.Bomb && len(s.Points) > 0 {
		f.bombs++
	}
	if s.Item != item.Repair { // tidying up is not news
		f.painted += len(s.Points)
	}
	var fr *frame
	for _, p := range s.Points {
		if p.X%step != 0 || p.Y%step != 0 {
			continue
		}
		i := p.Y/step*Side + p.X/step
		if f.now[i] == s.Team {
			continue
		}
		if fr == nil {
			fr = f.frame(s.At)
		}
		f.held[f.now[i]]--
		f.held[s.Team]++
		f.now[i], fr.cells[i] = s.Team, s.Team
		f.changed = true
	}
}

// frame finds the frame for a moment, or makes one.
func (f *Film) frame(at int64) *frame {
	find := func() (int, bool) {
		return slices.BinarySearchFunc(f.frames, at-at%f.slot, func(fr *frame, t int64) int { return cmp.Compare(fr.at, t) })
	}
	i, ok := find()
	if !ok {
		fr := &frame{at - at%f.slot, bytes.Repeat([]byte{same}, Side*Side)}
		f.frames = slices.Insert(f.frames, i, fr)
		for len(f.frames) > maxFrames {
			f.join()
		}
		i, _ = find()
	}
	return f.frames[i]
}

// join makes the slots twice as long.
func (f *Film) join() {
	f.slot *= 2
	var out []*frame
	for _, fr := range f.frames {
		fr.at -= fr.at % f.slot
		if len(out) == 0 || out[len(out)-1].at != fr.at {
			out = append(out, fr)
			continue
		}
		last := out[len(out)-1]
		for i, c := range fr.cells {
			if c != same {
				last.cells[i] = c
			}
		}
	}
	f.frames = out
}

// ServeHTTP sends the film: the number of frames as 4 bytes, then the time of each
// as 8, then the pixels of each. Unchanged pixels are 255, and since that is nearly
// all of them it squeezes down to very little.
func (f *Film) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if !f.ready {
		f.mu.Unlock()
		w.Header().Set("Retry-After", "2")
		http.Error(w, "still reading the history books", http.StatusServiceUnavailable)
		return
	}
	// Everyone shares one copy, which may be a few seconds old.
	if f.body == nil || f.changed && time.Since(f.made) > 5*time.Second {
		f.body, f.made, f.changed = f.pack(), time.Now(), false
	}
	body := f.body
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Encoding", "gzip") // every browser reads it, so there is no plain version
	w.Header().Set("Cache-Control", "no-store")
	w.Write(body)
}

func (f *Film) pack() []byte {
	var out bytes.Buffer
	z, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	head := binary.BigEndian.AppendUint32(nil, uint32(len(f.frames)))
	for _, fr := range f.frames {
		head = binary.BigEndian.AppendUint64(head, uint64(fr.at))
	}
	z.Write(head)
	for _, fr := range f.frames {
		z.Write(fr.cells)
	}
	z.Close()
	return out.Bytes()
}
