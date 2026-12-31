//go:build integration

package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/njeri-max/pixel-siege/internal/fleet"
)

func (g *game) fleet() (v struct {
	Servers []fleet.Server
	Owners  []string
}) {
	if resp, err := http.Get(g.url("/api/fleet")); err == nil {
		json.NewDecoder(resp.Body).Decode(&v)
		resp.Body.Close()
	}
	return v
}

func (g *game) order(service, name, do string, amount, seconds int) int {
	g.t.Helper()
	req, _ := http.NewRequest("POST", g.url("/api/chaos"), strings.NewReader(
		fmt.Sprintf(`{"service":%q,"name":%q,"do":%q,"amount":%d,"seconds":%d}`, service, name, do, amount, seconds)))
	req.Header.Set("X-Control-Room", "yes")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestControlRoom(t *testing.T) {
	g := newGame(t)
	db, err := pgx.Connect(context.Background(), database())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{g.topic}.Sanitize()+" CASCADE")
		db.Close(context.Background())
	})
	g.start("shop")
	v := g.watch()
	stop := g.paint()
	g.healed()
	see := func(name string) (s fleet.Server) {
		for _, x := range g.fleet().Servers {
			if x.Name == name {
				s = x
			}
		}
		return s
	}
	g.eventually("everyone to report", func() bool {
		return see("gateway").Name != "" && see("shop").Name != "" && see("canvas-1").Facts["chunks"] != nil && slices.Contains(g.fleet().Owners, "canvas-1")
	})

	// Other websites cannot send the header, and nonsense is refused.
	if resp, err := http.Post(g.url("/api/chaos"), "application/json", strings.NewReader(`{"service":"shop","do":"crash"}`)); err != nil || resp.StatusCode != 403 {
		t.Errorf("an order without the header: %v %v", resp, err)
	}
	if c := g.order("shop", "shop", "slow", 1e6, 5); c != 400 {
		t.Errorf("an absurd order got %d", c)
	}

	// The shop hangs. At first people wait for it, then the breaker opens, and all
	// the while painting must not suffer.
	if c := g.order("shop", "shop", "slow", 3000, 20); c != 204 {
		t.Fatalf("order got %d", c)
	}
	g.eventually("the shop to be slow", func() bool { return see("shop").Slow == 3000 })
	painted := g.total()
	var slowest time.Duration
	g.eventually("the breaker to open", func() bool {
		begin := time.Now()
		g.me()
		slowest = max(slowest, time.Since(begin))
		return see("gateway").Facts["shop"] == "open"
	})
	var quick time.Duration
	for range 5 {
		begin := time.Now()
		g.me()
		quick = max(quick, time.Since(begin))
	}
	if quick > 200*time.Millisecond {
		t.Errorf("with the breaker open, answers still take %v", quick)
	}
	if g.total() < painted+300 {
		t.Error("a slow shop got in the way of painting")
	}
	g.order("shop", "shop", "heal", 0, 0)
	g.eventually("the breaker to close", func() bool { g.me(); return see("gateway").Facts["shop"] == "closed" })

	// One canvas node gets slow. It must stay in charge, and nothing may be lost.
	g.order("canvas", "canvas-1", "slow", 300, 2)
	time.Sleep(1500 * time.Millisecond)
	if n := see("canvas-1").Facts["chunks"]; n == 0.0 || n == nil {
		t.Error("a slow node lost its chunks")
	}
	// Then one is told to crash.
	loads := v.loads()
	g.order("canvas", "canvas-2", "crash", 0, 2)
	died := make(chan error, 1)
	go func() { died <- g.procs["canvas-2"].Wait() }()
	select {
	case err := <-died:
		if err == nil {
			t.Error("that was not a crash")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canvas-2 did not crash")
	}
	delete(g.procs, "canvas-2")
	g.start("canvas-2") // as Docker would, at once
	after := g.healed()
	if see("canvas-2").Name != "" && after < time.Second {
		t.Error("it should have stayed down for a while")
	}
	g.eventually("the viewer to reload", func() bool { return v.loads() > loads })
	g.settled()
	stop()
	g.verify(v, fmt.Sprintf("sick shop cost %v before the breaker opened and %v after; crash on order healed in %v",
		slowest.Round(time.Millisecond), quick.Round(time.Millisecond), after))
}
