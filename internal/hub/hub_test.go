package hub

import (
	"bytes"
	"testing"

	"github.com/njeri-max/pixel-siege/internal/canvas"
)

func TestFlushBatchesInOrder(t *testing.T) {
	h := New()
	c := h.Join(4)
	h.Publish(canvas.Event{X: 1, Y: 2, Team: 3})
	h.Publish(canvas.Event{X: 1023, Y: 256, Team: 1})
	h.Flush()
	h.Flush() // nothing pending, so no second frame
	want := []byte{0, 1, 0, 2, 3, 3, 255, 1, 0, 1}
	if m := <-c.Out; !m.Binary || !bytes.Equal(m.Data, want) {
		t.Fatalf("got %v", m)
	}
	if len(c.Out) != 0 {
		t.Fatal("empty flush sent a frame")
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
