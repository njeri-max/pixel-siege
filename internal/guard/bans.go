// Package guard is for when players misbehave: it knows who is banned, who painted
// what, and how to put things back.
package guard

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Source is where bans are written down.
type Source interface {
	Bans(ctx context.Context) (map[string]string, error)
}

// Bans is a gateway's copy of the list, so that checking a pixel costs nothing.
type Bans struct {
	list atomic.Pointer[map[string]string]
}

func (b *Bans) Has(player string) bool {
	l := b.list.Load()
	if l == nil {
		return false
	}
	_, ok := (*l)[player]
	return ok
}

// Every is how long a ban takes to reach every gateway, at most.
const Every = 2 * time.Second

// Follow keeps the copy fresh until ctx ends. If the source is down we keep using
// the last list we saw.
func (b *Bans) Follow(ctx context.Context, from Source) {
	t := time.NewTicker(Every)
	defer t.Stop()
	for down := false; ; {
		l, err := from.Bans(ctx)
		if err == nil {
			b.list.Store(&l)
		}
		if (err != nil) != down && ctx.Err() == nil {
			down = err != nil
			slog.Warn("list of bans", "down", down, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
