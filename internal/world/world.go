// Package world joins the event log, the in-memory canvas and the snapshots.
//
// Writes go one way: Place -> log -> follower -> canvas -> players. The canvas
// only ever changes by reading the log, so normal play, crash recovery and taking
// over from another node are the same code path.
//
// # Who may write
//
// A chunk has one owner at a time, but no server can be sure it is still the
// owner: it may have been frozen while another took over. So the log decides.
// Every claim on a chunk has an epoch, a number that only goes up, and the new
// owner writes it to the log before anything else. From then on, everyone reading
// the log skips records with a lower epoch. A pixel is confirmed only when its
// owner reads it back and finds that it counted.
package world

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/record"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

var (
	// ErrNotDurable means the log did not confirm a pixel, so it must not be
	// reported as saved.
	ErrNotDurable = errors.New("could not save pixel, try again")
	// ErrNotOwner means another node looks after this chunk, or soon will.
	ErrNotOwner = errors.New("this part of the canvas is moving, try again")
)

type state int

const (
	idle    state = iota
	loading       // claimed, but still catching up with the log
	ready
	leaving // finishing what was started, taking nothing new
)

type chunk struct {
	mu      sync.Mutex
	state   state
	epoch   uint64 // our claim
	clean   uint64 // epoch whose owner is known to have left tidily
	latest  uint64 // highest epoch read from the log so far
	next    int64  // offset we expect to read next
	nextN   uint64
	pending map[uint64]func(uint64, error)
	effects effects // shields and orders, from the log like the pixels

	saveMu sync.Mutex
	saved  uint64 // seq held by the stored snapshot
}

// Hooks are told what happens. They are called with a chunk locked, so they must
// be quick and must not call back into the world.
type Hooks struct {
	Pixel func(canvas.Event) // a pixel was painted on a chunk that is ready
	// Ready means a chunk can be used. tidy is false if the previous owner may
	// have stopped before telling players about its last pixels.
	Ready func(id int, epoch uint64, tidy bool)
}

// World looks after whichever chunks it has claimed.
type World struct {
	Canvas *canvas.Canvas

	log      eventlog.Log
	follower eventlog.Follower
	store    snapshot.Store
	hooks    Hooks
	chunks   [canvas.NumChunks]chunk
}

func New(l eventlog.Log, s snapshot.Store, h Hooks) *World {
	if h.Pixel == nil {
		h.Pixel = func(canvas.Event) {}
	}
	if h.Ready == nil {
		h.Ready = func(int, uint64, bool) {}
	}
	return &World{Canvas: canvas.New(), log: l, follower: l.Follow(), store: s, hooks: h}
}

// Run follows the log until ctx ends.
func (w *World) Run(ctx context.Context) error { return w.follower.Run(ctx, w.read) }

// Serving reports whether a chunk is claimed and caught up.
func (w *World) Serving(id int) bool {
	if id < 0 || id >= canvas.NumChunks {
		return false
	}
	c := &w.chunks[id]
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == ready
}

// Holding reports whether a chunk is claimed and has not been taken by another.
func (w *World) Holding(id int) bool {
	c := &w.chunks[id]
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state != idle
}

// Ready reports whether every chunk is being served, for a server that has them all.
func (w *World) Ready() bool {
	for id := range w.chunks {
		if !w.Serving(id) {
			return false
		}
	}
	return true
}

// Claim is a chunk this world has just been given.
type Claim struct {
	ID    int
	Epoch uint64 // higher than every earlier claim on this chunk
	Clean uint64 // epoch of the last owner to leave tidily, if known
}

