// Command lookout visits the game like a player would, and sends a message when it
// stops working and when it works again.
//
// It runs next to the game, so it cannot tell you that the whole server is gone. For
// that you need someone to look from outside.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/njeri-max/pixel-siege/internal/lookout"
)

func main() {
	site := flag.String("site", "localhost", "address of the game, as in the browser")
	via := flag.String("via", "", "connect here instead of looking the address up")
	every := flag.Duration("every", 15*time.Second, "how often to look")
	after := flag.Int("after", 3, "failures in a row before it counts as down")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	url := os.Getenv("ALERT_URL") // a secret: whoever has it can send you messages
	if url == "" {
		slog.Warn("ALERT_URL is not set, so problems only show up in this log")
	}
	l := &lookout.Lookout{Site: *site, After: *after, Look: lookout.Visitor(*site, *via), Tell: lookout.Messenger(url)}
	for t := time.NewTicker(*every); ; {
		l.Once(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
