// Command solo runs the whole game in one process and keeps it in memory. It is
// the quickest way to play; the real system is in cmd/gateway and cmd/canvas.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/historian"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/limit"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/world"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	web := flag.String("web", "web/dist", "built frontend directory")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	events := eventlog.NewMemory(canvas.NumChunks)
	h, batch := hub.New(), &hub.Batch{}
	w := world.New(events, &snapshot.Memory{}, world.Hooks{Pixel: batch.Add})
	signer, err := auth.NewSigner(auth.RandomKey())
	if err != nil {
		slog.Error("cannot start", "err", err)
		os.Exit(1)
	}
	s := &api.Server{World: w, Hub: h, WebDir: *web, Auth: signer, Limits: limit.NewMemory(), Ink: api.Ink}
	go w.Run(ctx)
	w.OwnAll(ctx, 1) // cannot fail with an empty log in memory
	go func() {
		for n := 0; ctx.Err() == nil; n++ {
			if b := batch.Take(); b != nil {
				h.Broadcast(hub.Message{Binary: true, Data: b})
			}
			if n%40 == 0 {
				s.Announce(h.Online())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	film := &historian.Film{Log: events}
	teller := &historian.Teller{Film: film, Every: 20 * time.Second}
	go film.Run(ctx)
	go teller.Run(ctx)
	mux := http.NewServeMux()
	mux.Handle("GET /api/timelapse", film)
	mux.Handle("GET /api/story", teller)
	mux.Handle("/", s.Handler())
	slog.Info("ready to play (the canvas is lost on exit)", "url", "http://"+*addr)
	if err := api.Serve(ctx, *addr, mux); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}
