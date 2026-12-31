// Package limit is a token bucket: a bucket holds up to Max tokens and refills at
// a steady rate, and everything you do costs one. It allows short bursts but not
// a sustained flood.
package limit

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/njeri-max/pixel-siege/internal/breaker"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

// Bucket describes how generous a limit is.
type Bucket struct {
	Max  float64 // the largest burst
	Rate float64 // tokens per second
}

// Result says whether a request may go ahead.
type Result struct {
	OK   bool
	Left float64
	Wait time.Duration // when refused, how long until it could work
}

// Limiter takes cost tokens from the bucket called key. A cost of 0 just looks.
type Limiter interface {
	Take(ctx context.Context, key string, b Bucket, cost float64) Result
}

// take is the whole algorithm. Nothing refills buckets in the background: we work
// out what would have dripped in since the last time.
func take(left float64, idle time.Duration, b Bucket, cost float64) Result {
	left = min(b.Max, left+max(0, idle.Seconds())*b.Rate)
	if left >= cost {
		return Result{OK: true, Left: left - cost}
	}
	return Result{Left: left, Wait: time.Duration(math.Ceil((cost - left) / b.Rate * float64(time.Second)))}
}

// Memory keeps buckets in this process, so each server has its own count.
type Memory struct {
	mu      sync.Mutex
	buckets map[string]level
	swept   time.Time
	now     func() time.Time
}

type level struct {
	left float64
	at   time.Time
	full time.Time // from then on it is no different from a new one
}

func NewMemory() *Memory { return &Memory{buckets: map[string]level{}, now: time.Now} }

func (m *Memory) Take(_ context.Context, key string, b Bucket, cost float64) Result {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if now.Sub(m.swept) > time.Minute { // forget full buckets, or we would grow forever
		for k, l := range m.buckets {
			if now.After(l.full) {
				delete(m.buckets, k)
			}
		}
		m.swept = now
	}
	l, ok := m.buckets[key]
	if !ok {
		l = level{left: b.Max, at: now}
	}
	r := take(l.left, now.Sub(l.at), b, cost)
	m.buckets[key] = level{r.Left, now, now.Add(time.Duration((b.Max - r.Left) / b.Rate * float64(time.Second)))}
	return r
}

// script is take, run inside Redis. Reading and then writing from here would let
// two gateways both spend the last token; Redis runs a script without letting
// anyone else in between. It also uses the clock of Redis, so gateways whose
// clocks disagree still agree about the ink.
var script = redis.NewScript(`
local max, rate, cost = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local t = redis.call('TIME')
local now = t[1] + t[2] / 1e6
local was = redis.call('HMGET', KEYS[1], 'left', 'at')
local left = tonumber(was[1]) or max
left = math.min(max, left + math.max(0, now - (tonumber(was[2]) or now)) * rate)
local ok = 0
if left >= cost then ok = 1; left = left - cost end
if cost > 0 then
  redis.call('HSET', KEYS[1], 'left', string.format('%.6f', left), 'at', string.format('%.6f', now))
  redis.call('EXPIRE', KEYS[1], math.ceil(max / rate) + 1)
end
return {ok, string.format('%.6f', left)}
`)

const (
	redisPatience = 100 * time.Millisecond
	redisBreak    = time.Second
)

// Redis keeps one bucket per key for all servers together. If Redis cannot be
// reached it counts locally instead: a player spread over several gateways gets a
// little more than their share, which beats nobody being able to play.
type Redis struct {
	rdb   *redis.Client
	local *Memory
	watch breaker.Breaker
}

func NewRedis(addr string) *Redis {
	return &Redis{local: NewMemory(), watch: breaker.Breaker{Failures: 1, Rest: redisBreak}, rdb: redis.NewClient(&redis.Options{Addr: addr,
		// Players are waiting, so a slow answer is as bad as no answer.
		MaxRetries: -1, DialTimeout: redisPatience, ReadTimeout: redisPatience, WriteTimeout: redisPatience,
		ContextTimeoutEnabled: true})}
}

func (l *Redis) Close() error { return l.rdb.Close() }

func (l *Redis) Take(ctx context.Context, key string, b Bucket, cost float64) Result {
	if !l.watch.Allow() {
		telemetry.LocalInk.Inc()
		return l.local.Take(ctx, key, b, cost)
	}
	rctx, cancel := context.WithTimeout(ctx, redisPatience)
	defer cancel()
	got, err := script.Run(rctx, l.rdb, []string{"bucket:" + key}, b.Max, b.Rate, cost).Slice()
	if err == nil && len(got) == 2 {
		ok, _ := got[0].(int64)
		text, _ := got[1].(string)
		var left float64
		if left, err = strconv.ParseFloat(text, 64); err == nil {
			l.watch.Done(true)
			r := Result{OK: ok == 1, Left: left}
			if !r.OK {
				r.Wait = take(left, 0, b, cost).Wait
			}
			return r
		}
	}
	if ctx.Err() == nil {
		l.watch.Done(false)
		slog.Warn("limits are counted locally for now", "err", err)
	}
	return l.local.Take(ctx, key, b, cost)
}
