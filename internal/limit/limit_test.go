package limit

import (
	"context"
	"testing"
	"time"
)

var ink = Bucket{Max: 60, Rate: 12}

func TestBurstThenSteady(t *testing.T) {
	now := time.Unix(1000, 0)
	m := NewMemory()
	m.now = func() time.Time { return now }
	spend := func(tries int) (ok int) {
		for range tries {
			if m.Take(context.Background(), "p", ink, 1).OK {
				ok++
			}
		}
		return ok
	}
	if n := spend(100); n != 60 {
		t.Errorf("burst allowed %d, want 60", n)
	}
	now = now.Add(time.Second)
	if n := spend(100); n != 12 {
		t.Errorf("after a second %d, want 12", n)
	}
	now = now.Add(time.Hour)
	if n := spend(100); n != 60 {
		t.Errorf("after an hour %d, want 60: a bucket cannot overflow", n)
	}
	if r := m.Take(context.Background(), "someone else", ink, 1); !r.OK || r.Left != 59 {
		t.Errorf("players must not share a bucket: %+v", r)
	}
}

func TestWaitIsExactlyLongEnough(t *testing.T) {
	r := take(0.25, 0, ink, 1)
	if r.OK || r.Wait <= 0 {
		t.Fatalf("%+v", r)
	}
	if early := take(r.Left, r.Wait-time.Millisecond, ink, 1); early.OK {
		t.Error("allowed too early")
	}
	if !take(r.Left, r.Wait+time.Microsecond, ink, 1).OK {
		t.Error("refused after waiting")
	}
}

func TestLookingIsFreeAndFullBucketsAreForgotten(t *testing.T) {
	now := time.Unix(1000, 0)
	m := NewMemory()
	m.now = func() time.Time { return now }
	if r := m.Take(context.Background(), "a", ink, 0); !r.OK || r.Left != 60 {
		t.Errorf("%+v", r)
	}
	now = now.Add(2 * time.Minute)
	m.Take(context.Background(), "b", ink, 1)
	if _, kept := m.buckets["a"]; kept {
		t.Error("a full bucket should be forgotten")
	}
}

func TestCountsLocallyWithoutRedis(t *testing.T) {
	l := NewRedis("127.0.0.1:1") // nothing listens here
	defer l.Close()
	begin, ok := time.Now(), 0
	for range 100 {
		if l.Take(context.Background(), "p", Bucket{Max: 10, Rate: .001}, 1).OK {
			ok++
		}
	}
	if ok != 10 {
		t.Errorf("allowed %d, want 10", ok)
	}
	if d := time.Since(begin); d > time.Second {
		t.Errorf("took %v: players must not wait for a dead Redis", d)
	}
}
