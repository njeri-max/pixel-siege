// Package eventlog is the game's source of truth: an append-only list of every
// pixel ever placed, with one ordered partition per canvas chunk.
package eventlog

import (
	"context"
	"maps"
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

	// Follow returns a follower with no partitions yet.
	Follow() Follower

	Close()
}

// Follower reads chosen partitions as they grow.
type Follower interface {
	// Add starts reading a partition at an offset, and Remove stops. Both may be
	// called while Run is running.
	Add(from map[int]int64)
	Remove(partitions []int)

	// Run calls fn for every record until ctx ends. Each partition is delivered in
	// order, and fn is never called twice at once. A few records may still arrive
	// just after Remove.
	Run(ctx context.Context, fn func(partition int, offset int64, data []byte)) error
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

func (m *Memory) Close() {}

func (m *Memory) Follow() Follower {
	return &memFollower{log: m, next: map[int]int64{}, changed: make(chan struct{}, 1)}
}

type memFollower struct {
	log     *Memory
	mu      sync.Mutex
	next    map[int]int64
	changed chan struct{}
}

func (f *memFollower) Add(from map[int]int64) {
	f.mu.Lock()
	maps.Copy(f.next, from)
	f.mu.Unlock()
	select {
	case f.changed <- struct{}{}:
	default:
	}
}

func (f *memFollower) Remove(partitions []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range partitions {
		delete(f.next, p)
	}
}

func (f *memFollower) Run(ctx context.Context, fn func(int, int64, []byte)) error {
	for seen := 0; ; {
		f.log.mu.Lock()
		all, grew := f.log.records, f.log.grew
		f.log.mu.Unlock()
		for _, r := range all[seen:] {
			f.mu.Lock()
			next, ok := f.next[r.partition]
			if ok = ok && r.offset == next; ok {
				f.next[r.partition]++
			}
			f.mu.Unlock()
			if ok {
				fn(r.partition, r.offset, r.data)
			}
		}
		seen = len(all)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-grew:
		case <-f.changed:
			seen = 0 // a new partition may start anywhere, so look again
		}
	}
}
