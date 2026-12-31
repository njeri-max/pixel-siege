// Package bus carries live pixel updates from canvas nodes to every gateway over
// Redis pub/sub.
//
// Pub/sub is fast but forgetful: a gateway that is disconnected for a moment
// never hears what it missed. So batches are numbered. When a gateway sees a gap,
// it knows its players are out of date and makes them reload the canvas.
package bus

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/pb"
)

const (
	pixels   = "pixels"
	presence = "presence"
	// Nodes speak at least this often, so a gap is noticed on a quiet canvas too.
	heartbeat = time.Second
	// A gateway that has been silent this long no longer counts as online.
	forget = 5 * time.Second
)

func Connect(addr string) *redis.Client { return redis.NewClient(&redis.Options{Addr: addr}) }

// Outbox collects a node's updates and sends them in numbered batches.
type Outbox struct {
	rdb *redis.Client

	mu       sync.Mutex
	sections map[int]*pb.Section

	sendMu sync.Mutex // one batch at a time, so numbers leave in order
	batch  pb.Batch
	last   time.Time
}

func NewOutbox(rdb *redis.Client, node string) *Outbox {
	return &Outbox{rdb: rdb, sections: map[int]*pb.Section{},
		batch: pb.Batch{Node: node, Boot: strconv.FormatInt(time.Now().UnixNano(), 36)}}
}

// section must be called with mu held.
func (o *Outbox) section(chunk int, epoch uint64) *pb.Section {
	s := o.sections[chunk]
	if s == nil || s.Epoch != epoch {
		s = &pb.Section{Chunk: uint32(chunk), Epoch: epoch}
		o.sections[chunk] = s
	}
	return s
}

// Add queues a pixel. It never waits for the network.
func (o *Outbox) Add(e canvas.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.section(e.Chunk, e.Epoch)
	s.Updates = hub.AppendUpdate(s.Updates, e)
}

// Resync asks gateways to have players reload.
func (o *Outbox) Resync(chunk int, epoch uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.section(chunk, epoch).Resync = true
}

// Flush sends whatever is queued, or a heartbeat if it has been quiet.
func (o *Outbox) Flush(ctx context.Context) error {
	o.sendMu.Lock()
	defer o.sendMu.Unlock()
	o.mu.Lock()
	sections := o.sections
	if len(sections) > 0 {
		o.sections = map[int]*pb.Section{}
	}
	o.mu.Unlock()
	if len(sections) == 0 && time.Since(o.last) < heartbeat {
		return nil
	}
	o.batch.Sections = slices.Collect(maps.Values(sections))
	// Count the batch even if sending fails: that is what makes the gap visible.
	o.batch.Number++
	o.last = time.Now()
	data, err := proto.Marshal(&o.batch)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return o.rdb.Publish(ctx, pixels, data).Err()
}

// Run flushes on every tick until ctx ends.
func (o *Outbox) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := o.Flush(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("could not broadcast updates", "err", err)
			}
		}
	}
}

// Inbox decides what a gateway should do with each batch.
type Inbox struct {
	last map[string]*pb.Batch
	mu   sync.Mutex
	// The newest claim seen on each chunk. A node that was frozen may send old
	// updates when it wakes up, and those must not reach players.
	epochs [canvas.NumChunks]uint64
}

// Saw notes a claim learned from elsewhere, so older updates are skipped sooner.
func (in *Inbox) Saw(chunk int, epoch uint64) {
	in.mu.Lock()
	in.epochs[chunk] = max(in.epochs[chunk], epoch)
	in.mu.Unlock()
}

// Open returns the updates to pass on, and whether players must reload because
// some were lost.
func (in *Inbox) Open(b *pb.Batch) (updates []byte, reload bool) {
	if in.last == nil {
		in.last = map[string]*pb.Batch{}
	}
	prev := in.last[b.Node]
	in.last[b.Node] = &pb.Batch{Boot: b.Boot, Number: b.Number}
	// A restarted node counts from 1 again. If it crashed, whoever takes over its
	// chunks asks for a resync, so a new boot is not a gap.
	reload = prev != nil && prev.Boot == b.Boot && b.Number != prev.Number+1
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, s := range b.Sections {
		if s.Chunk >= canvas.NumChunks || s.Epoch < in.epochs[s.Chunk] {
			continue
		}
		in.epochs[s.Chunk] = s.Epoch
		updates = append(updates, s.Updates...)
		reload = reload || s.Resync
	}
	return updates, reload
}

// Listener is what a gateway does with what it hears.
type Listener struct {
	Inbox   *Inbox
	Updates func(data []byte) // live pixels to pass on
	Reload  func()            // some were lost
	Online  func(total int)   // players across all gateways
}

// Listen follows the bus until ctx ends. started is closed once the subscription
// is active, before which it is not safe to let players in.
func Listen(ctx context.Context, rdb *redis.Client, l Listener, started chan<- struct{}) {
	sub := rdb.Subscribe(ctx, pixels, presence)
	defer sub.Close()
	for confirmed := 0; confirmed < 2; { // one for each channel
		if _, err := sub.Receive(ctx); err == nil {
			confirmed++
		} else if ctx.Err() != nil {
			return
		} else {
			slog.Info("waiting for redis", "err", err)
			time.Sleep(500 * time.Millisecond)
		}
	}
	close(started)

	type seen struct {
		n  int
		at time.Time
	}
	gateways := map[string]seen{}
	ch := sub.ChannelWithSubscriptions() // reconnects and resubscribes by itself
	for {
		var got any
		select {
		case <-ctx.Done():
			return
		case got = <-ch:
		}
		if got == nil {
			return
		}
		m, ok := got.(*redis.Message)
		if !ok { // subscribed again, so we were cut off for a while
			slog.Warn("reconnected to redis, players will reload")
			l.Reload()
			continue
		}
		if m.Channel == presence {
			id, count, _ := strings.Cut(m.Payload, " ")
			n, _ := strconv.Atoi(count)
			gateways[id] = seen{n, time.Now()}
			total := 0
			for id, s := range gateways {
				if time.Since(s.at) > forget {
					delete(gateways, id)
					continue
				}
				total += s.n
			}
			l.Online(total)
			continue
		}
		var b pb.Batch
		if err := proto.Unmarshal([]byte(m.Payload), &b); err != nil {
			slog.Error("unreadable batch", "err", err)
			l.Reload()
			continue
		}
		updates, reload := l.Inbox.Open(&b)
		if len(updates) > 0 {
			l.Updates(updates)
		}
		if reload {
			slog.Warn("missed updates, players will reload", "node", b.Node)
			l.Reload()
		}
	}
}

// PublishPresence reports this gateway's player count until ctx ends.
func PublishPresence(ctx context.Context, rdb *redis.Client, gateway string, online func() int) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rdb.Publish(ctx, presence, gateway+" "+strconv.Itoa(online())) // next tick retries
		}
	}
}
