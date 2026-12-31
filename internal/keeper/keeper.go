// Package keeper makes one canvas node own the chunks it should. It compares what
// the ring says with what is written in etcd, and closes the gap. It keeps doing
// that forever, so nodes joining, leaving and dying are all the same problem.
package keeper

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/ring"
	"github.com/njeri-max/pixel-siege/internal/world"
)

// TTL is how long a node may be silent before the others take over. Shorter means
// faster failover, but also more false alarms when a node is only slow.
const TTL = 3 * time.Second

// settle gives nodes that start together time to sign in, so the first one does
// not grab everything only to give most of it back.
const settle = 300 * time.Millisecond

type Keeper struct {
	Coord *coord.Client
	Name  string
	Addr  string // where gateways can reach this node
	World *world.World
	Flush func(context.Context) error // sends queued updates to players

	owned map[int]uint64 // chunk -> epoch of our claim
}

// Run owns chunks until ctx ends, then hands them over before returning. The
// world must keep running until Run returns. It fails with coord.ErrLost if the
// others gave up on us; the safest thing then is to restart from scratch.
func (k *Keeper) Run(ctx context.Context) error {
	k.owned = map[int]uint64{}
	var lease *coord.Lease
	for {
		var err error
		if lease, err = k.Coord.Join(ctx, k.Name, k.Addr, TTL); err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		slog.Info("waiting for etcd", "err", err)
		time.Sleep(500 * time.Millisecond)
	}
	// Outlives ctx, as we must stay signed in while handing over.
	live, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	lost := make(chan error, 1)
	go func() { lost <- lease.Keep(live) }()

	time.Sleep(settle)
	states := make(chan coord.State, 1) // holds only the newest
	go k.Coord.Follow(live, func(s coord.State) {
		select {
		case <-states:
		default:
		}
		states <- s
	})
	for {
		select {
		case <-ctx.Done():
			k.leaveAll(live, lease)
			return nil
		case err := <-lost:
			return err
		case s := <-states:
			if err := k.reconcile(live, lease, s); err != nil {
				return err
			}
		}
	}
}

// plan works out what to do. It is a pure function, which makes it easy to test.
func plan(s coord.State, me string, owned map[int]uint64, holding func(int) bool) (claim, leave, drop []int) {
	var names []string
	for n := range s.Members {
		names = append(names, n)
	}
	want := ring.Assign(names, canvas.NumChunks)
	for id := range canvas.NumChunks {
		epoch, mine := owned[id]
		now := s.Claims[id]
		switch {
		case mine && epoch > s.Revision:
			// The state was read before we made this claim, so it says nothing.
		case mine && (now.Epoch != epoch || !holding(id)):
			drop = append(drop, id) // someone else has it now
		case mine && want[id] != me:
			leave = append(leave, id)
		case !mine && want[id] == me && (now.Node == "" || now.Node == me):
			// Free, or left behind by our own previous run.
			claim = append(claim, id)
		}
	}
	return claim, leave, drop
}

func (k *Keeper) reconcile(ctx context.Context, lease *coord.Lease, s coord.State) error {
	claim, leave, drop := plan(s, k.Name, k.owned, k.World.Holding)
	if len(drop) > 0 {
		slog.Warn("lost chunks", "count", len(drop))
		k.World.Drop(drop)
		for _, id := range drop {
			delete(k.owned, id)
		}
	}
	if len(leave) > 0 {
		k.leave(ctx, lease, leave)
	}
	if len(claim) == 0 {
		return nil
	}
	var mu sync.Mutex
	var got []world.Claim
	each(claim, func(id int) {
		epoch, clean, ok, err := lease.Claim(ctx, id, s.Claims[id])
		if err != nil {
			slog.Warn("claim failed, will retry", "chunk", id, "err", err)
		}
		if ok {
			mu.Lock()
			got = append(got, world.Claim{ID: id, Epoch: epoch, Clean: clean})
			mu.Unlock()
		}
	})
	for _, c := range got {
		k.owned[c.ID] = c.Epoch
	}
	if len(got) > 0 {
		slog.Info("claimed chunks", "new", len(got), "total", len(k.owned), "nodes", len(s.Members))
	}
	return k.World.Own(ctx, got)
}

// leave hands chunks over in an order that loses nothing: finish and save the
// pixels, tell the players, and only then let the next owner in.
func (k *Keeper) leave(ctx context.Context, lease *coord.Lease, ids []int) {
	lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tidy := map[int]bool{}
	for _, id := range k.World.Leave(lctx, ids) {
		tidy[id] = true
	}
	if err := k.Flush(lctx); err != nil {
		slog.Warn("players may have missed pixels", "err", err)
		clear(tidy)
	}
	each(ids, func(id int) {
		if err := lease.Release(ctx, id, k.owned[id], tidy[id]); err != nil {
			slog.Warn("could not release chunk", "chunk", id, "err", err)
		}
	})
	for _, id := range ids {
		delete(k.owned, id)
	}
	slog.Info("handed over chunks", "count", len(ids), "tidy", len(tidy), "left", len(k.owned))
}

func (k *Keeper) leaveAll(ctx context.Context, lease *coord.Lease) {
	if err := lease.SignOut(ctx); err != nil {
		slog.Warn("could not sign out", "err", err)
	}
	var ids []int
	for id := range k.owned {
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		k.leave(ctx, lease, ids)
	}
	lease.Revoke(ctx)
}

// each calls fn for every id, a few at a time.
func each(ids []int, fn func(id int)) {
	slots := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, id := range ids {
		slots <- struct{}{}
		wg.Go(func() { fn(id); <-slots })
	}
	wg.Wait()
}
