package world

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
)

func use(t *testing.T, w *World, id, kind string, x, y int, team uint8) bool {
	t.Helper()
	info := item.Catalog[kind]
	type answer struct {
		landed bool
		err    error
	}
	got := make(chan answer, 1)
	w.Use(context.Background(), Order{ID: id, Item: kind, Chunk: canvas.ChunkOf(x, y), X: x, Y: y, R: info.Radius, Team: team, Lasts: info.Lasts},
		func(landed bool, err error) { got <- answer{landed, err} })
	select {
	case a := <-got:
		if a.err != nil {
			t.Fatal(a.err)
		}
		return a.landed
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
		return false
	}
}

func at(w *World, x, y int) uint8 { return w.Canvas.Snapshot()[y*canvas.Size+x] }

func TestBombIsDeliveredOnceHoweverOftenItIsSent(t *testing.T) {
	w, stop := boot(t, eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}, 1)
	defer stop()
	if !use(t, w, "o1", item.Bomb, 50, 50, 1) || at(w, 50, 61) != 1 || at(w, 50, 63) != 0 {
		t.Fatal("the bomb missed")
	}
	if err := place(w, 50, 50, 2); err != nil {
		t.Fatal(err)
	}
	if !use(t, w, "o1", item.Bomb, 50, 50, 1) { // same order, same answer
		t.Error("the answer changed")
	}
	if at(w, 50, 50) != 2 {
		t.Error("the bomb went off twice")
	}
}

func TestCancelAndBombCannotBothWin(t *testing.T) {
	w, stop := boot(t, eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}, 1)
	defer stop()
	use(t, w, "late", item.Cancel, 50, 50, 1)
	if use(t, w, "late", item.Bomb, 50, 50, 1) || at(w, 50, 50) != 0 {
		t.Error("a cancelled bomb went off")
	}
	use(t, w, "early", item.Bomb, 50, 50, 1)
	if !use(t, w, "early", item.Cancel, 50, 50, 1) {
		t.Error("cancelled a bomb that had already gone off")
	}
}

func TestShield(t *testing.T) {
	w, stop := boot(t, eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}, 1)
	defer stop()
	if !use(t, w, "s", item.Shield, 60, 60, 1) {
		t.Fatal("the shield failed")
	}
	if err := place(w, 60, 60, 2); !errors.Is(err, ErrShielded) {
		t.Error("enemy pixel:", err)
	}
	if err := place(w, 60, 60, 1); err != nil {
		t.Error("own pixel:", err)
	}
	if use(t, w, "b1", item.Bomb, 60, 60, 2) || at(w, 60, 60) != 1 {
		t.Error("a bomb went through the middle of a shield")
	}
	if !use(t, w, "b2", item.Bomb, 78, 60, 2) || at(w, 85, 60) != 2 || at(w, 70, 60) != 0 {
		t.Error("a bomb on the edge should paint only outside")
	}
	if use(t, w, "s2", item.Shield, 80, 60, 2) {
		t.Error("shielded an enemy's shield")
	}
}

// Everything must come out the same whether it is remembered, loaded from a
// snapshot, or worked out from the log, also long after the shield has expired.
func TestItemsSurviveSnapshotAndReplay(t *testing.T) {
	l, s := eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}
	a, stopA := boot(t, l, s, 1)
	use(t, a, "s", item.Shield, 60, 60, 1)
	use(t, a, "b1", item.Bomb, 40, 60, 1)
	if err := a.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	use(t, a, "b2", item.Bomb, 78, 60, 2)
	stopA()
	b, stopB := boot(t, l, s, 2)
	defer stopB()
	same(t, a, b)
	c, stopC := boot(t, l, &snapshot.Memory{}, 3) // no snapshot at all
	defer stopC()
	same(t, a, c)
	if err := place(c, 60, 60, 2); !errors.Is(err, ErrShielded) {
		t.Error("the shield was forgotten:", err)
	}
	e := &c.chunks[0].effects
	c.chunks[0].mu.Lock()
	e.tick(e.Clock + item.Catalog[item.Shield].Lasts.Milliseconds())
	if e.blocked(60, 60, 2, e.Clock) || len(e.Orders) != 3 {
		t.Error("the shield should be gone, and the orders not")
	}
	c.chunks[0].mu.Unlock()
}
