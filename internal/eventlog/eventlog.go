// Package eventlog is the game's source of truth: an append-only list of every
// pixel ever placed, with one ordered partition per canvas chunk.
package eventlog

import (
	"context"
	"sync"
)

// Log is an ordered, append-only record store.
type Log interface {
	// Append stores data at the end of a partition and calls done once with its
	// offset, or with an error. An error means "not confirmed", not "not stored":
	// a reply can be lost after the write succeeded. Appends made one after the
	// other to a partition keep their order. done must not block.
	Append(partition int, data []byte, done func(offset int64, err error))

	// Bounds returns, for each partition, the first offset still held and the
	// offset the next record will get.
	Bounds(ctx context.Context) (start, end []int64, err error)

	// Tail calls fn for every record at or after from[partition], then waits for
	// more until ctx ends. A negative from skips that partition entirely. Each partition is delivered in order.
	Tail(ctx context.Context, from []int64, fn func(partition int, offset int64, data []byte)) error

	Close()
}

type memRecord struct {
	partition int
	offset    int64
	data      []byte
}

// Memory is a Log that forgets everything on exit. It is for tests and for
// trying the game without any infrastructure.
type Memory struct {
	mu      sync.Mutex
	records []memRecord
	next    []int64
	grew    chan struct{} // closed and replaced on every append
}

func NewMemory(partitions int) *Memory {
	return &Memory{next: make([]int64, partitions), grew: make(chan struct{})}
}

func (m *Memory) Append(p int, data []byte, done func(int64, error)) {
	m.mu.Lock()
	off := m.next[p]
	m.next[p]++
	m.records = append(m.records, memRecord{p, off, data})
	close(m.grew)
	m.grew = make(chan struct{})
	m.mu.Unlock()
	done(off, nil)
}

func (m *Memory) Bounds(context.Context) (start, end []int64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return make([]int64, len(m.next)), append([]int64(nil), m.next...), nil
}

func (m *Memory) Tail(ctx context.Context, from []int64, fn func(int, int64, []byte)) error {
	for i := 0; ; {
		m.mu.Lock()
		batch, grew := m.records[i:], m.grew
		m.mu.Unlock()
		for _, r := range batch {
			if from[r.partition] >= 0 && r.offset >= from[r.partition] {
				fn(r.partition, r.offset, r.data)
			}
		}
		i += len(batch)
		if len(batch) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-grew:
		}
	}
}

func (m *Memory) Close() {}
