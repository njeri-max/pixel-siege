// Package scores keeps the leaderboards in Redis. They are a second view of the
// event log, next to the canvas: nothing here is the truth, and all of it can be
// thrown away and worked out again by reading the log from the start.
package scores

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/njeri-max/pixel-siege/internal/tally"
)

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

func encode(p tally.Position) string { return fmt.Sprintf("%d:%d", p.Next, p.Epoch) }

func decode(s string) (p tally.Position, err error) {
	next, epoch, _ := strings.Cut(s, ":")
	var err1, err2 error
	p.Next, err1 = strconv.ParseInt(next, 10, 64)
	p.Epoch, err2 = strconv.ParseUint(epoch, 10, 64)
	return p, errors.Join(err1, err2)
}

// Load also leaves a mark next to the positions. If the mark is ever missing, Redis
// has lost its data, and we find out even when nobody is painting.
func (b Board) Load(ctx context.Context) (map[int]tally.Position, error) {
	pipe := b.Redis.TxPipeline()
	pipe.HSet(ctx, b.positions(), "started", 1)
	stored := pipe.HGetAll(ctx, b.positions())
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	at := map[int]tally.Position{}
	for field, v := range stored.Val() {
		id, err := strconv.Atoi(field)
		if err != nil {
			continue // the mark
		}
		if at[id], err = decode(v); err != nil {
			return nil, fmt.Errorf("stored position %q: %w", v, err)
		}
	}
	return at, nil
}

// apply is Save, run inside Redis so that nothing can come in between.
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

func (b Board) Save(ctx context.Context, x *tally.Batch) (bool, error) {
	text := func(ps map[int]tally.Position) map[string]string {
		out := map[string]string{}
		for id, p := range ps {
			out[strconv.Itoa(id)] = encode(p)
		}
		return out
	}
	args, err := json.Marshal(map[string]any{"from": text(x.From), "to": text(x.To), "all": x.Pixels, "days": x.Days, "teams": x.Teams})
	if err != nil {
		return false, err
	}
	answer, err := apply.Run(ctx, b.Redis, []string{b.positions(), b.all(), b.teams()}, args, b.day(""), b.players("")).Text()
	return answer == "done", err
}
