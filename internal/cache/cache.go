// Package cache has two ways to do expensive work once for many people. They
// differ in one thing: whether an old answer is acceptable.
package cache

import (
	"context"
	"sync"
	"time"
)

// Latest shares one load between everyone who is waiting, but never gives anybody
// an answer that was started before they asked.
//
// A player loading the canvas is already listening for changes, so they must get
// a canvas at least as new as their request; otherwise the changes in between are
// lost to them. So nobody can join a load that has begun. They wait for the next
// one, together. However many arrive at once, that is at most two loads.
type Latest[T any] struct {
	Load    func(context.Context) (T, error)
	Timeout time.Duration

	mu      sync.Mutex
	running bool
	next    *result[T] // the load that has not begun yet
}

type result[T any] struct {
	done  chan struct{}
	value T
	err   error
}

func (l *Latest[T]) Get(ctx context.Context) (T, error) {
	l.mu.Lock()
	if l.next == nil {
		l.next = &result[T]{done: make(chan struct{})}
	}
	mine := l.next
	if !l.running {
		l.running = true
		go l.run()
	}
	l.mu.Unlock()
	return mine.wait(ctx)
}

func (r *result[T]) wait(ctx context.Context) (T, error) {
	select {
	case <-r.done:
		return r.value, r.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

func (l *Latest[T]) run() {
	for {
		l.mu.Lock()
		now := l.next
		l.next = nil // whoever comes from here on waits for another round
		if now == nil {
			l.running = false
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		// Not the context of whoever asked first: if they leave, the rest still wait.
		ctx, cancel := context.WithTimeout(context.Background(), l.Timeout)
		now.value, now.err = l.Load(ctx)
		cancel()
		close(now.done)
	}
}

// Stale keeps an answer for a while. When it gets old, one request fetches a new
// one in the background and everyone else gets the old one without waiting. When
// it is too old for that, because nobody asked for a while, they wait for the new
// one. Only if that fails do they get the old one after all: a leaderboard from a
// minute ago beats none.
type Stale[T any] struct {
	Load    func(context.Context) (T, error)
	Fresh   time.Duration // up to this age it is simply used
	TooOld  time.Duration // from this age on it is worth waiting for a new one
	Timeout time.Duration

	mu      sync.Mutex
	loaded  time.Time // when value was loaded
	has     bool
	value   T
	tried   time.Time // the last attempt, which may have failed
	loading *result[T]
}

func (s *Stale[T]) Get(ctx context.Context) (T, error) {
	s.mu.Lock()
	if s.has && time.Since(s.tried) < s.Fresh {
		defer s.mu.Unlock()
		return s.value, nil
	}
	if s.loading == nil { // only one at a time, or a crowd would all ask at once
		s.loading = &result[T]{done: make(chan struct{})}
		go s.refresh(s.loading)
	}
	old, has := s.value, s.has
	if has && time.Since(s.loaded) < s.TooOld {
		defer s.mu.Unlock()
		return old, nil
	}
	next := s.loading
	s.mu.Unlock()
	v, err := next.wait(ctx)
	if err != nil && has {
		return old, nil
	}
	return v, err
}

func (s *Stale[T]) refresh(r *result[T]) {
	ctx, cancel := context.WithTimeout(context.Background(), s.Timeout)
	defer cancel()
	r.value, r.err = s.Load(ctx)
	s.mu.Lock()
	if r.err == nil {
		s.value, s.has, s.loaded = r.value, true, time.Now()
	}
	s.tried = time.Now() // after a failure too, so a sick server is not hammered
	s.loading = nil
	s.mu.Unlock()
	close(r.done)
}
