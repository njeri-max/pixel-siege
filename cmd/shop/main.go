// Command shop turns painted pixels into coins and coins into bombs and shields.
// People can keep painting when it is down.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/cluster"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/fleet"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/shop"
	"github.com/njeri-max/pixel-siege/internal/tally"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

var (
	addr    = flag.String("addr", ":9100", "gRPC listen address")
	brokers = flag.String("brokers", "127.0.0.1:19092", "comma-separated Kafka brokers")
	topic   = flag.String("topic", "pixels", "event log topic")
	etcd    = flag.String("etcd", "127.0.0.1:2379", "comma-separated etcd endpoints")
	prefix  = flag.String("prefix", "/siege", "etcd key prefix")
	space   = flag.String("schema", "shop", "Postgres schema")
	redis   = flag.String("redis", "127.0.0.1:6379", "Redis address, for the control room")
	name    = flag.String("name", "", "unique name (default: hostname)")
	giveUp  = flag.Duration("give-up", 15*time.Second, "how long to try to deliver before refunding")
	metrics = flag.String("metrics", "", "address to serve metrics on (empty: none)")
)

func main() {
	flag.Parse()
	defer telemetry.Start("shop", *metrics)()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil && ctx.Err() == nil {
		slog.Error("shop stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	if *name == "" {
		*name, _ = os.Hostname()
	}
	rdb := bus.Connect(*redis)
	defer rdb.Close()
	me := &fleet.Member{Redis: rdb, Service: "shop", Name: *name}
	me.StayDown(ctx)
	go me.Run(ctx)
	store, err := open(ctx)
	if err != nil {
		return err
	}
	defer store.Close()
	opening, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	events, err := eventlog.OpenKafka(opening, strings.Split(*brokers, ","), *topic, canvas.NumChunks)
	if err != nil {
		return err
	}
	defer events.Close()
	notes, err := coord.Connect(strings.Split(*etcd, ","), *prefix)
	if err != nil {
		return err
	}
	defer notes.Close()
	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}

	ctx, stop := context.WithCancelCause(ctx)
	c := cluster.New(ctx)
	s := shop.New(store, c, *giveUp)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(telemetry.Server, me.Faults.Interceptor), grpc.KeepaliveEnforcementPolicy(
		keepalive.EnforcementPolicy{MinTime: cluster.Keepalive / 2, PermitWithoutStream: true}))
	pb.RegisterShopServer(srv, s)
	var wg sync.WaitGroup
	wg.Go(func() { notes.Follow(ctx, c.Update) })
	wg.Go(func() { s.Deliver(ctx) })
	wg.Go(func() { stop(srv.Serve(lis)) })
	wg.Go(func() {
		stop((&tally.Counter{Log: events, Store: store, Every: 500 * time.Millisecond}).Run(ctx))
	})
	slog.Info("shop is open", "addr", *addr)
	<-ctx.Done()
	srv.Stop()
	wg.Wait()
	return context.Cause(ctx)
}

// open waits up to a minute for the database.
func open(ctx context.Context) (*shop.Store, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		store, err := shop.Open(ctx, os.Getenv("DATABASE_URL"), *space)
		if err == nil {
			return store, nil
		}
		slog.Info("waiting for postgres", "err", err)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Second):
		}
	}
}
