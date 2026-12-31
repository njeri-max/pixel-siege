//go:build integration

package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/limit"
	"github.com/njeri-max/pixel-siege/internal/record"
)

// Many requests for the same bucket at the same moment, through two servers.
func TestBucketIsExactAcrossServers(t *testing.T) {
	a, b := limit.NewRedis(redis), limit.NewRedis(redis)
	defer a.Close()
	defer b.Close()
	key, bucket := "test:"+auth.NewID(), limit.Bucket{Max: 60, Rate: .01}
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := range 40 {
		l := []limit.Limiter{a, b}[i%2]
		wg.Go(func() {
			for range 10 {
				if l.Take(context.Background(), key, bucket, 1).OK {
					allowed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := allowed.Load(); n != 60 {
		t.Errorf("400 tries through two servers got %d tokens, want exactly 60", n)
	}
}

// A player floods both gateways at once, from several connections.
func TestGreedyPlayer(t *testing.T) {
	g := newGame(t)
	g.kill("gateway")
	g.ink = "12" // a burst of 12, then 12 a second
	g.start("gateway")
	g.start("gateway-2")
	g.waitReady()
	var tag http.Header
	g.eventually("to join", func() bool { tag = g.join("Greedy"); return tag != nil })
	ready := func() bool {
		resp, err := http.Get("http://" + g.addrs["gateway-2"] + "/readyz")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil && resp.StatusCode == 200
	}
	g.eventually("the second gateway", ready)

	const secs = 4
	var acked, dry atomic.Int64
	ctx, cancel := context.WithTimeout(context.Background(), secs*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range 6 {
		name := []string{"gateway", "gateway-2"}[i%2]
		wg.Go(func() {
			conn, _, err := websocket.Dial(ctx, "http://"+g.addrs[name]+"/ws", &websocket.DialOptions{HTTPHeader: tag})
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.CloseNow()
			conn.SetReadLimit(1 << 20)
			go func() {
				for n := 0; ctx.Err() == nil; n++ {
					conn.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `{"t":"place","id":"%d","x":%d,"y":%d,"team":1}`, n, n%canvas.Size, i))
					time.Sleep(2 * time.Millisecond)
				}
			}()
			for {
				kind, data, err := conn.Read(ctx)
				if err != nil {
					return
				}
				var r api.Reply
				if kind == websocket.MessageText && json.Unmarshal(data, &r) == nil {
					if r.T == "ack" {
						acked.Add(1)
					} else if r.Msg == api.OutOfInk {
						dry.Add(1)
					}
				}
			}
		})
	}
	wg.Wait()
	most := int64(12 + 12*secs)
	if n := acked.Load(); n > most+1 || n < most*3/4 {
		t.Errorf("%d pixels got through, want about %d", n, most)
	}
	t.Logf("6 connections on 2 gateways for %d s: %d pixels through (limit %d), %d refused", secs, acked.Load(), most, dry.Load())
}

// log calls fn for every record that counts, straight from the event log.
func (g *game) log(fn func(chunk int, r record.Record)) {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	log, err := eventlog.OpenKafka(ctx, []string{broker}, g.topic, canvas.NumChunks)
	if err != nil {
		g.t.Fatal(err)
	}
	defer log.Close()
	_, end, err := log.Bounds(ctx)
	if err != nil {
		g.t.Fatal(err)
	}
	from, left := map[int]int64{}, int64(0)
	for id, e := range end {
		if e > 0 {
			from[id] = 0
			left += e
		}
	}
	latest := map[int]uint64{}
	f := log.Follow()
	f.Add(from)
	f.Run(ctx, func(id int, off int64, data []byte) {
		if off >= end[id] {
			return
		}
		if r, err := record.Decode(data); err != nil {
			g.t.Error(err)
		} else {
			if r.Counts(latest[id]) {
				fn(id, r)
			}
			latest[id] = max(latest[id], r.Epoch)
		}
		if left--; left == 0 {
			cancel()
		}
	})
	if left > 0 {
		g.t.Fatalf("%d records were not read", left)
	}
}

// truth counts a player's pixels.
func (g *game) truth(player string) (n int) {
	g.log(func(_ int, r record.Record) {
		if r.Pixel() && r.Player == player {
			n++
		}
	})
	return n
}

// The leaderboard must be exact after its service is killed again and again, runs
// twice at the same time, and loses everything it had stored.
func TestScoresAreExact(t *testing.T) {
	g := newGame(t)
	rdb := bus.Connect(redis)
	defer rdb.Close()
	ctx, prefix := context.Background(), g.topic+":"
	wipe := func() {
		rdb.Del(ctx, prefix+"positions", prefix+"all", prefix+"day:"+time.Now().UTC().Format("2006-01-02"))
	}
	defer wipe()

	stop := g.paint()
	g.healed()
	me := g.me()
	exact := func(what string) {
		t.Helper()
		want, got, daily := g.truth(me.ID), 0.0, 0.0
		g.eventually(what, func() bool {
			got = rdb.ZScore(ctx, prefix+"all", me.ID).Val()
			daily = rdb.ZScore(ctx, prefix+"day:"+time.Now().UTC().Format("2006-01-02"), me.ID).Val()
			return int(got) >= want
		})
		time.Sleep(time.Second) // counting anything twice would show up now
		got = rdb.ZScore(ctx, prefix+"all", me.ID).Val()
		if int(got) != want || int(daily) != want || want < len(g.acked) || want == 0 {
			t.Errorf("%s: board says %v (today %v), log says %d, player was promised %d", what, got, daily, want, len(g.acked))
		}
		t.Logf("%s: exactly %d", what, want)
	}

	for range 5 {
		g.start("scores")
		time.Sleep(400 * time.Millisecond)
		g.kill("scores")
	}
	g.start("scores")
	g.start("scores-2")
	g.kill("canvas-2") // leaves claims, and maybe fenced pixels, in the log
	g.healed()
	stop()
	exact("killed 5 times, then two copies at once")
	wipe()
	exact("rebuilt from nothing while nobody painted")
	g.kill("scores-2")
	if p := rdb.PFCount(ctx, prefix+"players:"+time.Now().UTC().Format("2006-01-02")).Val(); p != 1 {
		t.Errorf("%d painters today, want 1", p)
	}
}
