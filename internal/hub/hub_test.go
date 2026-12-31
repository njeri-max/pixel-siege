package hub

import (
	"bytes"
	"testing"
	"time"

	"github.com/njeri-max/pixel-siege/internal/canvas"
)

func TestBatchKeepsOrder(t *testing.T) {
	var b Batch
	b.Add(canvas.Event{X: 1, Y: 2, Team: 3})
	b.Add(canvas.Event{X: 1023, Y: 256, Team: 1})
	if got, want := b.Take(), []byte{0, 1, 0, 2, 3, 3, 255, 1, 0, 1}; !bytes.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	if b.Take() != nil {
		t.Fatal("the batch was not emptied")
	}
}

func TestSlowClientIsDroppedWithoutHurtingOthers(t *testing.T) {
	h := New()
	slow, fast := h.Join(1), h.Join(10)
	for range 5 {
		h.Broadcast(Message{Data: []byte("x")})
	}
	select {
	case <-slow.Done:
	default:
		t.Fatal("slow client should be dropped")
	}
	select {
	case <-fast.Done:
		t.Fatal("fast client should stay")
	default:
	}
	if len(fast.Out) != 5 {
		t.Fatalf("fast client got %d messages", len(fast.Out))
	}
}

func TestReloadsAreCombined(t *testing.T) {
	h := New()
	before := h.Join(1)
	for range 5 {
		h.Reload()
	}
	<-before.Done
	after := h.Join(1)
	time.Sleep(400 * time.Millisecond)
	select {
	case <-after.Done:
		t.Fatal("one incident caused two reloads")
	default:
	}
	h.Reload()
	<-after.Done
}
