package shop

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

const (
	tryFor  = 2 * time.Second // one attempt at delivering
	lease   = 4 * time.Second // must be longer than an attempt
	maxWait = 3 * time.Second // between attempts
	idle    = 250 * time.Millisecond
	atOnce  = 64
	// patience is how long Buy waits for the result before saying "pending".
	patience = 1500 * time.Millisecond
)

// Deliverer brings an item to the canvas. It must be safe to repeat.
type Deliverer interface {
	Use(ctx context.Context, req *pb.UseRequest) (landed bool, err error)
}

// Shop answers the gateways and works through the outbox.
type Shop struct {
	pb.UnimplementedShopServer
	Store  *Store
	Canvas Deliverer
	// GiveUp is how long to try before cancelling an order and paying it back.
	GiveUp time.Duration

	wake chan struct{}
}

func New(s *Store, c Deliverer, giveUp time.Duration) *Shop {
	return &Shop{Store: s, Canvas: c, GiveUp: giveUp, wake: make(chan struct{}, 1)}
}

// Deliver works through the outbox until ctx ends.
func (s *Shop) Deliver(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	busy := make(chan struct{}, atOnce)
	for ctx.Err() == nil {
		// Nobody waits for anybody: a frozen canvas node takes a while to say
		// nothing, and orders for other parts of the canvas should not notice.
		if free := atOnce - len(busy); free > 0 {
			ds, err := s.Store.Take(ctx, free, lease)
			if err != nil && ctx.Err() == nil {
				slog.Warn("could not read the outbox", "err", err)
			}
			for _, d := range ds {
				busy <- struct{}{}
				wg.Go(func() {
					s.deliver(ctx, d)
					<-busy
				})
			}
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-time.After(idle):
		}
	}
}

func (s *Shop) deliver(ctx context.Context, d Delivery) {
	ctx, step := telemetry.Step(telemetry.Unpack(ctx, d.Trace), "deliver", attribute.Int("chunk", d.Chunk), attribute.Int("try", d.Tries))
	var err error
	defer func() { telemetry.End(step, err) }()
	kind := d.Item
	if d.Age > s.GiveUp {
		// We may not simply refund: an earlier attempt could still be on its way.
		// Cancelling goes through the log as well, and there one of them is first.
		kind = item.Cancel
	}
	tctx, cancel := context.WithTimeout(ctx, tryFor)
	var landed bool
	landed, err = s.Canvas.Use(tctx, &pb.UseRequest{Order: d.ID, Item: kind, Chunk: uint32(d.Chunk), X: uint32(d.X), Y: uint32(d.Y),
		R: uint32(d.R), Team: uint32(d.Team), Player: d.Player, LastsMs: d.Lasts})
	cancel()
	telemetry.Deliveries.WithLabelValues(map[bool]string{true: "answered", false: "no_answer"}[err == nil]).Inc()
	if err == nil {
		_, settling := telemetry.Step(ctx, "settle")
		defer settling.End()
		if err = s.Store.Settle(ctx, d, landed); err == nil {
			return
		}
	}
	if ctx.Err() != nil {
		return // it becomes due again by itself
	}
	wait := min(100*time.Millisecond<<min(d.Tries, 10), maxWait)
	wait = wait/2 + rand.N(wait/2)
	slog.Warn("not delivered yet", "order", d.ID, "chunk", d.Chunk, "tries", d.Tries, "item", kind, "err", err)
	if lerr := s.Store.Later(ctx, d, wait); lerr != nil {
		slog.Warn("could not reschedule, waiting for the lease", "err", lerr)
	}
}

func (s *Shop) GetWallet(ctx context.Context, req *pb.GetWalletRequest) (*pb.GetWalletReply, error) {
	coins, err := s.Store.Coins(ctx, req.Player)
	if err != nil {
		return nil, unavailable(err)
	}
	return &pb.GetWalletReply{Coins: coins}, nil
}

func unavailable(err error) error {
	slog.Warn("shop database", "err", err)
	return status.Error(codes.Unavailable, "the shop is closed for a moment, try again")
}

var goodID = regexp.MustCompile(`^[0-9a-zA-Z-]{8,64}$`)

func (s *Shop) Buy(ctx context.Context, req *pb.BuyRequest) (*pb.BuyReply, error) {
	if _, ok := item.Catalog[req.Item]; !ok || !goodID.MatchString(req.Id) || req.Player == "" ||
		canvas.Validate(int(req.X), int(req.Y), uint8(min(req.Team, 255))) != nil {
		return nil, status.Error(codes.InvalidArgument, "that is not something we can sell")
	}
	// The player is part of the id, so nobody can touch another player's order.
	id := req.Player + "/" + req.Id
	sctx, paying := telemetry.Step(ctx, "pay and write outbox")
	err := s.Store.Buy(sctx, Order{ID: id, Player: req.Player, Item: req.Item, X: int(req.X), Y: int(req.Y), Team: int(req.Team)})
	telemetry.End(paying, err)
	switch {
	case errors.Is(err, ErrPoor):
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, ErrMismatch):
		return nil, status.Error(codes.AlreadyExists, err.Error())
	case err != nil:
		return nil, unavailable(err)
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	state := pending
	for end := time.Now().Add(patience); state == pending && time.Now().Before(end); time.Sleep(4 * time.Millisecond) {
		if state, err = s.Store.Status(ctx, id); err != nil {
			return nil, unavailable(err)
		}
	}
	coins, err := s.Store.Coins(ctx, req.Player)
	if err != nil {
		return nil, unavailable(err)
	}
	return &pb.BuyReply{Status: state, Coins: coins}, nil
}

func (s *Shop) GetShields(ctx context.Context, _ *pb.GetShieldsRequest) (*pb.GetShieldsReply, error) {
	up, err := s.Store.Shields(ctx)
	if err != nil {
		return nil, unavailable(err)
	}
	reply := &pb.GetShieldsReply{}
	for _, x := range up {
		reply.Shields = append(reply.Shields, &pb.Shield{X: uint32(x.X), Y: uint32(x.Y), R: uint32(x.R), Team: uint32(x.Team), LeftMs: x.Left.Milliseconds()})
	}
	return reply, nil
}
