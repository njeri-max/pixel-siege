package snapshot

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	px := bytes.Repeat([]byte{0, 1, 2, 3}, 256)
	got, err := Decode(Encode(Chunk{Seq: 42, Epoch: 7, Pixels: px}), len(px))
	if err != nil || got.Seq != 42 || got.Epoch != 7 || !bytes.Equal(got.Pixels, px) {
		t.Fatalf("got %d/%d, err %v", got.Seq, got.Epoch, err)
	}
}

func TestReadsVersion1(t *testing.T) {
	px := bytes.Repeat([]byte{4, 0}, 64)
	seq := binary.BigEndian.AppendUint64(nil, 99)
	b := bytes.NewBuffer(append([]byte{1}, seq...))
	b.Write(binary.BigEndian.AppendUint32(nil, checksum(seq, px)))
	gz := gzip.NewWriter(b)
	gz.Write(px)
	gz.Close()
	got, err := Decode(b.Bytes(), len(px))
	if err != nil || got.Seq != 99 || got.Epoch != 0 || !bytes.Equal(got.Pixels, px) {
		t.Fatalf("got %d/%d, err %v", got.Seq, got.Epoch, err)
	}
}

func TestDamageIsDetected(t *testing.T) {
	px := bytes.Repeat([]byte{1, 2}, 512)
	good := Encode(Chunk{Seq: 7, Epoch: 3, Pixels: px})
	for i := range 21 { // version, seq, epoch and checksum
		bad := bytes.Clone(good)
		bad[i] ^= 0xff
		if _, err := Decode(bad, len(px)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("byte %d flipped: err = %v", i, err)
		}
	}
	for _, n := range []int{0, 5, 13, 21, len(good) - 1} {
		if _, err := Decode(good[:n], len(px)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("cut to %d bytes: err = %v", n, err)
		}
	}
	if _, err := Decode(good, len(px)-1); !errors.Is(err, ErrCorrupt) {
		t.Errorf("wrong size: err = %v", err)
	}
}
