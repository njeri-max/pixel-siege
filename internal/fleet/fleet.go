// Package fleet lets the control room see every running server and break it on
// purpose.
//
// Orders travel over Redis, inside the private network. The page people click on
// can ask for a crash, but it has no power over Docker: the worst it can do is
// what the servers here agree to do to themselves.
package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	channel = "chaos"
	members = "fleet:"
	downs   = "chaos:down:"
	beat    = 500 * time.Millisecond
	forget  = 2 * time.Second
	// MaxTime limits every fault, so nothing stays broken by accident.
	MaxTime = time.Minute
)

// Order tells one server to misbehave.
type Order struct {
	Service string `json:"service"`
	Name    string `json:"name"`
	// Do is crash, slow, fail or heal. The swarm knows "bots".
	Do      string `json:"do"`
	Amount  int    `json:"amount"` // slow: milliseconds; fail: percent; bots: how many
	Seconds int    `json:"seconds"`
}

func (o Order) Check() error {
	limits := map[string]int{"crash": 0, "heal": 0, "slow": 3000, "fail": 100}
	if o.Service == "swarm" {
		limits = map[string]int{"bots": 3000}
	}
	most, ok := limits[o.Do]
	switch {
	case !ok:
		return errors.New("unknown order")
	case o.Amount < 0 || o.Amount > most:
		return fmt.Errorf("amount must be 0 to %d", most)
	case o.Seconds < 0 || o.Seconds > int(MaxTime.Seconds()):
		return errors.New("that is too long")
	}
	return nil
}

// Server is what the control room knows about one of them.
type Server struct {
	Service string         `json:"service"`
	Name    string         `json:"name"`
	Up      int            `json:"up"` // seconds
	Slow    int            `json:"slow,omitempty"`
	Fail    int            `json:"fail,omitempty"`
	Facts   map[string]any `json:"facts,omitempty"`
}

// Faults is what is currently wrong with this server on purpose. The zero value
// means nothing is.
type Faults struct {
	mu   sync.Mutex
	slow time.Duration
	fail int
	till time.Time
}

func (f *Faults) now() (slow time.Duration, fail int) {
	if f == nil {
		return 0, 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if time.Now().After(f.till) {
		f.slow, f.fail = 0, 0
	}
	return f.slow, f.fail
}

// Delay is how long to hold back a reply.
func (f *Faults) Delay() time.Duration { d, _ := f.now(); return d }

// Fail says whether this request should go wrong.
func (f *Faults) Fail() bool { _, p := f.now(); return p > 0 && rand.IntN(100) < p }

func (f *Faults) set(o Order) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch o.Do {
	case "slow":
		f.slow = time.Duration(o.Amount) * time.Millisecond
	case "fail":
		f.fail = o.Amount
	case "heal":
		f.slow, f.fail = 0, 0
	}
	f.till = time.Now().Add(time.Duration(o.Seconds) * time.Second)
}

// Interceptor applies faults to ordinary gRPC calls.
func (f *Faults) Interceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (any, error) {
	if d := f.Delay(); d > 0 {
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(d):
		}
	}
	if f.Fail() {
		return nil, status.Error(codes.Unavailable, "broken on purpose")
	}
	return handle(ctx, req)
}

// Member is this server's place in the fleet.
type Member struct {
	Redis         *redis.Client
	Service, Name string
	Facts         func() map[string]any // shown in the control room; may be nil
	Other         func(Order)           // orders that are not about faults
	Faults        Faults
}

// StayDown is called first thing at startup. Docker restarts a crashed server
// within a second, which leaves nothing to see, so a crash may come with a time
// to stay away.
func (m *Member) StayDown(ctx context.Context) {
	for ctx.Err() == nil {
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		left, err := m.Redis.PTTL(rctx, downs+m.Name).Result()
		cancel()
		if err != nil || left <= 0 { // never let this keep a server from starting
			return
		}
		slog.Info("staying down on purpose", "left", left)
		select {
		case <-ctx.Done():
		case <-time.After(min(left, time.Second)):
		}
	}
}

// Run reports for duty and follows orders until ctx ends.
func (m *Member) Run(ctx context.Context) {
	began := time.Now()
	go func() {
		for ctx.Err() == nil {
			m.obey(ctx)
			time.Sleep(time.Second)
		}
	}()
	t := time.NewTicker(beat)
	defer t.Stop()
	for {
		slow, fail := m.Faults.now()
		s := Server{Service: m.Service, Name: m.Name, Up: int(time.Since(began).Seconds()), Slow: int(slow.Milliseconds()), Fail: fail}
		if m.Facts != nil {
			s.Facts = m.Facts()
		}
		data, err := json.Marshal(s)
		if err == nil {
			rctx, cancel := context.WithTimeout(ctx, time.Second)
			m.Redis.Set(rctx, members+m.Service+":"+m.Name, data, forget) // the next beat retries
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Member) obey(ctx context.Context) {
	sub := m.Redis.Subscribe(ctx, channel)
	defer sub.Close()
	ch := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			var o Order
			if json.Unmarshal([]byte(msg.Payload), &o) != nil || o.Check() != nil || o.Service != m.Service || o.Name != m.Name && o.Name != "" {
				continue
			}
			slog.Warn("order from the control room", "do", o.Do, "amount", o.Amount, "seconds", o.Seconds)
			switch {
			case o.Do == "crash":
				os.Exit(137) // no goodbyes: that is the point
			case o.Service == "swarm":
				if m.Other != nil {
					m.Other(o)
				}
			default:
				m.Faults.set(o)
			}
		}
	}
}

// Control is the other side: the control room.
type Control struct{ Redis *redis.Client }

// List returns every server that has been heard from recently.
func (c Control) List(ctx context.Context) ([]Server, error) {
	var keys []string
	it := c.Redis.Scan(ctx, 0, members+"*", 200).Iterator()
	for it.Next(ctx) {
		keys = append(keys, it.Val())
	}
	if err := it.Err(); err != nil {
		return nil, err
	}
	out := []Server{}
	if len(keys) == 0 {
		return out, nil
	}
	values, err := c.Redis.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for _, v := range values {
		var s Server
		if text, ok := v.(string); ok && json.Unmarshal([]byte(text), &s) == nil {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b Server) int { return strings.Compare(a.Service+a.Name, b.Service+b.Name) })
	return out, nil
}

// Send passes on an order.
func (c Control) Send(ctx context.Context, o Order) error {
	if err := o.Check(); err != nil {
		return err
	}
	if o.Do == "crash" && o.Name != "" && o.Seconds > 0 {
		if err := c.Redis.Set(ctx, downs+o.Name, 1, time.Duration(o.Seconds)*time.Second).Err(); err != nil {
			return err
		}
	}
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return c.Redis.Publish(ctx, channel, data).Err()
}
