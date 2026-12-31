package cluster

import (
	"time"

	"google.golang.org/grpc/backoff"
)

const (
	minWait = 50 * time.Millisecond
	maxWait = time.Second
)

// gRPC's own reconnect delay grows to two minutes by default, far too long for
// players watching a blank corner of the canvas.
var backoffConfig = backoff.Config{BaseDelay: minWait, Multiplier: 1.6, Jitter: 0.2, MaxDelay: maxWait}
