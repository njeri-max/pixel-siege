package world

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
)

// boot starts a world that owns everything. stop ends it like a crash: nothing is
// saved on the way out.
func boot(t *testing.T, l eventlog.Log, s snapshot.Store, epoch uint64) (w *World, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w = New(l, s, Hooks{})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	if err := w.OwnAll(ctx, epoch); err != nil {
		t.Fatal(err)
	}
	waitFor(t, w.Ready)
	return w, sync.OnceFunc(func() { cancel(); <-done })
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
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		w.Place(context.Background(), "tester", rand.IntN(canvas.Size), rand.IntN(canvas.Size), uint8(rand.IntN(canvas.Teams)+1), func(_ uint64, err error) {
			if err != nil {
				t.Error(err)
			}
			wg.Done()
		})
	}
	wg.Wait()
}

func place(w *World, x, y int, team uint8) error {
	done := make(chan error, 1)
	w.Place(context.Background(), "tester", x, y, team, func(_ uint64, err error) { done <- err })
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		return errors.New("no answer")
	}
}

func same(t *testing.T, a, b *World) {
	t.Helper()
	if !bytes.Equal(a.Canvas.Snapshot(), b.Canvas.Snapshot()) {
		t.Fatal("the two worlds differ")
	}
}

func TestRecoversFromSnapshotPlusLog(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	a, stop := boot(t, l, s, 1)
	paint(t, a, 3000)
	if err := a.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	paint(t, a, 500) // these exist only in the log
	stop()
	b, stop := boot(t, l, s, 2)
	defer stop()
	same(t, a, b)
}

func TestDamagedSnapshotFallsBackToFullReplay(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	a, stop := boot(t, l, s, 1)
	paint(t, a, 1000)
	a.Save(t.Context())
	stop()
	s.Put(t.Context(), key(0), []byte("garbage"))
	b, stop := boot(t, l, s, 2)
	defer stop()
	same(t, a, b)
}

func TestRefusesSnapshotFromAnotherLog(t *testing.T) {
	s := &snapshot.Memory{}
	s.Put(t.Context(), key(5), snapshot.Encode(snapshot.Chunk{Seq: 99, Pixels: make([]byte, canvas.ChunkSize*canvas.ChunkSize)}))
	w := New(eventlog.NewMemory(canvas.NumChunks), s, Hooks{})
	if err := w.OwnAll(t.Context(), 1); err == nil {
		t.Fatal("started with a mismatched log")
	}
}

func TestUnreadableEventDoesNotBlockRecovery(t *testing.T) {
	l := eventlog.NewMemory(canvas.NumChunks)
	l.Append(0, []byte("not json"), func(int64, error) {})
	w, stop := boot(t, l, &snapshot.Memory{}, 1)
	defer stop()
	if err := place(w, 0, 0, 1); err != nil {
		t.Fatal(err)
	}
}

func TestReadsPixelsFromBeforeEpochs(t *testing.T) {
	l := eventlog.NewMemory(canvas.NumChunks)
	l.Append(0, []byte(`{"x":3,"y":4,"team":2}`), func(int64, error) {})
	w, stop := boot(t, l, &snapshot.Memory{}, 1)
	defer stop()
	if w.Canvas.Snapshot()[4*canvas.Size+3] != 2 {
		t.Fatal("an old pixel was lost")
	}
}

// The case epochs exist for. A is frozen while B takes over, then wakes up still
// believing it is the owner.
func TestDeposedOwnerCannotPaint(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	frozen := &gate{Log: l}
	a, stopA := boot(t, frozen, s, 1)
	defer stopA()
	if err := place(a, 1, 1, 1); err != nil {
		t.Fatal(err)
	}
	frozen.freeze()
	answer := make(chan error, 1)
	a.Place(context.Background(), "tester", 1, 1, 3, func(_ uint64, err error) { answer <- err }) // stuck on its way out

	b, stopB := boot(t, l, s, 2)
	defer stopB()
	if err := place(b, 1, 1, 2); err != nil {
		t.Fatal(err)
	}
	frozen.thaw()
	if err := <-answer; !errors.Is(err, ErrNotOwner) {
		t.Fatalf("a deposed owner's pixel got: %v", err)
	}
	if err := place(a, 1, 1, 3); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("a deposed owner kept painting: %v", err)
	}
	if got := b.Canvas.Snapshot()[canvas.Size+1]; got != 2 {
		t.Fatalf("the pixel is %d, want the new owner's 2", got)
	}
	// Someone reading the log later must reach the same conclusion.
	c, stopC := boot(t, l, &snapshot.Memory{}, 3)
	defer stopC()
	same(t, b, c)
}

