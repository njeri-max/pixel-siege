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

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/cluster"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/hub"
)

func main() {
	name := flag.String("name", "", "unique name (default: hostname)")
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	web := flag.String("web", "web/dist", "built frontend directory")
	etcd := flag.String("etcd", "127.0.0.1:2379", "comma-separated etcd endpoints")
	prefix := flag.String("prefix", "/siege", "etcd key prefix")
	redis := flag.String("redis", "127.0.0.1:6379", "Redis address")
	flag.Parse()
	if *name == "" {
		*name, _ = os.Hostname()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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

	h := hub.New()
	s := &api.Server{World: c, Hub: h, WebDir: *web}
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
	go bus.PublishPresence(ctx, rdb, *name, h.Online)
	slog.Info("gateway is up", "name", *name, "addr", *addr)
	if err := api.Serve(ctx, *addr, s.Handler()); err != nil {
		slog.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}
