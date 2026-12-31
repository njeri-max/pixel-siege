// Command swarm sends bots into the game and reports what they experienced. With
// -wait it stays idle until the control room asks for some.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/bots"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/fleet"
)

func main() {
	url := flag.String("url", "ws://127.0.0.1:8080/ws", "game WebSocket URL")
	n := flag.Int("bots", 40, "number of bots")
	rate := flag.Float64("rate", 5, "pixels per second per bot")
	dur := flag.Duration("for", 0, "how long to run (0 = until Ctrl-C)")
	wait := flag.Bool("wait", false, "wait for orders from the control room")
	redis := flag.String("redis", "127.0.0.1:6379", "Redis address, for -wait")
	flag.Parse()
	if *n < 1 || *rate <= 0 {
		fmt.Fprintln(os.Stderr, "-bots and -rate must be positive")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s := bots.Swarm{URL: *url, Bots: *n, Rate: *rate}
	if *wait {
		obey(ctx, s, *redis)
		return
	}
	if *dur > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *dur)
		defer cancel()
	}
	fmt.Println(s.Run(ctx))
}

// obey sends as many bots as the control room asks for. A new order replaces the
// one before it, and an order for none sends them home.
func obey(ctx context.Context, s bots.Swarm, redis string) {
	signer, err := auth.NewSigner(os.Getenv("TOKEN_KEY"))
	if err != nil {
		slog.Error("cannot start", "err", err)
		os.Exit(1)
	}
	s.Tag = func(name string) http.Header {
		h, err := signer.Header(auth.Player{ID: auth.NewID(), Name: name})
		if err != nil {
			slog.Error("could not make a tag", "err", err)
		}
		return h
	}
	rdb := bus.Connect(redis)
	defer rdb.Close()
	orders := make(chan fleet.Order, 8)
	playing := make(chan int, 1)
	playing <- 0
	m := &fleet.Member{Redis: rdb, Service: "swarm", Name: "swarm", Other: func(o fleet.Order) {
		select {
		case orders <- o:
		default:
		}
	}, Facts: func() map[string]any {
		n := <-playing
		playing <- n
		return map[string]any{"bots": n}
	}}
	go m.Run(ctx)
	home := func() {}
	defer func() { home() }()
	for {
		select {
		case <-ctx.Done():
			return
		case o := <-orders:
			home()
			mine, cancel := context.WithTimeout(ctx, time.Duration(o.Seconds)*time.Second)
			home = cancel
			<-playing
			playing <- o.Amount
			if o.Amount == 0 {
				continue
			}
			crowd := s
			crowd.Bots = o.Amount
			go func() {
				slog.Info(crowd.Run(mine))
				if mine.Err() == context.DeadlineExceeded { // otherwise a newer order set it
					<-playing
					playing <- 0
				}
			}()
		}
	}
}
