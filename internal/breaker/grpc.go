package breaker

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrOpen is what callers get instead of waiting.
var ErrOpen = status.Error(codes.Unavailable, "not asking, as it keeps failing")

// Interceptor guards every call on a connection. Only answers that say something
// about the health of the other side count: "you cannot afford that" does not.
func (b *Breaker) Interceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, call grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if !b.Allow() {
		return ErrOpen
	}
	err := call(ctx, method, req, reply, cc, opts...)
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Internal, codes.ResourceExhausted, codes.Unknown:
		b.Done(false)
	case codes.Canceled: // our own caller went away, which proves nothing
	default:
		b.Done(true)
	}
	return err
}