// Own starts serving chunks. It returns once they are loading; Hooks.Ready is
// called for each one when it has caught up.
func (w *World) Own(ctx context.Context, claims []Claim) error {
	if len(claims) == 0 {
		return nil
	}
	start, end, err := w.log.Bounds(ctx)
	if err != nil {
		return err
	}
	from := make(map[int]int64, len(claims))
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for _, cl := range claims {
		wg.Go(func() {
			snap := w.load(ctx, cl.ID)
			off := int64(snap.Seq)
			mu.Lock()
			defer mu.Unlock()
			// Either case means the log and snapshots do not belong together.
			// Guessing would silently lose pixels, so refuse to start.
			if off < start[cl.ID] || off > end[cl.ID] {
				errs = append(errs, fmt.Errorf("chunk %d: snapshot is at %d but the log holds %d to %d",
					cl.ID, off, start[cl.ID], end[cl.ID]))
				return
			}
			w.Canvas.Restore(cl.ID, snap.Seq, snap.Pixels)
			c := &w.chunks[cl.ID]
			c.saveMu.Lock()
			c.saved = snap.Seq
			c.saveMu.Unlock()
			c.mu.Lock()
			c.state, c.epoch, c.clean, c.latest, c.next = loading, cl.Epoch, cl.Clean, snap.Epoch, off
			c.pending = map[uint64]func(uint64, error){}
			c.effects.load(snap.Extra)
			c.mu.Unlock()
			from[cl.ID] = off
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	w.follower.Add(from)
	for _, cl := range claims {
		w.announce(ctx, cl)
	}
	go w.report(ctx, claims, time.Now())
	return nil
}

// report logs how long a set of chunks took to become usable.
func (w *World) report(ctx context.Context, claims []Claim, began time.Time) {
	for _, cl := range claims {
		for !w.Serving(cl.ID) {
			if ctx.Err() != nil || !w.Holding(cl.ID) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	slog.Info("chunks are ready", "count", len(claims), "took", time.Since(began).Round(time.Millisecond))
}

// announce writes our claim to the log. Reading it back is what makes the chunk
// ready: by then we have seen everything the previous owner managed to write.
func (w *World) announce(ctx context.Context, cl Claim) {
	w.log.Append(cl.ID, record.Record{Claim: true, Epoch: cl.Epoch}.Encode(), func(_ int64, err error) {
		if err == nil {
			return
		}
		slog.Warn("could not write claim, retrying", "chunk", cl.ID, "err", err)
		time.AfterFunc(500*time.Millisecond, func() {
			c := &w.chunks[cl.ID]
			c.mu.Lock()
			again := c.state == loading && c.epoch == cl.Epoch && ctx.Err() == nil
			c.mu.Unlock()
			if again { // a duplicate claim is harmless
				w.announce(ctx, cl)
			}
		})
	})
}

// Place appends a pixel to the log. done receives the pixel's sequence number once
// it is stored and is known to count. done must not block.
func (w *World) Place(ctx context.Context, player string, x, y int, team uint8, done func(seq uint64, err error)) {
	if err := canvas.Validate(x, y, team); err != nil {
		done(0, err)
		return
	}
	id := canvas.ChunkOf(x, y)
	// Asking first saves a write. What counts is still decided in read.
	allowed := func(c *chunk) error {
		if c.effects.blocked(x, y, team, time.Now().UnixMilli()) {
			return ErrShielded
		}
		return nil
	}
	w.append(ctx, id, allowed, record.Record{X: x, Y: y, Team: team, Player: player}, done)
}

// append writes a record of ours to a chunk we own and calls done when we have
// read it back. check runs first, with the chunk locked.
func (w *World) append(ctx context.Context, id int, check func(*chunk) error, r record.Record, done func(uint64, error)) {
	c := &w.chunks[id]
	c.mu.Lock()
	var err error
	if c.state != ready {
		err = ErrNotOwner
	} else if check != nil {
		err = check(c)
	}
	if err != nil {
		c.mu.Unlock()
		done(0, err)
		return
	}
	c.nextN++
	n, epoch := c.nextN, c.epoch
	_, waiting := telemetry.Step(ctx, "save and read back", attribute.Int("chunk", id))
	c.pending[n] = func(seq uint64, err error) {
		telemetry.End(waiting, err)
		done(seq, err)
	}
	c.mu.Unlock()

	r.N, r.Epoch, r.At = n, epoch, time.Now().UnixMilli()
	_, writing := telemetry.Step(ctx, "event log write")
	began := time.Now()
	w.log.Append(id, r.Encode(), func(_ int64, err error) {
		telemetry.End(writing, err)
		if err == nil {
			telemetry.LogSeconds.Observe(time.Since(began).Seconds())
			return // answered when we read it back
		}
		slog.Warn("append failed", "chunk", id, "err", err)
		c.mu.Lock()
		var waiting func(uint64, error)
		if c.epoch == epoch {
			waiting = c.pending[n]
			delete(c.pending, n)
		}
		c.mu.Unlock()
		if waiting != nil {
			waiting(0, ErrNotDurable)
		}
	})
}

// read applies one record. This is the only place where the canvas changes.
func (w *World) read(id int, off int64, data []byte) {
	c := &w.chunks[id]
	c.mu.Lock()
	if c.state == idle || off != c.next { // left over from a chunk we gave up
		c.mu.Unlock()
		return
	}
	c.next++
	seq := uint64(off) + 1
	r, err := record.Decode(data)
	if err != nil {
		slog.Error("skipping unreadable event", "chunk", id, "offset", off, "err", err)
		r = record.Record{Epoch: c.latest}
	}

	ev := canvas.Event{Chunk: id, Seq: seq, Epoch: r.Epoch}
	counts := r.Counts(c.latest) // the fence: a deposed owner's writes are skipped
	previous := c.latest
	c.latest = max(c.latest, r.Epoch)
	paint := w.hooks.Pixel
	if c.state == loading { // replayed history is old news to players
		paint = nil
	}
	var refused error
	if counts {
		c.effects.tick(r.At)
	}
	if counts && r.Item != "" {
		ev.Team = r.Team
		w.Canvas.ApplyMany(ev, c.effects.use(id, r), paint)
	} else {
		if counts && r.Pixel() {
			// Pixels from before shields existed have no time, and no shields either.
			if c.effects.blocked(r.X, r.Y, r.Team, c.effects.Clock) {
				refused = ErrShielded
			} else {
				ev.X, ev.Y, ev.Team = r.X, r.Y, r.Team
			}
		}
		w.Canvas.Apply(ev, paint) // with no team it only moves the position forward
	}

	if r.Claim && r.Epoch == c.epoch && c.state == loading && counts {
		c.state = ready
		w.hooks.Ready(id, c.epoch, previous == c.clean || previous == 0 && off == 0)
	}

	answers := map[uint64]func(uint64, error){}
	err = refused
	if c.latest > c.epoch {
		// Someone has taken over. Whatever we still had in flight comes after
		// their claim in the log, so it will not count.
		answers, err = c.pending, ErrNotOwner
		c.pending = map[uint64]func(uint64, error){}
		slog.Warn("another node took over", "chunk", id, "ours", c.epoch, "theirs", c.latest)
		c.state = idle
	} else if done := c.pending[r.N]; done != nil && r.Epoch == c.epoch {
		answers[r.N] = done
		delete(c.pending, r.N)
	}
	c.mu.Unlock()
	for _, done := range answers {
		if err != nil {
			done(0, err)
		} else {
			done(seq, nil)
		}
	}
}

// Leave stops serving chunks once the pixels already under way are finished. It
// reports which chunks were left tidily.
func (w *World) Leave(ctx context.Context, ids []int) (tidy []int) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			// A chunk that only just arrived must finish loading, or the next owner
			// would have to assume the worst about the one before us.
			for w.Holding(id) && !w.Serving(id) && ctx.Err() == nil {
				time.Sleep(2 * time.Millisecond)
			}
			// Upload first, while still accepting pixels, as this is the slow part.
			// The next owner then has only the last few pixels to replay.
			if err := w.save(ctx, id); err != nil {
				slog.Warn("no parting snapshot", "chunk", id, "err", err)
			}
			c := &w.chunks[id]
			c.mu.Lock()
			if c.state == ready {
				c.state = leaving
			}
			c.mu.Unlock()
			ok := w.drain(ctx, id)
			w.Drop([]int{id})
			if ok {
				mu.Lock()
				tidy = append(tidy, id)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return tidy
}

func (w *World) drain(ctx context.Context, id int) bool {
	c := &w.chunks[id]
	for {
		c.mu.Lock()
		st, left := c.state, len(c.pending)
		c.mu.Unlock()
		if st != leaving {
			return false
		}
		if left == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// Drop stops serving chunks at once.
func (w *World) Drop(ids []int) {
	w.follower.Remove(ids)
	for _, id := range ids {
		c := &w.chunks[id]
		c.mu.Lock()
		orphans := c.pending
		c.state, c.pending = idle, nil
		c.mu.Unlock()
		for _, done := range orphans {
			done(0, ErrNotOwner)
		}
	}
}

func key(id int) string { return fmt.Sprintf("chunks/%02d", id) }

// load fetches a snapshot. A missing, damaged or unreachable one only costs time:
// the chunk replays its whole history instead.
func (w *World) load(ctx context.Context, id int) snapshot.Chunk {
	const size = canvas.ChunkSize * canvas.ChunkSize
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := w.store.Get(ctx, key(id))
	if err == nil {
		var c snapshot.Chunk
		if c, err = snapshot.Decode(data, size); err == nil {
			return c
		}
	}
	if !errors.Is(err, snapshot.ErrNotFound) {
		slog.Error("ignoring snapshot, replaying from the start", "chunk", id, "err", err)
	}
	return snapshot.Chunk{Pixels: make([]byte, size)}
}

// save stores a snapshot of one chunk if it has changed.
func (w *World) save(ctx context.Context, id int) error {
	c := &w.chunks[id]
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	if c.state != ready {
		c.mu.Unlock()
		return nil
	}
	epoch, extra := c.latest, c.effects.save()
	seq, px := w.Canvas.Export(id)
	c.mu.Unlock()
	if seq == c.saved {
		return nil
	}
	// A frozen owner may wake up here and replace a newer snapshot with its older
	// one. That is safe: an older snapshot just means more of the log to replay.
	if err := w.store.Put(ctx, key(id), snapshot.Encode(snapshot.Chunk{Seq: seq, Epoch: epoch, Extra: extra, Pixels: px})); err != nil {
		telemetry.Snapshots.WithLabelValues("failed").Inc()
		return err
	}
	telemetry.Snapshots.WithLabelValues("saved").Inc()
	c.saved = seq
	return nil
}

// Save stores a snapshot of every chunk that changed since the last time.
func (w *World) Save(ctx context.Context) error {
	var errs []error
	for id := range w.chunks {
		errs = append(errs, w.save(ctx, id))
	}
	return errors.Join(errs...)
}

// SaveEvery saves on an interval until ctx ends. A failed save is retried next
// time; nothing is lost, because the log still has every pixel.
func (w *World) SaveEvery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := w.Save(sctx); err != nil && ctx.Err() == nil {
			slog.Warn("snapshot failed, will retry", "err", err)
		}
		cancel()
	}
}

// Count reports how many chunks are being served.
func (w *World) Count() (n int) {
	for id := range w.chunks {
		if w.Serving(id) {
			n++
		}
	}
	return n
}

// Snapshot returns the whole canvas, for a server that owns every chunk.
func (w *World) Snapshot(context.Context) ([]byte, error) { return w.Canvas.Snapshot(), nil }

// OwnAll claims every chunk, for a server that runs alone.
func (w *World) OwnAll(ctx context.Context, epoch uint64) error {
	claims := make([]Claim, canvas.NumChunks)
	for id := range claims {
		claims[id] = Claim{ID: id, Epoch: epoch}
	}
	return w.Own(ctx, claims)
}
