// Command canvas is one canvas node. It owns a share of the chunks: it saves
// their pixels to the event log, keeps them in memory and broadcasts changes.
// Which chunks it owns changes by itself as other nodes come and go.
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
	"github.com/njeri-max/pixel-siege/internal/keeper"
	"github.com/njeri-max/pixel-siege/internal/node"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
	"github.com/njeri-max/pixel-siege/internal/world"
)

var (
	name    = flag.String("name", "", "unique name (default: hostname)")
	addr    = flag.String("addr", ":9000", "gRPC listen address")
	reach   = flag.String("advertise", "", "address gateways should use (default: name:9000)")
	etcd    = flag.String("etcd", "127.0.0.1:2379", "comma-separated etcd endpoints")
	prefix  = flag.String("prefix", "/siege", "etcd key prefix")
	brokers = flag.String("brokers", "127.0.0.1:19092", "comma-separated Kafka brokers")
	topic   = flag.String("topic", "pixels", "event log topic")
	s3      = flag.String("s3", "127.0.0.1:8333", "S3 endpoint for snapshots")
	bucket  = flag.String("bucket", "snapshots", "S3 bucket for snapshots")
	redis   = flag.String("redis", "127.0.0.1:6379", "Redis address")
	every   = flag.Duration("snapshot-every", 10*time.Second, "time between snapshots")
	metrics = flag.String("metrics", "", "address to serve metrics on (empty: none)")
)

func main() {
	flag.Parse()
	defer telemetry.Start("canvas", *metrics)()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("canvas node stopped", "node", *name, "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	if *name == "" {
		*name, _ = os.Hostname()
	}
	if *reach == "" {
		*reach = *name + ":9000"
	}
	rdb := bus.Connect(*redis)
	defer rdb.Close()
	me := &fleet.Member{Redis: rdb, Service: "canvas", Name: *name}
	me.StayDown(ctx)
	events, store, err := connect(ctx)
	if err != nil {
		return err
	}
	defer events.Close()
	notes, err := coord.Connect(strings.Split(*etcd, ","), *prefix)
	if err != nil {
		return err
	}
	defer notes.Close()

	out := bus.NewOutbox(rdb, *name)
	w := world.New(events, store, world.Hooks{Pixel: out.Add, Ready: func(id int, epoch uint64, tidy bool) {
		if !tidy {
			out.Resync(id, epoch)
		}
	}})
	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(telemetry.Server, me.Faults.Interceptor), grpc.KeepaliveEnforcementPolicy(
		keepalive.EnforcementPolicy{MinTime: cluster.Keepalive / 2, PermitWithoutStream: true}))
	pb.RegisterCanvasServer(srv, &node.Server{World: w, Faults: &me.Faults})

	// When asked to stop, the keeper needs everything else to keep working while it
	// hands its chunks over. So ctx stops the keeper, and the keeper stops the rest.
	live, stop := context.WithCancelCause(context.WithoutCancel(ctx))
	keeping, leave := context.WithCancel(ctx)
	defer leave()
	var wg sync.WaitGroup
	wg.Go(func() { stop(w.Run(live)); leave() })
	wg.Go(func() { stop(srv.Serve(lis)); leave() })
	wg.Go(func() {
		for ; live.Err() == nil; time.Sleep(time.Second) {
			telemetry.Chunks.Set(float64(w.Count()))
		}
	})
	me.Facts = func() map[string]any { return map[string]any{"chunks": w.Count()} }
	wg.Go(func() { me.Run(live) })
	wg.Go(func() { w.SaveEvery(live, *every) })
	wg.Go(func() { out.Run(live, 50*time.Millisecond) })
	slog.Info("canvas node is up", "node", *name, "addr", *reach)

	k := &keeper.Keeper{Coord: notes, Name: *name, Addr: *reach, World: w, Flush: out.Flush}
	stop(k.Run(keeping)) // keeps the first cause, if something else failed before
	srv.Stop()
	wg.Wait()
	if err := context.Cause(live); err != context.Canceled {
		return err
	}
	return nil
}

// connect waits up to a minute for the infrastructure to come up.
func connect(ctx context.Context) (eventlog.Log, snapshot.Store, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	store, err := snapshot.NewS3(*s3, *bucket, os.Getenv("S3_ACCESS_KEY"), os.Getenv("S3_SECRET_KEY"))
	if err != nil {
		return nil, nil, err
	}
	for {
		if err = store.EnsureBucket(ctx); err == nil {
			break
		}
		slog.Info("waiting for object storage", "err", err)
		select {
		case <-ctx.Done():
			return nil, nil, err
		case <-time.After(time.Second):
		}
	}
	events, err := eventlog.OpenKafka(ctx, strings.Split(*brokers, ","), *topic, canvas.NumChunks)
	if err != nil {
		return nil, nil, err
	}
	return events, store, nil
}
