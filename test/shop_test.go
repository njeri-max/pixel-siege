//go:build integration

package test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/record"
)

func database() string {
	return "postgres://siege:" + cmp.Or(os.Getenv("POSTGRES_PASSWORD"), "siege-local-only") + "@127.0.0.1:55432/siege"
}

type receipt struct {
	code   int
	Status string
	Coins  int64
	msg    string
}

func (g *game) buy(id, what string, x, y, team int) (r receipt) {
	req, _ := http.NewRequest("POST", g.url("/api/buy"), strings.NewReader(
		fmt.Sprintf(`{"id":%q,"item":%q,"x":%d,"y":%d,"team":%d}`, id, what, x, y, team)))
	req.Header = g.tag
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return receipt{}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	json.Unmarshal(body, &r)
	r.code, r.msg = resp.StatusCode, string(body)
	return r
}

// insist repeats an order until it is settled, as a browser would.
func (g *game) insist(id, what string, x, y, team int) (r receipt) {
	g.t.Helper()
	g.eventually("order "+id+" to settle", func() bool {
		r = g.buy(id, what, x, y, team)
		if r.code == 200 && r.Status != "pending" || r.code == 402 {
			return true
		}
		time.Sleep(300 * time.Millisecond) // there is a limit on purchases as well
		return false
	})
	return r
}

// A shop where everything goes wrong. Nobody may pay twice, pay for nothing, get
// anything for free, or spend coins they do not have.
func TestShop(t *testing.T) {
	g := newGame(t)
	ctx := context.Background()
	db, err := pgx.Connect(ctx, database())
	if err != nil {
		t.Fatal(err)
	}
	space := pgx.Identifier{g.topic}.Sanitize()
	t.Cleanup(func() { db.Exec(ctx, "DROP SCHEMA IF EXISTS "+space+" CASCADE"); db.Close(ctx) })
	g.start("shop")
	stop := g.paint()
	g.healed()
	coins := func() (n int64) {
		req, _ := http.NewRequest("GET", g.url("/api/me"), nil)
		req.Header = g.tag
		if resp, err := http.DefaultClient.Do(req); err == nil {
			var me struct{ Coins int64 }
			json.NewDecoder(resp.Body).Decode(&me)
			resp.Body.Close()
			n = me.Coins
		}
		return n
	}
	g.eventually("180 coins", func() bool { return coins() >= 180 })
	stop()
	time.Sleep(time.Second) // the last coins arrive
	had := coins()
	bomb, shield := int64(item.Catalog[item.Bomb].Price), int64(item.Catalog[item.Shield].Price)

	// Clicking madly: the same order ten times at once.
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { g.buy("same-order", item.Bomb, 128, 128, 1) }) // on a corner, so four chunks
	}
	wg.Wait()
	if r := g.insist("same-order", item.Bomb, 128, 128, 1); r.Status != "done" || coins() != had-bomb {
		t.Fatalf("ten clicks on one order: %+v, %d coins became %d", r, had, coins())
	}
	if px, err := g.canvas(); err != nil || px[128*1024+128] != 1 || px[120*1024+120] != 1 || px[136*1024+130] != 1 {
		t.Error("the bomb did not paint all four chunks", err)
	}
	if r := g.buy("same-order", item.Bomb, 500, 500, 1); r.code != 409 {
		t.Errorf("reusing an order id for something else: %+v", r)
	}
	time.Sleep(2 * time.Second) // let the purchase limit recover

	// A bomb on an enemy shield bounces, and the coins come back once.
	if r := g.insist("shield-one", item.Shield, 600, 600, 2); r.Status != "done" {
		t.Fatalf("shield: %+v", r)
	}
	if r := g.insist("bounce-one", item.Bomb, 600, 600, 1); r.Status != "refunded" || coins() != had-bomb-shield {
		t.Fatalf("bomb on a shield: %+v, %d coins", r, coins())
	}

	// Now with things breaking. More orders than there is money for.
	time.Sleep(2 * time.Second)
	begin := time.Now()
	var results sync.Map
	for i := range 16 {
		x, y := rand.IntN(500), rand.IntN(1024) // away from the shield
		wg.Go(func() {
			time.Sleep(time.Duration(i) * 150 * time.Millisecond)
			id := fmt.Sprintf("chaos-%03d", i)
			results.Store(id, g.insist(id, item.Bomb, x, y, 3))
		})
	}
	time.Sleep(400 * time.Millisecond)
	g.kill("shop")
	time.Sleep(200 * time.Millisecond)
	g.start("shop")
	g.start("shop-2") // two shops share the work
	time.Sleep(400 * time.Millisecond)
	g.kill("canvas-2")
	time.Sleep(500 * time.Millisecond)
	g.kill("shop")
	g.start("shop")
	wg.Wait()
	took := time.Since(begin).Round(100 * time.Millisecond)

	// Every order is settled one way or the other, and the log agrees.
	type order struct {
		status string
		price  int64
		landed int
	}
	orders := map[string]*order{}
	rows, err := db.Query(ctx, "SELECT id, status, price FROM "+space+".orders")
	if err != nil {
		t.Fatal(err)
	}
	var id, status string
	var price int64
	pgx.ForEachRow(rows, []any{&id, &status, &price}, func() error { orders[id] = &order{status: status, price: price}; return nil })
	first := map[string]bool{} // an order counts once in each chunk
	duplicates, shielded := 0, "bounce-one"
	g.log(func(chunk int, r record.Record) {
		if r.Item == "" {
			return
		}
		part := fmt.Sprint(r.Order, chunk)
		if first[part] {
			duplicates++
			return
		}
		first[part] = true
		if o := orders[r.Order]; o == nil {
			t.Errorf("%s was delivered but never paid", r.Order)
		} else if r.Item != item.Cancel && !strings.HasSuffix(r.Order, shielded) {
			o.landed++
		}
	})
	var spent, want, counts = int64(0), int64(0), map[string]int{}
	for id, o := range orders {
		counts[o.status]++
		if o.status == "done" {
			want += o.price
		}
		if o.status == "pending" || (o.status == "done") != (o.landed > 0) {
			t.Errorf("%s is %s but landed in %d chunks", id, o.status, o.landed)
		}
	}
	db.QueryRow(ctx, "SELECT spent FROM "+space+".wallets WHERE player = $1", g.me().ID).Scan(&spent)
	if spent != want || coins() != had-spent || had-spent < 0 {
		t.Errorf("spent %d, but the finished orders cost %d; %d coins left of %d", spent, want, coins(), had)
	}
	poor := 0
	results.Range(func(_, r any) bool {
		if r.(receipt).code == 402 {
			poor++
		}
		return true
	})
	if counts["done"] < 5 || poor == 0 {
		t.Errorf("not much of a test: %v, %d turned away", counts, poor)
	}
	t.Logf("16 orders in %v while killing the shop twice and a canvas node: %v, %d could not pay, %d repeated deliveries ignored, coins exact",
		took, counts, poor, duplicates)
}

func (g *game) me() (p auth.Player) {
	req, _ := http.NewRequest("GET", g.url("/api/me"), nil)
	req.Header = g.tag
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	json.NewDecoder(resp.Body).Decode(&p)
	return p
}