// gate is a Log whose writes can be held back, like those of a frozen process.
type gate struct {
	eventlog.Log
	mu     sync.Mutex
	frozen bool
	held   []func()
}

func (g *gate) freeze() { g.mu.Lock(); g.frozen = true; g.mu.Unlock() }
func (g *gate) thaw() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.frozen = false
	for _, f := range g.held {
		f()
	}
}
func (g *gate) Append(p int, data []byte, done func(int64, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.frozen {
		g.held = append(g.held, func() { g.Log.Append(p, data, done) })
		return
	}
	g.Log.Append(p, data, done)
}

func TestTidyHandover(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	a, stopA := boot(t, l, s, 5)
	defer stopA()
	paint(t, a, 500)
	if left := a.Leave(t.Context(), []int{0, 1}); len(left) != 2 {
		t.Fatalf("left %v tidily", left)
	}
	if err := place(a, 0, 0, 1); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("still painting after leaving: %v", err)
	}
	var tidy, untidy atomic.Int32
	b := New(l, s, Hooks{Ready: func(id int, _ uint64, ok bool) {
		if ok {
			tidy.Add(1)
		} else {
			untidy.Add(1)
		}
	}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go b.Run(ctx)
	// Chunk 2 was never handed over, so its last owner may have crashed.
	b.Own(ctx, []Claim{{ID: 0, Epoch: 6, Clean: 5}, {ID: 1, Epoch: 6, Clean: 5}, {ID: 2, Epoch: 6}})
	waitFor(t, func() bool { return b.Serving(0) && b.Serving(1) && b.Serving(2) })
	if tidy.Load() != 2 || untidy.Load() != 1 {
		t.Fatalf("tidy %d, untidy %d", tidy.Load(), untidy.Load())
	}
	for _, id := range []int{0, 1} {
		_, x := a.Canvas.Export(id)
		_, y := b.Canvas.Export(id)
		if !bytes.Equal(x, y) {
			t.Fatalf("chunk %d changed hands and pixels", id)
		}
	}
	// Passing on a chunk that is still loading must not look like a crash.
	b.Own(ctx, []Claim{{ID: 7, Epoch: 6}})
	if left := b.Leave(ctx, []int{7}); len(left) != 1 {
		t.Fatal("left a loading chunk untidily")
	}
	// Taking a chunk back must work too.
	b.Leave(ctx, []int{0})
	a.Own(ctx, []Claim{{ID: 0, Epoch: 7, Clean: 6}})
	waitFor(t, func() bool { return a.Serving(0) })
	if err := place(a, 9, 9, 4); err != nil {
		t.Fatal(err)
	}
}

type brokenLog struct {
	eventlog.Log
	broken atomic.Bool
}

func (b *brokenLog) Append(p int, data []byte, done func(int64, error)) {
	if b.broken.Load() {
		done(0, errors.New("disk on fire"))
		return
	}
	b.Log.Append(p, data, done)
}

func TestUnconfirmedPixelIsNotAcknowledged(t *testing.T) {
	l := &brokenLog{Log: eventlog.NewMemory(canvas.NumChunks)}
	w, stop := boot(t, l, &snapshot.Memory{}, 1)
	defer stop()
	l.broken.Store(true)
	if err := place(w, 1, 1, 1); !errors.Is(err, ErrNotDurable) {
		t.Fatalf("err = %v", err)
	}
}
