package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestLatestSharesButIsNeverOlderThanTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var truth, loads atomic.Int64
		l := &Latest[int64]{Timeout: time.Second, Load: func(context.Context) (int64, error) {
			loads.Add(1)
			v := truth.Load()
			time.Sleep(100 * time.Millisecond)
			return v, nil
		}}
		var wg sync.WaitGroup
		wg.Go(func() { l.Get(t.Context()) })
		time.Sleep(50 * time.Millisecond) // the first load has read the old value
		truth.Store(7)
		for range 200 {
			wg.Go(func() {
				if v, err := l.Get(t.Context()); v != 7 || err != nil {
					t.Errorf("got %d, %v: older than the request", v, err)
				}
			})
		}
		wg.Wait()
		if n := loads.Load(); n != 2 {
			t.Errorf("%d loads for 201 requests, want 2", n)
		}
	})
}

func TestLatestSurvivesAnImpatientCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &Latest[int]{Timeout: time.Second, Load: func(ctx context.Context) (int, error) {
			time.Sleep(100 * time.Millisecond)
			return 1, ctx.Err()
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := l.Get(ctx); err == nil {
				t.Error("should have given up")
			}
		})
		wg.Go(func() {
			if v, err := l.Get(t.Context()); v != 1 || err != nil {
				t.Errorf("%d, %v", v, err)
			}
		})
		wg.Wait()
		time.Sleep(time.Second) // a load nobody waits for still finishes
	})
}

func TestStaleNeverMakesTheCrowdWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var loads, broken atomic.Int64
		s := &Stale[int]{Fresh: time.Second, TooOld: 10 * time.Second, Timeout: time.Second, Load: func(context.Context) (int, error) {
			time.Sleep(100 * time.Millisecond)
			n := int(loads.Add(1))
			if broken.Load() == 1 {
				return 0, errors.New("down")
			}
			return n, nil
		}}
		get := func(want int) {
			t.Helper()
			if v, err := s.Get(t.Context()); v != want || err != nil {
				t.Errorf("got %d, %v, want %d", v, err, want)
			}
		}
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() { get(1) })
		}
		wg.Wait()
		time.Sleep(2 * time.Second)
		begin := time.Now()
		for range 100 {
			get(1) // old, but at once
		}
		if time.Since(begin) != 0 {
			t.Error("had to wait for a refresh")
		}
		time.Sleep(200 * time.Millisecond)
		get(2)
		time.Sleep(time.Minute)
		get(3) // nobody wants the answer from a minute ago
		broken.Store(1)
		for range 6 {
			time.Sleep(2 * time.Second)
			get(3) // still the last good answer
		}
		time.Sleep(time.Second) // let the last refresh finish
		if n := loads.Load(); n > 9 {
			t.Errorf("%d loads", n)
		}
	})
}
