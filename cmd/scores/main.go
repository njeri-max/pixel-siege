// Command scores reads the event log and keeps the leaderboards in Redis. The
// game does not wait for it: if it stops, the boards stand still and catch up later.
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

	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/fleet"
	"github.com/njeri-max/pixel-siege/internal/scores"
	"github.com/njeri-max/pixel-siege/internal/tally"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

func main() {
	brokers := flag.String("brokers", "127.0.0.1:19092", "comma-separated Kafka brokers")
	topic := flag.String("topic", "pixels", "event log topic")
	redis := flag.String("redis", "127.0.0.1:6379", "Redis address")
	prefix := flag.String("scores", "scores:", "Redis key prefix")
	metrics := flag.String("metrics", "", "address to serve metrics on (empty: none)")
	flag.Parse()
	defer telemetry.Start("scores", *metrics)()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rdb := bus.Connect(*redis)
	defer rdb.Close()
	host, _ := os.Hostname()
	me := &fleet.Member{Redis: rdb, Service: "scores", Name: host}
	me.StayDown(ctx)
	go me.Run(ctx)

	opening, cancel := context.WithTimeout(ctx, time.Minute)
	events, err := eventlog.OpenKafka(opening, strings.Split(*brokers, ","), *topic, canvas.NumChunks)
	cancel()
	if err != nil {
		slog.Error("cannot start", "err", err)
		os.Exit(1)
	}
	defer events.Close()

	c := &tally.Counter{Log: events, Store: scores.Board{Redis: rdb, Prefix: *prefix}, Every: 250 * time.Millisecond}
	if err := c.Run(ctx); err != nil {
		slog.Error("scores stopped", "err", err)
		os.Exit(1)
	}
}
