package breaker

import (
	"testing"
	"time"
)

func TestOpensRestsTriesAndCloses(t *testing.T) {
	now := time.Unix(0, 0)
	b := &Breaker{Failures: 3, Rest: time.Second, now: func() time.Time { return now }}
	want := func(allowed bool, s State) {
		t.Helper()
		if got := b.Allow(); got != allowed || b.State() != s {
			t.Fatalf("allowed %v and %s, want %v and %s", got, b.State(), allowed, s)
		}
	}
	for range 2 {
		want(true, Closed)
		b.Done(false)
	}
	b.Done(true) // one success in between, so it starts counting again
	for range 3 {
		want(true, Closed)
		b.Done(false)
	}
	want(false, Open)
	b.Done(true) // a slow call from before
	want(false, Open)
	now = now.Add(time.Second)
	want(true, Trying)
	want(false, Trying) // only one trial at a time
	b.Done(false)
	want(false, Open)
	now = now.Add(time.Second)
	want(true, Trying)
	b.Done(true)
	want(true, Closed)
}

func TestLostTrialDoesNotBlockForever(t *testing.T) {
	now := time.Unix(0, 0)
	b := &Breaker{Failures: 1, Rest: time.Second, now: func() time.Time { return now }}
	b.Done(false)
	now = now.Add(time.Second)
	if !b.Allow() { // and never calls Done
		t.Fatal("should try")
	}
	now = now.Add(time.Second)
	if !b.Allow() {
		t.Fatal("should try again")
	}
}
