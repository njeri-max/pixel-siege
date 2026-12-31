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
	got, err := Decode(Encode(Chunk{Seq: 42, Epoch: 7, Extra: []byte("shields"), Pixels: px}), len(px))
	if err != nil || got.Seq != 42 || got.Epoch != 7 || string(got.Extra) != "shields" || !bytes.Equal(got.Pixels, px) {
		t.Fatalf("got %d/%d, err %v", got.Seq, got.Epoch, err)
	}
}

func TestReadsOldVersions(t *testing.T) {
	px := bytes.Repeat([]byte{4, 0}, 64)
	for v, epoch := range map[byte]uint64{1: 0, 2: 5} {
		header := binary.BigEndian.AppendUint64(nil, 99)
		if v == 2 {
			header = binary.BigEndian.AppendUint64(header, epoch)
		}
		b := bytes.NewBuffer(append([]byte{v}, header...))
		b.Write(binary.BigEndian.AppendUint32(nil, checksum(header, px)))
		gz := gzip.NewWriter(b)
		gz.Write(px)
		gz.Close()
		got, err := Decode(b.Bytes(), len(px))
		if err != nil || got.Seq != 99 || got.Epoch != epoch || len(got.Extra) != 0 || !bytes.Equal(got.Pixels, px) {
			t.Fatalf("version %d: got %d/%d, err %v", v, got.Seq, got.Epoch, err)
		}
	}
}

func TestDamageIsDetected(t *testing.T) {
	px := bytes.Repeat([]byte{1, 2}, 512)
	good := Encode(Chunk{Seq: 7, Epoch: 3, Pixels: px})
	for i := range 25 { // version, seq, epoch, length and checksum
		bad := bytes.Clone(good)
		bad[i] ^= 0xff
		if _, err := Decode(bad, len(px)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("byte %d flipped: err = %v", i, err)
		}
	}
	for _, n := range []int{0, 5, 13, 21, 25, len(good) - 1} {
		if _, err := Decode(good[:n], len(px)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("cut to %d bytes: err = %v", n, err)
		}
	}
	if _, err := Decode(good, len(px)-1); !errors.Is(err, ErrCorrupt) {
		t.Errorf("wrong size: err = %v", err)
	}
}
