package scores

import (
	"context"
	"errors"
	"strconv"

	"github.com/redis/go-redis/v9"

	"github.com/njeri-max/pixel-siege/internal/tally"
)

// Row is one line of a leaderboard.
type Row struct {
	Name   string `json:"name"`
	Team   int    `json:"team"`
	Pixels int    `json:"pixels"`
}

// Table is what every player sees.
type Table struct {
	Today   []Row `json:"today"`
	Ever    []Row `json:"ever"`
	Players int64 `json:"players"` // different people today, give or take 1%
}

// Mine is one player's own place. Rank 0 means they have not painted yet.
type Mine struct {
	Today int `json:"today"`
	Rank  int `json:"rank"`
}

// Named remembers what to call a player. Names are kept here and not in the log,
// so that they can be forgotten.
func (b Board) Named(ctx context.Context, id, name string) error {
	return b.Redis.HSet(ctx, b.names(), id, name).Err()
}

func (b Board) Top(ctx context.Context, n int) (Table, error) {
	day := tally.Today()
	pipe := b.Redis.Pipeline()
	d := pipe.ZRevRangeWithScores(ctx, b.day(day), 0, int64(n-1))
	e := pipe.ZRevRangeWithScores(ctx, b.all(), 0, int64(n-1))
	count := pipe.PFCount(ctx, b.players(day))
	if _, err := pipe.Exec(ctx); err != nil {
		return Table{}, err
	}
	t := Table{Players: count.Val()}
	var err1, err2 error
	t.Today, err1 = b.rows(ctx, d.Val())
	t.Ever, err2 = b.rows(ctx, e.Val())
	return t, errors.Join(err1, err2)
}

func (b Board) rows(ctx context.Context, zs []redis.Z) ([]Row, error) {
	rows := []Row{}
	if len(zs) == 0 {
		return rows, nil
	}
	ids := make([]string, len(zs))
	for i, z := range zs {
		ids[i], _ = z.Member.(string)
	}
	pipe := b.Redis.Pipeline()
	names, teams := pipe.HMGet(ctx, b.names(), ids...), pipe.HMGet(ctx, b.teams(), ids...)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	for i, z := range zs {
		name, ok := names.Val()[i].(string)
		if !ok { // Redis was wiped and they have not been back since
			name = "Player " + ids[i][:min(4, len(ids[i]))]
		}
		text, _ := teams.Val()[i].(string)
		team, _ := strconv.Atoi(text)
		rows = append(rows, Row{Name: name, Team: team, Pixels: int(z.Score)})
	}
	return rows, nil
}

func (b Board) Mine(ctx context.Context, id string) (Mine, error) {
	got, err := b.Redis.ZRevRankWithScore(ctx, b.day(tally.Today()), id).Result()
	if errors.Is(err, redis.Nil) {
		return Mine{}, nil
	}
	return Mine{Today: int(got.Score), Rank: int(got.Rank) + 1}, err
}

// Name returns what a player calls themselves, or nothing if we do not know.
func (b Board) Name(ctx context.Context, id string) string {
	return b.Redis.HGet(ctx, b.names(), id).Val()
}
