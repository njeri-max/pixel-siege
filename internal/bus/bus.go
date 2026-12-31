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
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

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

// PublishPixels sends whatever take returns on every tick until ctx ends.
func PublishPixels(ctx context.Context, rdb *redis.Client, node string, every time.Duration, take func() []byte) {
	msg := &pb.Batch{Node: node, Boot: strconv.FormatInt(time.Now().UnixNano(), 36)}
	var last time.Time
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		msg.Updates = take()
		if len(msg.Updates) == 0 && time.Since(last) < heartbeat {
			continue
		}
		// Count the batch even if sending fails: that is what makes the gap visible.
		msg.Number++
		last = time.Now()
		data, err := proto.Marshal(msg)
		if err == nil {
			pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err = rdb.Publish(pctx, pixels, data).Err()
			cancel()
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("could not broadcast updates", "err", err)
		}
	}
}

// Gaps spots missed batches.
type Gaps struct{ last map[string]*pb.Batch }

// Missed records a batch and reports whether any before it were lost. A node
// that restarted counts too, as it may have stopped before its final broadcast.
func (g *Gaps) Missed(b *pb.Batch) bool {
	if g.last == nil {
		g.last = map[string]*pb.Batch{}
	}
	prev := g.last[b.Node]
	g.last[b.Node] = &pb.Batch{Boot: b.Boot, Number: b.Number}
	return prev != nil && (prev.Boot != b.Boot || b.Number != prev.Number+1)
}

// Listener is what a gateway does with what it hears.
type Listener struct {
	Updates func(data []byte) // live pixels to pass on
	Missed  func()            // some were lost
	Online  func(total int)   // players across all gateways
}

// Listen follows the bus until ctx ends. started is closed once the subscription
// is active, before which it is not safe to let players in.
func Listen(ctx context.Context, rdb *redis.Client, l Listener, started chan<- struct{}) {
	sub := rdb.Subscribe(ctx, pixels, presence)
	defer sub.Close()
	for {
		if _, err := sub.Receive(ctx); err == nil {
			break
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
	var gaps Gaps
	gateways := map[string]seen{}
	ch := sub.Channel() // reconnects and resubscribes by itself
	for {
		var m *redis.Message
		select {
		case <-ctx.Done():
			return
		case m = <-ch:
		}
		if m == nil {
			return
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
			l.Missed()
			continue
		}
		if len(b.Updates) > 0 {
			l.Updates(b.Updates)
		}
		if gaps.Missed(&b) {
			slog.Warn("missed updates, players will reload", "node", b.Node)
			l.Missed()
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
