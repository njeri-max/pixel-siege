// Package scores keeps the leaderboards. They are a second view of the event log,
// next to the canvas: nothing here is the truth, and all of it can be thrown away
// and worked out again by reading the log from the start.
//
// The log is delivered at least once, so after a crash some pixels are read again
// and must not be counted twice. The trick is to store how far we have read in the
// same place as the scores, and to change both in one step. Then the scores always
// match the position exactly, whatever happens in between.
package scores

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/record"
)

// errMoved means the stored position is not where we left it: Redis lost its
// data, or another copy of this service got there first. Either way what we have
// in memory is no use, so start again from whatever is stored.
var errMoved = errors.New("the stored position has changed")

const dayFormat = "2006-01-02"

// Board holds the names of the Redis keys. The prefix keeps games apart.
type Board struct {
	Redis  *redis.Client
	Prefix string
}

func (b Board) positions() string         { return b.Prefix + "positions" }      // hash: partition -> offset:epoch
func (b Board) all() string               { return b.Prefix + "all" }            // sorted set: player -> pixels
func (b Board) day(day string) string     { return b.Prefix + "day:" + day }     // the same, for one day
func (b Board) players(day string) string { return b.Prefix + "players:" + day } // HyperLogLog of player IDs
func (b Board) teams() string             { return b.Prefix + "teams" }          // hash: player -> last team
func (b Board) names() string             { return b.Prefix + "names" }          // hash: player -> name

// position is how far a partition has been read.
type position struct {
	next  int64
	epoch uint64 // highest claim seen, needed to skip the same pixels as everyone else
}

func (p position) String() string { return fmt.Sprintf("%d:%d", p.next, p.epoch) }

// batch is what changed since the last write to Redis.
type batch struct {
	from, to map[int]position
	all      map[string]int
	days     map[string]map[string]int // by the date the pixel was painted
	teams    map[string]uint8
}

func newBatch() *batch {
	return &batch{map[int]position{}, map[int]position{}, map[string]int{}, map[string]map[string]int{}, map[string]uint8{}}
}

// Counter reads the log and keeps the boards up to date.
type Counter struct {
	Log   eventlog.Log
	Board Board
	Every time.Duration // how often to write to Redis

	mu    sync.Mutex
	at    map[int]position
	batch *batch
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
		slog.Warn("scores were changed or lost, starting again from what is stored")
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
		from[id] = at[id].next
		if at[id].next > end[id] {
			return fmt.Errorf("scores have counted %d records of partition %d but the log has %d: do they belong together?",
				at[id].next, id, end[id])
		}
		behind += end[id] - at[id].next
	}
	slog.Info("counting", "behind", behind)
	c.mu.Lock()
	c.at, c.batch = at, newBatch()
	c.mu.Unlock()

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	f := c.Log.Follow()
	f.Add(from)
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

func today() string { return time.Now().UTC().Format(dayFormat) }

// load returns the stored positions, waiting for Redis if it has to.
func (c *Counter) load(ctx context.Context) (map[int]position, error) {
	for {
		stored, err := c.begin(ctx)
		if err == nil {
			at := map[int]position{}
			for field, v := range stored {
				id, err := strconv.Atoi(field)
				if err != nil {
					continue // the "started" mark
				}
				next, epoch, _ := strings.Cut(v, ":")
				var p position
				var err1, err2 error
				p.next, err1 = strconv.ParseInt(next, 10, 64)
				p.epoch, err2 = strconv.ParseUint(epoch, 10, 64)
				if err := errors.Join(err1, err2); err != nil {
					return nil, fmt.Errorf("stored position %q: %w", v, err)
				}
				at[id] = p
			}
			return at, nil
		}
		slog.Info("waiting for redis", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// begin leaves a mark next to the positions. If the mark is ever missing, Redis
// has lost its data, and we find out even when nobody is painting.
func (c *Counter) begin(ctx context.Context) (map[string]string, error) {
	pipe := c.Board.Redis.TxPipeline()
	pipe.HSet(ctx, c.Board.positions(), "started", 1)
	all := pipe.HGetAll(ctx, c.Board.positions())
	_, err := pipe.Exec(ctx)
	return all.Val(), err
}

// read counts one record. It only touches memory; write does the rest.
func (c *Counter) read(id int, off int64, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.at[id]
	if off != p.next {
		return
	}
	if _, ok := c.batch.from[id]; !ok {
		c.batch.from[id] = p
	}
	p.next++
	r, err := record.Decode(data)
	if err == nil {
		counts := r.Counts(p.epoch)
		p.epoch = max(p.epoch, r.Epoch)
		if counts && !r.Claim && r.Player != "" && canvas.Validate(r.X, r.Y, r.Team) == nil {
			c.batch.all[r.Player]++
			c.batch.teams[r.Player] = r.Team
			// When catching up, days that nobody will look at again are skipped.
			if day := time.UnixMilli(r.At).UTC().Format(dayFormat); day >= today() {
				if c.batch.days[day] == nil {
					c.batch.days[day] = map[string]int{}
				}
				c.batch.days[day][r.Player]++
			}
		}
	}
	c.at[id] = p
	c.batch.to[id] = p
}

// apply writes a batch if every position is still where the batch started. When a
// reply gets lost we send the same batch again, and find the positions already at
// the end: then it has been counted, and counting it again is the one thing we
// must not do.
var apply = redis.NewScript(`
local pos = KEYS[1]
if redis.call('HEXISTS', pos, 'started') == 0 then return 'moved' end
local args = cjson.decode(ARGV[1])
local before, after = true, true
for id, p in pairs(args.from) do
  local now = redis.call('HGET', pos, id) or '0:0'
  if now ~= p then before = false end
  if now ~= args.to[id] then after = false end
end
if not before then return after and 'done' or 'moved' end
for id, p in pairs(args.to) do redis.call('HSET', pos, id, p) end
for player, n in pairs(args.all) do redis.call('ZINCRBY', KEYS[2], n, player) end
for player, team in pairs(args.teams) do redis.call('HSET', KEYS[3], player, team) end
for day, counts in pairs(args.days) do
  local board, players = ARGV[2] .. day, ARGV[3] .. day
  for player, n in pairs(counts) do
    redis.call('ZINCRBY', board, n, player)
    redis.call('PFADD', players, player)
  end
  redis.call('EXPIRE', board, 172800)
  redis.call('EXPIRE', players, 172800)
end
return 'done'
`)

func (c *Counter) write(ctx context.Context) error {
	t := time.NewTicker(c.Every)
	defer t.Stop()
	var b *batch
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
		answer, err := c.send(ctx, b)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("scores not stored, will retry", "err", err)
			}
			continue
		}
		if answer != "done" {
			return errMoved
		}
		b = nil
	}
}

func (c *Counter) send(ctx context.Context, b *batch) (string, error) {
	text := func(ps map[int]position) map[string]string {
		out := map[string]string{}
		for id, p := range ps {
			out[strconv.Itoa(id)] = p.String()
		}
		return out
	}
	args, err := json.Marshal(map[string]any{"from": text(b.from), "to": text(b.to), "all": b.all, "days": b.days, "teams": b.teams})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	k := c.Board
	return apply.Run(ctx, k.Redis, []string{k.positions(), k.all(), k.teams()}, args, k.day(""), k.players("")).Text()
}
