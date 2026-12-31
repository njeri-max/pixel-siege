package eventlog

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
)

func TestLogs(t *testing.T) {
	t.Run("memory", func(t *testing.T) { contract(t, NewMemory(4)) })
	t.Run("kafka", func(t *testing.T) {
		fake, err := kfake.NewCluster(kfake.NumBrokers(1))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(fake.Close)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		k, err := OpenKafka(ctx, fake.ListenAddrs(), "pixels", 4)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(k.Close)
		if _, err := OpenKafka(ctx, fake.ListenAddrs(), "pixels", 4); err != nil {
			t.Fatal("reopening an existing topic:", err)
		}
		contract(t, k)
	})
}

// contract is what every Log must do.
func contract(t *testing.T, l Log) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const n = 50
	acks := make(chan error, 3*n)
	for i := range n {
		for _, p := range []int{1, 2, 3} { // partition 2 is written but never read
			l.Append(p, fmt.Appendf(nil, "%d-%d", p, i), func(off int64, err error) {
				if err == nil && off != int64(i) {
					err = fmt.Errorf("partition %d record %d got offset %d", p, i, off)
				}
				acks <- err
			})
		}
	}
	for range 3 * n {
		if err := <-acks; err != nil {
			t.Fatal(err)
		}
	}
	start, end, err := l.Bounds(ctx)
	if err != nil || start[1] != 0 || end[1] != n || end[0] != 0 {
		t.Fatalf("bounds %v %v %v", start, end, err)
	}

	next := map[int]int64{1: 10, 3: 0} // resume one, read one fully, skip partition 2
	left := 2*n - 10
	f := l.Follow()
	f.Add(map[int]int64{1: 10})
	tctx, stop := context.WithCancel(ctx)
	defer stop()
	f.Run(tctx, func(p int, off int64, data []byte) {
		if off != next[p] || string(data) != fmt.Sprintf("%d-%d", p, off) {
			t.Errorf("partition %d: got %d %q, want offset %d", p, off, data, next[p])
		}
		next[p]++
		switch left--; left {
		case n: // partition 1 is finished: swap it for partition 3 while running
			f.Remove([]int{1})
			go f.Add(map[int]int64{3: 0})
		case 0:
			stop()
		}
	})
	if left != 0 {
		t.Fatalf("%d records never arrived", left)
	}
}
