// Command historian serves the timelapse and the live commentary. It only reads
// the event log, so the game does not notice whether it is there.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/fleet"
	"github.com/njeri-max/pixel-siege/internal/historian"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

func main() {
	host, _ := os.Hostname()
	addr := flag.String("addr", "127.0.0.1:9300", "listen address")
	name := flag.String("name", host, "name in the control room")
	brokers := flag.String("brokers", "127.0.0.1:19092", "comma-separated Kafka brokers")
	topic := flag.String("topic", "pixels", "event log topic")
	redis := flag.String("redis", "127.0.0.1:6379", "Redis address")
	every := flag.Duration("every", 20*time.Second, "time between two lines of commentary")
	model := flag.String("model", "claude-opus-5-6", "Claude model, used if ANTHROPIC_API_KEY is set")
	perDay := flag.Int("lines-per-day", 200, "most lines to ask Claude for in a day; the rest are canned")
	metrics := flag.String("metrics", "", "address to serve metrics on (empty: none)")
	flag.Parse()
	defer telemetry.Start("historian", *metrics)()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rdb := bus.Connect(*redis)
	defer rdb.Close()
	me := &fleet.Member{Redis: rdb, Service: "historian", Name: *name}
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

	film := &historian.Film{Log: events}
	teller := &historian.Teller{Film: film, Every: *every, PerDay: *perDay}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		teller.Write = historian.Claude{Client: anthropic.NewClient(), Model: *model}.Write
		slog.Info("Claude is commentating", "model", *model, "lines per day", *perDay)
	}
	go teller.Run(ctx)
	go func() {
		if err := film.Run(ctx); ctx.Err() == nil {
			slog.Error("historian stopped", "err", err)
			os.Exit(1)
		}
	}()
	mux := http.NewServeMux()
	mux.Handle("GET /api/timelapse", film)
	mux.Handle("GET /api/story", teller)
	if err := api.Serve(ctx, *addr, mux); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}
