// Command canvas is one canvas node. It owns a share of the chunks: it saves
// their pixels to the event log, keeps them in memory and broadcasts changes.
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
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/node"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/ring"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/world"
)

var (
	name    = flag.String("name", "", "this node's name in -nodes")
	nodes   = flag.String("nodes", "", "every canvas node, as name=host:port,...")
	addr    = flag.String("addr", ":9000", "gRPC listen address")
	brokers = flag.String("brokers", "127.0.0.1:19092", "comma-separated Kafka brokers")
	topic   = flag.String("topic", "pixels", "event log topic")
	s3      = flag.String("s3", "127.0.0.1:8333", "S3 endpoint for snapshots")
	bucket  = flag.String("bucket", "snapshots", "S3 bucket for snapshots")
	redis   = flag.String("redis", "127.0.0.1:6379", "Redis address")
	every   = flag.Duration("snapshot-every", 10*time.Second, "time between snapshots")
)

func main() {
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("canvas node stopped", "node", *name, "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	peers, err := cluster.ParseNodes(*nodes)
	if err != nil {
		return err
	}
	var names []string
	for n := range peers {
		names = append(names, n)
	}
	chunks := ring.Owned(ring.Assign(names, canvas.NumChunks), *name)
	slog.Info("starting", "node", *name, "chunks", len(chunks))

	events, store, err := connect(ctx)
	if err != nil {
		return err
	}
	defer events.Close()
	rdb := bus.Connect(*redis)
	defer rdb.Close()

	batch := &hub.Batch{}
	w := world.New(events, store, chunks, batch.Add)
	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	srv := grpc.NewServer(grpc.KeepaliveEnforcementPolicy(
		keepalive.EnforcementPolicy{MinTime: cluster.Keepalive / 2, PermitWithoutStream: true}))
	pb.RegisterCanvasServer(srv, &node.Server{World: w})

	// The first part to fail stops all the others.
	var wg sync.WaitGroup
	wg.Go(func() { stop(w.Run(ctx)) })
	wg.Go(func() { stop(srv.Serve(lis)) })
	wg.Go(func() { w.SaveEvery(ctx, *every) })
	wg.Go(func() {
		for !w.Ready() && ctx.Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
		bus.PublishPixels(ctx, rdb, *name, 50*time.Millisecond, batch.Take)
	})
	<-ctx.Done()
	srv.Stop()
	wg.Wait()
	if err := context.Cause(ctx); err != context.Canceled {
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
