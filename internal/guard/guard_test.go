package guard

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/world"
)

func TestUndoTakesBackOnlyWhatTheVandalDid(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log := eventlog.NewMemory(canvas.NumChunks)
	w := world.New(log, &snapshot.Memory{}, world.Hooks{})
	go w.Run(ctx)
	if err := w.OwnAll(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for !w.Ready() {
		time.Sleep(time.Millisecond)
	}
	paint := func(who string, x, y int, team uint8) {
		t.Helper()
		got := make(chan error, 1)
		w.Place(ctx, who, x, y, team, func(_ uint64, err error) { got <- err })
		if err := <-got; err != nil {
			t.Fatal(err)
		}
	}
	use := func(o world.Order) {
		t.Helper()
		got := make(chan error, 1)
		w.Use(ctx, o, func(landed bool, err error) {
			if err == nil && !landed {
				err = errors.New("no effect")
			}
			got <- err
		})
		if err := <-got; err != nil {
			t.Fatal(err)
		}
	}
	at := func(x, y int) uint8 { return w.Canvas.Snapshot()[y*canvas.Size+x] }

	paint("ann", 10, 10, 2)
	paint("ann", 127, 20, 3)
	before := w.Canvas.Snapshot()
	paint("vandal", 10, 10, 1)
	paint("vandal", 10, 10, 4) // twice: what counts is what was there before both
	paint("vandal", 11, 10, 1) // was empty
	paint("vandal", 300, 300, 1)
	for _, id := range item.Chunks(125, 20, 12) { // over the border of two chunks
		use(world.Order{ID: "b", Item: item.Bomb, Player: "vandal", Chunk: id, X: 125, Y: 20, R: 12, Team: 1})
	}
	paint("bob", 300, 300, 2) // somebody already dealt with this one
	before[300*canvas.Size+300] = 2
	// A shield does not protect vandalism.
	use(world.Order{ID: "s", Item: item.Shield, Player: "vandal", Chunk: 0, X: 10, Y: 10, R: 5, Team: 1, Lasts: time.Hour})

	l := &Ledger{Vandal: "vandal"}
	if err := l.Load(ctx, log); err != nil {
		t.Fatal(err)
	}
	if who := l.Who(10, 10, 1); len(who) != 1 || who[0] != (Painter{"vandal", 2}) {
		t.Errorf("who = %v", who)
	}
	for _, r := range l.Repairs() {
		p := r.Points[0]
		for range 2 { // delivered twice, counts once
			use(world.Order{ID: "undo" + string('0'+rune(r.Team)), Item: item.Repair, Chunk: r.Chunk, X: p.X, Y: p.Y, Team: r.Team, Cells: canvas.PackCells(r.Points)})
		}
	}
	if !bytes.Equal(w.Canvas.Snapshot(), before) {
		t.Error("the canvas is not what it was without the vandal")
	}
	paint("ann", 11, 10, 1)
	if at(11, 10) != 1 {
		t.Error("nobody can paint there any more")
	}

	again := &Ledger{Vandal: "vandal"}
	if err := again.Load(ctx, log); err != nil {
		t.Fatal(err)
	}
	if r := again.Repairs(); len(r) != 0 {
		t.Errorf("still something to undo: %v", r)
	}
	// Anyone who replays the log must get the same canvas.
	var replay [canvas.Size * canvas.Size]uint8
	for i, c := range again.cells {
		replay[i] = c.team
	}
	if !bytes.Equal(replay[:], w.Canvas.Snapshot()) {
		t.Error("the replay differs from the canvas")
	}
}

func TestUndoSince(t *testing.T) {
	l := &Ledger{Vandal: "v", Since: 100}
	for _, r := range []string{
		`{"x":1,"y":1,"team":1,"player":"v","at":50}`, `{"x":2,"y":1,"team":3,"player":"v","at":60}`,
		`{"x":1,"y":1,"team":2,"player":"v","at":150}`,
	} {
		l.read(0, []byte(r))
	}
	got := l.Repairs()
	if len(got) != 1 || got[0].Team != 1 || len(got[0].Points) != 1 {
		t.Errorf("%+v", got)
	}
}

type source struct{ err error }

func (s *source) Bans(context.Context) (map[string]string, error) {
	return map[string]string{"v": ""}, s.err
}

func TestBans(t *testing.T) {
	b := &Bans{}
	if b.Has("v") {
		t.Error("banned before anyone said so")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Follow(ctx, &source{})
	for end := time.Now().Add(2 * time.Second); !b.Has("v"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the ban never arrived")
		}
	}
	if b.Has("someone else") {
		t.Error("banned the wrong person")
	}
}
