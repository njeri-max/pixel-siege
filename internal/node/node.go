// Package node lets gateways reach a canvas node over gRPC.
package node

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/fleet"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
	"github.com/njeri-max/pixel-siege/internal/world"
)

// maxInFlight limits how many pixels one gateway may have waiting on the log.
const maxInFlight = 4096

type Server struct {
	pb.UnimplementedCanvasServer
	World  *world.World
	Faults *fleet.Faults // things that go wrong on purpose
}

func (s *Server) Play(stream grpc.BidiStreamingServer[pb.PlaceRequest, pb.PlaceReply]) error {
	ctx := stream.Context()
	// out can hold a reply for every slot, so queueing a reply never blocks.
	slots := make(chan struct{}, maxInFlight)
	out := make(chan *pb.PlaceReply, maxInFlight)
	go func() { // the only sender on this stream
		for {
			select {
			case <-ctx.Done():
				return
			case r := <-out:
				if stream.Send(r) != nil {
					return // Recv below fails as well and ends the call
				}
				<-slots
			}
		}
	}()
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}: // when full, stop reading: backpressure
		case <-ctx.Done():
			return ctx.Err()
		}
		if s.Faults.Fail() {
			out <- &pb.PlaceReply{Id: req.Id, Error: "broken on purpose"}
			continue
		}
		s.World.Place(telemetry.Unpack(ctx, req.Trace), req.Player, int(req.X), int(req.Y), uint8(min(req.Team, 255)), func(seq uint64, err error) {
			r := &pb.PlaceReply{Id: req.Id, Seq: seq}
			if err != nil {
				r.Error = err.Error()
			}
			if d := s.Faults.Delay(); d > 0 {
				time.AfterFunc(d, func() { out <- r })
				return
			}
			out <- r
		})
	}
}

func (s *Server) GetChunks(_ context.Context, req *pb.GetChunksRequest) (*pb.GetChunksReply, error) {
	if len(req.Chunks) > canvas.NumChunks {
		return nil, status.Error(codes.InvalidArgument, "too many chunks")
	}
	reply := &pb.GetChunksReply{}
	for _, id := range req.Chunks {
		if !s.World.Serving(int(id)) {
			return nil, status.Error(codes.Unavailable, world.ErrNotOwner.Error())
		}
		seq, px := s.World.Canvas.Export(int(id))
		reply.Chunks = append(reply.Chunks, &pb.Chunk{Id: id, Seq: seq, Pixels: px})
	}
	return reply, nil
}

func (s *Server) Use(ctx context.Context, req *pb.UseRequest) (*pb.UseReply, error) {
	type answer struct {
		landed bool
		err    error
	}
	got := make(chan answer, 1)
	s.World.Use(ctx, world.Order{ID: req.Order, Item: req.Item, Player: req.Player, Chunk: int(req.Chunk), X: int(req.X), Y: int(req.Y),
		R: int(req.R), Team: uint8(min(req.Team, 255)), Lasts: time.Duration(req.LastsMs) * time.Millisecond, Cells: req.Cells},
		func(landed bool, err error) { got <- answer{landed, err} })
	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case a := <-got:
		if errors.Is(a.err, world.ErrBadItem) {
			return nil, status.Error(codes.InvalidArgument, a.err.Error())
		} else if a.err != nil {
			return nil, status.Error(codes.Unavailable, a.err.Error())
		}
		return &pb.UseReply{Landed: a.landed}, nil
	}
}
