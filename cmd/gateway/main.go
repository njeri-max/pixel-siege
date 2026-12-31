// Command gateway is what browsers talk to. It keeps no game state of its own,
// so there can be any number of them and any one can disappear.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/cluster"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/limit"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/scores"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

func main() {
	name := flag.String("name", "", "unique name (default: hostname)")
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	web := flag.String("web", "web/dist", "built frontend directory")
	etcd := flag.String("etcd", "127.0.0.1:2379", "comma-separated etcd endpoints")
	prefix := flag.String("prefix", "/siege", "etcd key prefix")
	redis := flag.String("redis", "127.0.0.1:6379", "Redis address")
	board := flag.String("scores", "scores:", "Redis key prefix of the leaderboards")
	proxy := flag.Bool("behind-proxy", false, "believe X-Forwarded-For; only safe if nothing else can reach this server")
	ink := api.Ink
	flag.Float64Var(&ink.Max, "ink", ink.Max, "most ink a player can have")
	flag.Float64Var(&ink.Rate, "ink-rate", ink.Rate, "ink a player gets back every second")
	store := flag.String("shop", "", "address of the shop (empty: no shop)")
	follow := flag.Float64("follow", .01, "share of pixels to trace")
	metrics := flag.String("metrics", "", "address to serve metrics on (empty: none)")
	flag.Parse()
	defer telemetry.Start("gateway", *metrics)()
	if *name == "" {
		*name, _ = os.Hostname()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	signer, err := auth.NewSigner(os.Getenv("TOKEN_KEY"))
	if err != nil {
		slog.Error("TOKEN_KEY is missing or too short; `make up` creates one", "err", err)
		os.Exit(1)
	}
	notes, err := coord.Connect(strings.Split(*etcd, ","), *prefix)
	if err != nil {
		slog.Error("cannot start", "err", err)
		os.Exit(1)
	}
	defer notes.Close()
	c := cluster.New(ctx)
	inbox := &bus.Inbox{}
	go notes.Follow(ctx, func(s coord.State) {
		c.Update(s)
		for id, cl := range s.Claims {
			inbox.Saw(id, cl.Epoch)
		}
	})
	rdb := bus.Connect(*redis)
	defer rdb.Close()

	limits := limit.NewRedis(*redis)
	defer limits.Close()

	h := hub.New()
	s := &api.Server{World: c, Hub: h, WebDir: *web, Auth: signer, Limits: limits, Ink: ink, Follow: *follow, BehindProxy: *proxy,
		Scores: scores.Board{Redis: rdb, Prefix: *board}}
	if *store != "" {
		conn, err := cluster.Dial(*store)
		if err != nil {
			slog.Error("bad shop address", "err", err)
			os.Exit(1)
		}
		defer conn.Close()
		s.Shop = pb.NewShopClient(conn)
	}
	started := make(chan struct{})
	go bus.Listen(ctx, rdb, bus.Listener{
		Inbox:   inbox,
		Updates: func(b []byte) { h.Broadcast(hub.Message{Binary: true, Data: b}) },
		Reload:  h.Reload,
		Online:  s.Announce,
	}, started)
	select { // letting players in before we can hear updates would leave them stale
	case <-started:
	case <-ctx.Done():
		return
	}
	go func() {
		for ; ctx.Err() == nil; time.Sleep(time.Second) {
			telemetry.Players.Set(float64(h.Online()))
		}
	}()
	go bus.PublishPresence(ctx, rdb, *name, h.Online)
	slog.Info("gateway is up", "name", *name, "addr", *addr)
	if err := api.Serve(ctx, *addr, s.Handler()); err != nil {
		slog.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}
