// Command server runs the game. Without -brokers it keeps everything in memory;
// with it, every pixel is stored in the event log before it is acknowledged.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/world"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	web := flag.String("web", "web/dist", "built frontend directory")
	brokers := flag.String("brokers", "", "comma-separated Kafka brokers (empty = in memory)")
	topic := flag.String("topic", "pixels", "event log topic")
	s3 := flag.String("s3", "127.0.0.1:8333", "S3 endpoint for snapshots, used with -brokers")
	bucket := flag.String("bucket", "snapshots", "S3 bucket for snapshots")
	every := flag.Duration("snapshot-every", 10*time.Second, "time between snapshots")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var events eventlog.Log = eventlog.NewMemory(canvas.NumChunks)
	var store snapshot.Store = &snapshot.Memory{}
	if *brokers != "" {
		var err error
		events, store, err = connect(ctx, strings.Split(*brokers, ","), *topic, *s3, *bucket)
		if err != nil {
			slog.Error("cannot start", "err", err)
			os.Exit(1)
		}
	} else {
		slog.Warn("no -brokers given: the canvas will be lost on exit")
	}

	h := hub.New()
	s := &api.Server{World: world.New(events, store, h.Publish), Hub: h, WebDir: *web}
	srv := &http.Server{Addr: *addr, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}

	// The first part to fail stops all the others.
	var failed error
	var once sync.Once
	fail := func(err error) {
		if err != nil && ctx.Err() == nil {
			once.Do(func() { failed = err })
		}
		stop()
	}
	var wg sync.WaitGroup
	wg.Go(func() { h.Run(ctx, 50*time.Millisecond) })
	wg.Go(func() { s.AnnounceOnline(ctx, 2*time.Second) })
	wg.Go(func() { fail(s.World.Run(ctx)) })
	wg.Go(func() { s.World.SaveEvery(ctx, *every) })
	wg.Go(func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	})
	slog.Info("listening", "url", "http://"+*addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		fail(err)
	}
	wg.Wait()
	events.Close()
	if failed != nil {
		slog.Error("server stopped", "err", failed)
		os.Exit(1)
	}
}

// connect waits up to a minute for the infrastructure to come up.
func connect(ctx context.Context, brokers []string, topic, s3, bucket string) (eventlog.Log, snapshot.Store, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	store, err := snapshot.NewS3(s3, bucket, os.Getenv("S3_ACCESS_KEY"), os.Getenv("S3_SECRET_KEY"))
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
	events, err := eventlog.OpenKafka(ctx, brokers, topic, canvas.NumChunks)
	if err != nil {
		return nil, nil, err
	}
	return events, store, nil
}
