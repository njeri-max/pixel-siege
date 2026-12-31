package world

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
)

// boot starts a world and waits until it is ready. stop ends it like a crash:
// nothing is saved on the way out.
func boot(t *testing.T, l eventlog.Log, s snapshot.Store) (w *World, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w = New(l, s, canvas.All(), nil)
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitFor(t, func() bool {
		select {
		case err := <-done:
			t.Fatal("world stopped:", err)
		default:
		}
		return w.Ready()
	})
	return w, func() { cancel(); <-done }
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out")
		}
	}
}

func paint(t *testing.T, w *World, n int) {
	t.Helper()
	want := map[int]uint64{}
	for range n {
		x, y := rand.IntN(canvas.Size), rand.IntN(canvas.Size)
		w.Place(x, y, uint8(rand.IntN(canvas.Teams)+1), func(seq uint64, err error) {
			if err != nil {
				t.Fatal(err)
			}
			want[canvas.ChunkOf(x, y)] = seq
		})
	}
	waitFor(t, func() bool {
		for id, seq := range want {
			if w.Canvas.Seq(id) < seq {
				return false
			}
		}
		return true
	})
}

func TestRecoversFromSnapshotPlusLog(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	a, stop := boot(t, l, s)
	paint(t, a, 3000)
	if err := a.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	paint(t, a, 500) // these exist only in the log
	stop()

	b, stop := boot(t, l, s)
	defer stop()
	if !bytes.Equal(a.Canvas.Snapshot(), b.Canvas.Snapshot()) {
		t.Fatal("recovered world differs")
	}
}

func TestDamagedSnapshotFallsBackToFullReplay(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	a, stop := boot(t, l, s)
	paint(t, a, 1000)
	a.Save(t.Context())
	stop()
	s.Put(t.Context(), key(0), []byte("garbage"))

	b, stop := boot(t, l, s)
	defer stop()
	if !bytes.Equal(a.Canvas.Snapshot(), b.Canvas.Snapshot()) {
		t.Fatal("recovered world differs")
	}
}

func TestRefusesSnapshotFromAnotherLog(t *testing.T) {
	s := &snapshot.Memory{}
	s.Put(t.Context(), key(5), snapshot.Encode(99, make([]byte, canvas.ChunkSize*canvas.ChunkSize)))
	w := New(eventlog.NewMemory(canvas.NumChunks), s, canvas.All(), nil)
	if err := w.Run(t.Context()); err == nil || w.Ready() {
		t.Fatalf("started with a mismatched log: %v", err)
	}
}

func TestUnreadableEventDoesNotBlockRecovery(t *testing.T) {
	l := eventlog.NewMemory(canvas.NumChunks)
	l.Append(0, []byte("not json"), func(int64, error) {})
	w, stop := boot(t, l, &snapshot.Memory{})
	defer stop()
	paint(t, w, 10)
}

type brokenLog struct{ eventlog.Log }

func (brokenLog) Append(_ int, _ []byte, done func(int64, error)) {
	done(0, errors.New("disk on fire"))
}

func TestUnconfirmedPixelIsNotAcknowledged(t *testing.T) {
	w := New(brokenLog{}, &snapshot.Memory{}, canvas.All(), nil)
	w.Place(1, 1, 1, func(_ uint64, err error) {
		if !errors.Is(err, ErrNotDurable) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestOnlyTouchesOwnedChunks(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	all, stop := boot(t, l, s)
	paint(t, all, 2000)
	all.Save(t.Context())
	stop()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := New(l, s, []int{3, 9}, nil)
	go w.Run(ctx)
	waitFor(t, w.Ready)
	if w.Canvas.Seq(3) == 0 || w.Canvas.Seq(9) == 0 || w.Canvas.Seq(4) != 0 {
		t.Fatal("wrong chunks were loaded")
	}
	w.Place(0, 0, 1, func(_ uint64, err error) {
		if !errors.Is(err, ErrNotOwner) {
			t.Fatalf("err = %v", err)
		}
	})
}
