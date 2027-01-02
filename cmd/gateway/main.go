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

	"google.golang.org/grpc"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/breaker"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/cluster"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/fleet"
	"github.com/njeri-max/pixel-siege/internal/guard"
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
	control := flag.Bool("control", false, "serve the control room, where anyone can break things")
	public := flag.Bool("public", false, "strict limits per network address, for a game on the internet")
	full := flag.Int("max-players", 1500, "players this gateway takes at most (0 = no limit)")
	waiting := flag.Int64("max-waiting", 2000, "pixels that may be waiting to be saved (0 = no limit)")
	flag.Parse()
	defer telemetry.Start("gateway", *metrics)()
	if *name == "" {
		*name, _ = os.Hostname()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *public && *control {
		slog.Error("-public and -control do not go together: strangers would get to break things")
		os.Exit(1)
	}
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
	banned := &guard.Bans{}
	go banned.Follow(ctx, notes)
	rdb := bus.Connect(*redis)
	defer rdb.Close()

	me := &fleet.Member{Redis: rdb, Service: "gateway", Name: *name}
	me.StayDown(ctx)
	limits := limit.NewRedis(*redis)
	defer limits.Close()

	h := hub.New()
	s := &api.Server{World: c, Hub: h, WebDir: *web, Auth: signer, Limits: limits, Ink: ink, Follow: *follow, MaxPlayers: *full, MaxWaiting: *waiting, Owners: c.Owners, BehindProxy: *proxy, Banned: banned.Has,
		Scores: scores.Board{Redis: rdb, Prefix: *board}}
	if *public {
		s.Strict = &api.Public
	}
	if *control {
		s.Fleet = fleet.Control{Redis: rdb}
	}
	// Everybody's browser asks for their coins every few seconds. With a sick shop
	// all of those would wait for a timeout.
	guard := &breaker.Breaker{Failures: 5, Rest: 2 * time.Second, Changed: func(st breaker.State) {
		slog.Warn("shop breaker", "state", st)
		telemetry.ShopOpen.Set(map[breaker.State]float64{breaker.Open: 1, breaker.Trying: 1}[st])
	}}
	me.Facts = func() map[string]any {
		return map[string]any{"players": h.Online(), "saved": s.Stats.Saved.Load(), "fast": s.Stats.Fast.Load(),
			"bad": s.Stats.Bad.Load(), "shop": guard.State()}
	}
	if *store != "" {
		conn, err := cluster.Dial(*store, grpc.WithChainUnaryInterceptor(guard.Interceptor))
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
	go me.Run(ctx)
	go bus.PublishPresence(ctx, rdb, *name, h.Online)
	slog.Info("gateway is up", "name", *name, "addr", *addr)
	if err := api.Serve(ctx, *addr, s.Handler()); err != nil {
		slog.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}
