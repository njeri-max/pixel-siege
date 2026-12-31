// Package world joins the event log, the in-memory canvas and the snapshots.
//
// Writes go one way: Place -> log -> Run -> canvas -> players. Because the canvas
// only ever changes by reading the log, normal play and crash recovery are the
// same code path.
package world

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
)

// ErrNotDurable means the log did not confirm a pixel, so it must not be
// reported as saved.
var ErrNotDurable = errors.New("could not save pixel, try again")

// record is the stored form of an event. The log is kept forever, so old records
// must stay readable: add fields freely, but never rename or reuse one.
type record struct {
	X    int   `json:"x"`
	Y    int   `json:"y"`
	Team uint8 `json:"team"`
}

type World struct {
	Canvas *canvas.Canvas

	log     eventlog.Log
	store   snapshot.Store
	publish func(canvas.Event)
	ready   atomic.Bool
	saved   [canvas.NumChunks]uint64 // sequence held by each chunk's snapshot
}

// New creates a world. publish is called, in order, for every applied pixel.
func New(l eventlog.Log, s snapshot.Store, publish func(canvas.Event)) *World {
	return &World{Canvas: canvas.New(), log: l, store: s, publish: publish}
}

// Ready reports whether the world has caught up with the log since starting.
func (w *World) Ready() bool { return w.ready.Load() }

// Place appends a pixel to the log. done receives the pixel's sequence number
// only after the log has stored it durably.
func (w *World) Place(x, y int, team uint8, done func(seq uint64, err error)) {
	if err := canvas.Validate(x, y, team); err != nil {
		done(0, err)
		return
	}
	data, _ := json.Marshal(record{x, y, team}) // numbers only: cannot fail
	w.log.Append(canvas.ChunkOf(x, y), data, func(off int64, err error) {
		if err != nil {
			slog.Warn("append failed", "err", err)
			done(0, ErrNotDurable)
			return
		}
		done(uint64(off)+1, nil)
	})
}

// Run recovers the world and then follows the log until ctx ends.
func (w *World) Run(ctx context.Context) error {
	begin := time.Now()
	from, err := w.restore(ctx)
	if err != nil {
		return err
	}
	start, end, err := w.log.Bounds(ctx)
	if err != nil {
		return err
	}
	replay := int64(0)
	behind := map[int]uint64{} // chunks that have not caught up yet
	for id := range from {
		// Either case means the log and snapshots do not belong together.
		// Guessing would silently lose pixels, so refuse to start.
		if from[id] < start[id] || from[id] > end[id] {
			return fmt.Errorf("chunk %d: snapshot is at %d but the log holds %d to %d",
				id, from[id], start[id], end[id])
		}
		if from[id] < end[id] {
			behind[id] = uint64(end[id])
			replay += end[id] - from[id]
		}
	}
	caughtUp := func() {
		w.ready.Store(true)
		slog.Info("world is ready", "replayed", replay, "took", time.Since(begin).Round(time.Millisecond))
	}
	if len(behind) == 0 {
		caughtUp()
	}
	return w.log.Tail(ctx, from, func(id int, off int64, data []byte) {
		var r record
		if err := json.Unmarshal(data, &r); err != nil {
			slog.Error("skipping unreadable event", "chunk", id, "offset", off, "err", err)
			r = record{} // Apply treats this as invalid and only advances
		}
		seq := uint64(off) + 1
		w.Canvas.Apply(canvas.Event{Chunk: id, Seq: seq, X: r.X, Y: r.Y, Team: r.Team}, w.publish)
		if target, ok := behind[id]; ok && seq >= target {
			delete(behind, id)
			if len(behind) == 0 {
				caughtUp()
			}
		}
	})
}

func key(id int) string { return fmt.Sprintf("chunks/%02d", id) }

// restore loads every snapshot and returns the log offset each chunk needs next.
// A missing or damaged snapshot only costs time: that chunk replays from zero.
func (w *World) restore(ctx context.Context) ([]int64, error) {
	from := make([]int64, canvas.NumChunks)
	errs := make([]error, canvas.NumChunks)
	var wg sync.WaitGroup
	for id := range from {
		wg.Go(func() {
			data, err := w.store.Get(ctx, key(id))
			if errors.Is(err, snapshot.ErrNotFound) {
				return
			}
			if err != nil {
				errs[id] = err
				return
			}
			seq, px, err := snapshot.Decode(data, canvas.ChunkSize*canvas.ChunkSize)
			if err != nil {
				slog.Error("ignoring snapshot, replaying from the start", "chunk", id, "err", err)
				return
			}
			w.Canvas.Restore(id, seq, px)
			w.saved[id] = seq
			from[id] = int64(seq)
		})
	}
	wg.Wait()
	return from, errors.Join(errs...)
}

// Save writes a snapshot of every chunk that changed since the last call.
// It must not be called concurrently, or before the world is ready.
func (w *World) Save(ctx context.Context) error {
	var errs []error
	n := 0
	for id := range canvas.NumChunks {
		if w.Canvas.Seq(id) == w.saved[id] {
			continue
		}
		seq, px := w.Canvas.Export(id)
		if err := w.store.Put(ctx, key(id), snapshot.Encode(seq, px)); err != nil {
			errs = append(errs, err)
			continue
		}
		w.saved[id] = seq
		n++
	}
	if n > 0 {
		slog.Info("saved snapshots", "chunks", n)
	}
	return errors.Join(errs...)
}

// SaveEvery saves on an interval, and once more when ctx ends. A failed save is
// retried next time; nothing is lost, because the log still has every pixel.
func (w *World) SaveEvery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for running := true; running; {
		select {
		case <-ctx.Done():
			running = false
		case <-t.C:
		}
		if !w.Ready() {
			continue
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := w.Save(sctx); err != nil {
			slog.Warn("snapshot failed, will retry", "err", err)
		}
		cancel()
	}
}
