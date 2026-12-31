package eventlog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Kafka stores the log in a Kafka-compatible broker such as Redpanda.
type Kafka struct {
	brokers    []string
	topic      string
	partitions int
	producer   *kgo.Client
}

// OpenKafka connects and creates the topic if needed, retrying until ctx ends
// so that services may start in any order.
func OpenKafka(ctx context.Context, brokers []string, topic string, partitions int) (*Kafka, error) {
	producer, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
		// The client is idempotent by default, so its internal retries can
		// neither duplicate nor reorder records.
		kgo.RequiredAcks(kgo.AllISRAcks()),
		// Wait briefly so many players' pixels share one write to disk.
		kgo.ProducerLinger(2*time.Millisecond),
		kgo.RecordDeliveryTimeout(10*time.Second),
	)
	if err != nil {
		return nil, err
	}
	k := &Kafka{brokers: brokers, topic: topic, partitions: partitions, producer: producer}
	for {
		err = k.ensureTopic(ctx)
		if err == nil {
			return k, nil
		}
		select {
		case <-ctx.Done():
			producer.Close()
			return nil, fmt.Errorf("event log not reachable: %w", err)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (k *Kafka) ensureTopic(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	adm := kadm.NewClient(k.producer)
	forever := "-1" // the full history is what makes replay possible
	_, err := adm.CreateTopic(ctx, int32(k.partitions), 1, map[string]*string{
		"retention.ms": &forever, "retention.bytes": &forever,
	}, k.topic)
	if err != nil && !errors.Is(err, kerr.TopicAlreadyExists) {
		return err
	}
	topics, err := adm.ListTopics(ctx, k.topic)
	if err != nil {
		return err
	}
	if err := topics.Error(); err != nil {
		return err
	}
	if n := len(topics[k.topic].Partitions); n != k.partitions {
		return fmt.Errorf("topic %s has %d partitions, want %d", k.topic, n, k.partitions)
	}
	// A new topic exists before all its partitions have elected a leader, and
	// until then it cannot be used. Asking for offsets proves that it can.
	_, _, err = k.Bounds(ctx)
	return err
}

func (k *Kafka) Append(p int, data []byte, done func(int64, error)) {
	rec := &kgo.Record{Topic: k.topic, Partition: int32(p), Value: data}
	// TryProduce fails at once when the send buffer is full instead of blocking.
	k.producer.TryProduce(context.Background(), rec, func(r *kgo.Record, err error) {
		done(r.Offset, err)
	})
}

func (k *Kafka) Bounds(ctx context.Context) (start, end []int64, err error) {
	adm := kadm.NewClient(k.producer)
	read := func(list func(context.Context, ...string) (kadm.ListedOffsets, error)) ([]int64, error) {
		listed, err := list(ctx, k.topic)
		if err != nil {
			return nil, err
		}
		if err := listed.Error(); err != nil {
			return nil, err
		}
		out := make([]int64, k.partitions)
		for p := range out {
			o, ok := listed.Lookup(k.topic, int32(p))
			if !ok {
				return nil, fmt.Errorf("no offset for partition %d", p)
			}
			out[p] = o.Offset
		}
		return out, nil
	}
	if start, err = read(adm.ListStartOffsets); err != nil {
		return nil, nil, err
	}
	end, err = read(adm.ListEndOffsets)
	return start, end, err
}

func (k *Kafka) Follow() Follower { return &kafkaFollower{k: k, started: make(chan struct{})} }

type kafkaFollower struct {
	k       *Kafka
	mu      sync.Mutex
	client  *kgo.Client // created by the first Add, as it cannot start out empty
	err     error
	started chan struct{}
}

func (f *kafkaFollower) Add(from map[int]int64) {
	if len(from) == 0 {
		return
	}
	offsets := make(map[int32]kgo.Offset, len(from))
	for p, o := range from {
		offsets[int32(p)] = kgo.NewOffset().At(o)
	}
	add := map[string]map[int32]kgo.Offset{f.k.topic: offsets}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.client != nil {
		f.client.AddConsumePartitions(add)
		return
	}
	if f.err != nil {
		return
	}
	f.client, f.err = kgo.NewClient(
		kgo.SeedBrokers(f.k.brokers...),
		kgo.ConsumePartitions(add),
		kgo.FetchMaxWait(500*time.Millisecond),
		// The default is to read 50 MB ahead. Catching up on a long history that
		// way takes more memory than our containers have.
		kgo.FetchMaxBytes(4<<20),
		kgo.FetchMaxPartitionBytes(256<<10),
		// If our position no longer exists, stop. Silently jumping elsewhere
		// would leave this server with a different world from everyone else.
		kgo.ConsumeResetOffset(kgo.NoResetOffset()),
	)
	close(f.started)
}

func (f *kafkaFollower) Remove(partitions []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.client == nil || len(partitions) == 0 {
		return
	}
	var ps []int32
	for _, p := range partitions {
		ps = append(ps, int32(p))
	}
	f.client.RemoveConsumePartitions(map[string][]int32{f.k.topic: ps})
}

func (f *kafkaFollower) Run(ctx context.Context, fn func(int, int64, []byte)) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.started:
	}
	if f.err != nil {
		return f.err
	}
	defer f.client.Close()
	for {
		fetches := f.client.PollFetches(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Broker outages are retried inside the client; what reaches us is fatal.
		if err := fetches.Err(); err != nil {
			return fmt.Errorf("reading event log: %w", err)
		}
		fetches.EachRecord(func(r *kgo.Record) { fn(int(r.Partition), r.Offset, r.Value) })
	}
}

func (k *Kafka) Close() { k.producer.Close() }
