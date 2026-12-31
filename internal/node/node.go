// Package node lets gateways reach a canvas node over gRPC.
package node

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/world"
)

// maxInFlight limits how many pixels one gateway may have waiting on the log.
const maxInFlight = 4096

type Server struct {
	pb.UnimplementedCanvasServer
	World *world.World
}

var errRecovering = status.Error(codes.Unavailable, "recovering the canvas")

func (s *Server) Play(stream grpc.BidiStreamingServer[pb.PlaceRequest, pb.PlaceReply]) error {
	if !s.World.Ready() {
		return errRecovering
	}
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
		s.World.Place(int(req.X), int(req.Y), uint8(min(req.Team, 255)), func(seq uint64, err error) {
			r := &pb.PlaceReply{Id: req.Id, Seq: seq}
			if err != nil {
				r.Error = err.Error()
			}
			out <- r
		})
	}
}

func (s *Server) GetChunks(_ context.Context, req *pb.GetChunksRequest) (*pb.GetChunksReply, error) {
	if !s.World.Ready() {
		return nil, errRecovering
	}
	if len(req.Chunks) > canvas.NumChunks {
		return nil, status.Error(codes.InvalidArgument, "too many chunks")
	}
	reply := &pb.GetChunksReply{}
	for _, id := range req.Chunks {
		if !s.World.Owns(int(id)) {
			return nil, status.Error(codes.FailedPrecondition, world.ErrNotOwner.Error())
		}
		seq, px := s.World.Canvas.Export(int(id))
		reply.Chunks = append(reply.Chunks, &pb.Chunk{Id: id, Seq: seq, Pixels: px})
	}
	return reply, nil
}
