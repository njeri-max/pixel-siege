package snapshot

import (
	"bytes"
	"errors"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	px := bytes.Repeat([]byte{0, 1, 2, 3}, 256)
	seq, got, err := Decode(Encode(42, px), len(px))
	if err != nil || seq != 42 || !bytes.Equal(got, px) {
		t.Fatalf("seq %d err %v", seq, err)
	}
}

func TestDamageIsDetected(t *testing.T) {
	px := bytes.Repeat([]byte{1, 2}, 512)
	good := Encode(7, px)
	for i := range 13 { // version, sequence and checksum
		bad := bytes.Clone(good)
		bad[i] ^= 0xff
		if _, _, err := Decode(bad, len(px)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("byte %d flipped: err = %v", i, err)
		}
	}
	for _, n := range []int{0, 5, 13, len(good) - 1} {
		if _, _, err := Decode(good[:n], len(px)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("cut to %d bytes: err = %v", n, err)
		}
	}
	if _, _, err := Decode(good, len(px)-1); !errors.Is(err, ErrCorrupt) {
		t.Errorf("wrong size: err = %v", err)
	}
}
