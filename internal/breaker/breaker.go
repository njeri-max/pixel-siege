// Package breaker is a circuit breaker. When something we depend on keeps failing,
// it stops asking for a while. That spares our callers a pointless wait, and it
// spares the sick service the load, which is often what it needs to recover.
package breaker

import (
	"sync"
	"time"
)

type State string

const (
	Closed State = "closed" // working: calls go through
	Open   State = "open"   // broken: calls are refused at once
	Trying State = "trying" // one call is let through to see if it works again
)

// Breaker opens after Failures failures in a row and tries again after Rest.
type Breaker struct {
	Failures int
	Rest     time.Duration
	Changed  func(State) // optional; called with the breaker locked

	mu     sync.Mutex
	state  State
	failed int
	since  time.Time // when it opened, or when the trial call began
	now    func() time.Time
}

func (b *Breaker) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func (b *Breaker) set(s State) {
	if b.state != s {
		b.state = s
		if b.Changed != nil {
			b.Changed(s)
		}
	}
}

// Allow says whether to make a call. If it returns true, tell Done how it went.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open, Trying:
		// A trial call that never reports back must not block us forever, so after
		// another rest somebody else may try.
		if b.clock().Sub(b.since) < b.Rest {
			return false
		}
		b.set(Trying)
		b.since = b.clock()
	}
	return true
}

func (b *Breaker) Done(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		// A call from before it opened may still succeed. That proves little, so
		// only the trial call closes it again.
		if b.state != Open {
			b.failed = 0
			b.set(Closed)
		}
		return
	}
	b.failed++
	if b.state == Trying || b.failed >= b.Failures {
		b.set(Open)
		b.since = b.clock()
		b.failed = 0
	}
}

func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == "" {
		return Closed
	}
	return b.state
}
