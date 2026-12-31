// Command gateway is what browsers talk to. It keeps no game state of its own,
// so there can be any number of them and any one can disappear.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/cluster"
	"github.com/njeri-max/pixel-siege/internal/hub"
)

func main() {
	name := flag.String("name", "", "unique name (default: hostname)")
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	web := flag.String("web", "web/dist", "built frontend directory")
	nodes := flag.String("nodes", "", "every canvas node, as name=host:port,...")
	redis := flag.String("redis", "127.0.0.1:6379", "Redis address")
	flag.Parse()
	if *name == "" {
		*name, _ = os.Hostname()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	addrs, err := cluster.ParseNodes(*nodes)
	if err != nil {
		slog.Error("cannot start", "err", err)
		os.Exit(2)
	}
	c, err := cluster.New(addrs)
	if err != nil {
		slog.Error("cannot start", "err", err)
		os.Exit(1)
	}
	rdb := bus.Connect(*redis)
	defer rdb.Close()

	h := hub.New()
	s := &api.Server{World: c, Hub: h, WebDir: *web}
	started := make(chan struct{})
	go c.Run(ctx)
	go bus.Listen(ctx, rdb, bus.Listener{
		Updates: func(b []byte) { h.Broadcast(hub.Message{Binary: true, Data: b}) },
		Missed:  h.DropAll,
		Online:  s.Announce,
	}, started)
	select { // letting players in before we can hear updates would leave them stale
	case <-started:
	case <-ctx.Done():
		return
	}
	go bus.PublishPresence(ctx, rdb, *name, h.Online)
	slog.Info("gateway is up", "name", *name, "addr", *addr)
	if err := api.Serve(ctx, *addr, s.Handler()); err != nil {
		slog.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}
