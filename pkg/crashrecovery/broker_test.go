package crashrecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestBrokerEarlyAckProbe(t *testing.T) {
	for _, safe := range []bool{false, true} {
		name := "unsafe"
		if safe {
			name = "safe"
		}
		t.Run(name, func(t *testing.T) {
			cluster, err := kfake.NewCluster(kfake.NumBrokers(1))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cluster.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			b := Broker{Address: cluster.ListenAddrs()[0], Topic: "refunds", Group: "refunds"}
			refund := Refund{ID: b.Topic, Cents: 2500}
			payload, _ := json.Marshal(refund)
			if _, err := b.Seed(ctx, payload); err != nil {
				t.Fatal(err)
			}
			// An unavailable database prevents the safe worker from committing.
			// The unsafe worker reaches the checkpoint anyway. EOF stops it
			// there so the test can inspect the group's offset.
			input, _ := json.Marshal(workerConfig{Broker: b, Refund: refund, Safe: safe, Crash: EarlyAck})
			var output bytes.Buffer
			if err := WorkerMain(bytes.NewReader(input), &output, ""); err == nil {
				t.Fatal("worker unexpectedly finished")
			}
			checkOffset := func(want int64) {
				t.Helper()
				if got, err := b.Committed(ctx); err != nil || got != want {
					t.Fatalf("offset = %d, err = %v, want %d", got, err, want)
				}
			}
			if safe {
				if output.Len() != 0 {
					t.Fatalf("safe worker acknowledged despite missing DB: %s", output.String())
				}
				checkOffset(-1)
				if err := b.ProbeNext(ctx); err == nil {
					t.Fatal("probe accepted redelivery of the uncommitted refund")
				}
				checkOffset(-1)
				return
			}
			var attempt Attempt
			if err := json.Unmarshal(output.Bytes(), &attempt); err != nil || attempt.Boundary != EarlyAck || attempt.Offset != 0 {
				t.Fatalf("missing checkpoint: %s", output.String())
			}
			checkOffset(1)
			if err := b.ProbeNext(ctx); err != nil {
				t.Fatal(err)
			}
			checkOffset(2)
			if err := b.ProbeNext(ctx); err == nil {
				t.Fatal("accepted a marker at the wrong offset")
			}
			checkOffset(2)
		})
	}
}

func TestBrokerRecovery(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	broker := Broker{Address: cluster.ListenAddrs()[0], Topic: "refunds", Group: "workers"}
	offset, err := broker.Seed(ctx, []byte("refund-1"))
	if err != nil || offset != 0 {
		t.Fatalf("seed offset = %d, err = %v", offset, err)
	}
	if _, err := broker.Seed(ctx, []byte("refund-2")); !errors.Is(err, kerr.TopicAlreadyExists) {
		t.Fatalf("reusing a topic: %v", err)
	}
	if parts := cluster.PartitionInfos(broker.Topic); len(parts) != 1 || parts[0].HighWatermark != 1 {
		t.Fatal("expected one partition containing one record")
	}

	checkOffset := func(want int64) {
		t.Helper()
		if got, err := broker.Committed(ctx); err != nil || got != want {
			t.Fatalf("committed = %d, err = %v, want %d", got, err, want)
		}
	}
	checkOffset(-1)
	failure := errors.New("stop before offset commit")
	deliveries := 0
	handle := func(got int64, payload []byte) error {
		deliveries++
		if got != offset || string(payload) != "refund-1" {
			t.Fatalf("delivery %d: offset = %d, value = %q", deliveries, got, payload)
		}
		checkOffset(-1)
		if deliveries == 1 {
			return failure
		}
		return nil
	}
	if err := broker.Consume(ctx, handle); !errors.Is(err, failure) {
		t.Fatalf("failed handling: %v", err)
	}
	checkOffset(-1)
	if err := broker.Consume(ctx, handle); err != nil {
		t.Fatalf("recover: %v", err)
	}
	checkOffset(offset + 1)

	// A timeout alone could mean the next worker never joined. Check that
	// it actually fetched from the committed offset before the deadline.
	var resumed atomic.Bool
	cluster.ControlKey(int16(kmsg.Fetch), func(req kmsg.Request) (kmsg.Response, error, bool) {
		for _, topic := range req.(*kmsg.FetchRequest).Topics {
			for _, part := range topic.Partitions {
				if part.Partition == 0 && part.FetchOffset == offset+1 {
					resumed.Store(true)
				}
			}
		}
		return nil, nil, false
	})
	idle, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	err = broker.Consume(idle, handle)
	if !errors.Is(err, context.DeadlineExceeded) || deliveries != 2 || !resumed.Load() {
		t.Fatalf("after commit: deliveries = %d, resumed = %t, err = %v", deliveries, resumed.Load(), err)
	}
	checkOffset(offset + 1)
}

func TestBrokerLoopbackOnly(t *testing.T) {
	for _, address := range []string{"localhost:9092", "127.0.0.1:9092", "[::1]:9092"} {
		b := Broker{Address: address, Topic: "refunds", Group: "workers"}
		if err := b.Validate(); err != nil {
			t.Errorf("rejected %q: %v", address, err)
		}
	}
	for _, address := range []string{"localhost", "localhost:0", "kafka:9092", "0.0.0.0:9092", "[::]:9092", "192.0.2.1:9092"} {
		b := Broker{Address: address, Topic: "refunds", Group: "workers"}
		if err := b.Validate(); err == nil {
			t.Errorf("accepted seed %q", address)
		}
		if _, err := dialLabBroker(t.Context(), "tcp", address); err == nil {
			t.Errorf("accepted advertised broker %q", address)
		}
	}
}

func TestBrokerOffsetFailureIsNotAnUncommittedRecord(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "refunds"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	broker := Broker{Address: cluster.ListenAddrs()[0], Topic: "refunds", Group: "workers"}
	cluster.ControlKey(int16(kmsg.OffsetFetch), func(req kmsg.Request) (kmsg.Response, error, bool) {
		reply := req.ResponseKind().(*kmsg.OffsetFetchResponse)
		reply.Groups = []kmsg.OffsetFetchResponseGroup{{
			Group: broker.Group, ErrorCode: kerr.GroupAuthorizationFailed.Code,
		}}
		return reply, nil, true
	})
	if _, err := broker.Committed(t.Context()); !errors.Is(err, kerr.GroupAuthorizationFailed) {
		t.Fatalf("expected offset authorization failure, got %v", err)
	}
}
