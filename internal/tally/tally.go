// Package tally counts what is in the event log, exactly once.
//
// The log is delivered at least once, so after a crash some records are read again
// and must not be counted twice. The trick is to store how far we have read in the
// same place as the totals, and to change both in one step. Then the totals always
// match the position exactly, whatever happens in between.
package tally

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/record"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

// errMoved means the stored position is not where we left it: the store lost
// its data, or another copy of this service got there first. Either way what we have
// in memory is no use, so start again from whatever is stored.
var errMoved = errors.New("the stored position has changed")

const dayFormat = "2006-01-02"

func Today() string { return time.Now().UTC().Format(dayFormat) }

// Store keeps positions and totals together.
type Store interface {
	// Load returns the stored positions. Those that are missing count as zero.
	Load(ctx context.Context) (map[int]Position, error)
	// Save adds a batch and moves the positions, in one step, if every position is
	// where the batch starts. If they are already where it ends, the batch was
	// saved before and only the reply was lost: that is fine too, but must not add
	// anything. In any other case it returns false.
	Save(ctx context.Context, b *Batch) (bool, error)
}

// Position is how far a partition has been read.
type Position struct {
	Next  int64
	Epoch uint64 // highest claim seen, needed to skip the same pixels as everyone else
}

// Batch is what changed since the last save.
type Batch struct {
	From, To map[int]Position
	Pixels   map[string]int            // by player
	Days     map[string]map[string]int // the same, by the date they were painted
	Teams    map[string]uint8          // each player's latest
}

func newBatch() *Batch {
	return &Batch{map[int]Position{}, map[int]Position{}, map[string]int{}, map[string]map[string]int{}, map[string]uint8{}}
}

// Counter reads the log and keeps a store up to date.
type Counter struct {
	Log   eventlog.Log
	Store Store
	Every time.Duration // how often to save

	mu    sync.Mutex
	at    map[int]Position
	batch *Batch
}

// Run counts until ctx ends, starting over whenever the stored position moved.
func (c *Counter) Run(ctx context.Context) error {
	for {
		err := c.run(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, errMoved) {
			return err
		}
		slog.Warn("totals were changed or lost, starting again from what is stored")
		select { // two copies taking turns should not do so in a tight loop
		case <-ctx.Done():
			return nil
		case <-time.After(c.Every):
		}
	}
}

func (c *Counter) run(ctx context.Context) error {
	at, err := c.load(ctx)
	if err != nil {
		return err
	}
	from, behind := map[int]int64{}, int64(0)
	_, end, err := c.Log.Bounds(ctx)
	if err != nil {
		return err
	}
	for id := range canvas.NumChunks {
		from[id] = at[id].Next
		if at[id].Next > end[id] {
			return fmt.Errorf("the totals include %d records of partition %d but the log has %d: do they belong together?",
				at[id].Next, id, end[id])
		}
		behind += end[id] - at[id].Next
	}
	slog.Info("counting", "behind", behind)
	c.mu.Lock()
	c.at, c.batch = at, newBatch()
	c.mu.Unlock()

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	f := c.Log.Follow()
	f.Add(from)
	go c.measure(ctx)
	writing := make(chan struct{})
	go func() {
		defer close(writing)
		stop(c.write(ctx))
	}()
	err = f.Run(ctx, c.read)
	stop(err)
	<-writing
	return context.Cause(ctx)
}

// measure keeps track of how far behind the log we are. If this only ever grows,
// we count slower than people paint.
func (c *Counter) measure(ctx context.Context) {
	for {
		if _, end, err := c.Log.Bounds(ctx); err == nil {
			behind := int64(0)
			c.mu.Lock()
			for id, e := range end {
				behind += max(0, e-c.at[id].Next)
			}
			c.mu.Unlock()
			telemetry.Behind.Set(float64(behind))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// load returns the stored positions, waiting for the store if it has to.
func (c *Counter) load(ctx context.Context) (map[int]Position, error) {
	for {
		at, err := c.Store.Load(ctx)
		if err == nil {
			return at, nil
		}
		slog.Info("waiting for the store", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// read counts one record. It only touches memory; write does the rest.
func (c *Counter) read(id int, off int64, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.at[id]
	if off != p.Next {
		return
	}
	if _, ok := c.batch.From[id]; !ok {
		c.batch.From[id] = p
	}
	p.Next++
	r, err := record.Decode(data)
	if err == nil {
		counts := r.Counts(p.Epoch)
		p.Epoch = max(p.Epoch, r.Epoch)
		if counts && r.Pixel() && r.Player != "" && canvas.Validate(r.X, r.Y, r.Team) == nil {
			c.batch.Pixels[r.Player]++
			c.batch.Teams[r.Player] = r.Team
			// When catching up, days that nobody will look at again are skipped.
			if day := time.UnixMilli(r.At).UTC().Format(dayFormat); day >= Today() {
				if c.batch.Days[day] == nil {
					c.batch.Days[day] = map[string]int{}
				}
				c.batch.Days[day][r.Player]++
			}
		}
	}
	c.at[id] = p
	c.batch.To[id] = p
}

func (c *Counter) write(ctx context.Context) error {
	t := time.NewTicker(c.Every)
	defer t.Stop()
	var b *Batch
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		if b == nil { // otherwise the last one has not arrived yet: same again
			c.mu.Lock()
			b, c.batch = c.batch, newBatch()
			c.mu.Unlock()
		}
		ok, err := c.save(ctx, b)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("totals not stored, will retry", "err", err)
			}
			continue
		}
		if !ok {
			return errMoved
		}
		b = nil
	}
}

func (c *Counter) save(ctx context.Context, b *Batch) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return c.Store.Save(ctx, b)
}
