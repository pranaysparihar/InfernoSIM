package crashrecovery

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Broker identifies one isolated, single-partition recovery experiment.
type Broker struct {
	Address, Topic, Group string
}

// ProbeNext appends a unique marker to the seeded partition. A new consumer
// in the original group must receive the marker first. Silence, a redelivery,
// or another intervening record cannot prove that the group moved on.
func (b Broker) ProbeNext(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := b.client(ctx, kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		return err
	}
	defer client.Close()
	marker := "probe-" + rand.Text()
	record := &kgo.Record{Topic: b.Topic, Partition: 0, Value: []byte(marker)}
	if err := client.ProduceSync(ctx, record).FirstErr(); err != nil {
		return fmt.Errorf("publish Kafka probe: %w", err)
	}
	if record.Offset != 1 {
		return errors.New("Kafka probe did not immediately follow the refund")
	}
	return b.Consume(ctx, func(offset int64, payload []byte) error {
		if offset != record.Offset || string(payload) != marker {
			return errors.New("next Kafka delivery was not the probe")
		}
		return nil
	})
}

func brokerEndpoint(address string) (string, error) {
	// Pin localhost to a literal so a resolver cannot redirect the lab.
	if port, ok := strings.CutPrefix(address, "localhost:"); ok {
		address = "127.0.0.1:" + port
	}
	endpoint, err := netip.ParseAddrPort(address)
	if err != nil || !endpoint.Addr().IsLoopback() || endpoint.Addr().Zone() != "" || endpoint.Port() == 0 {
		return "", errors.New("Kafka address must be a loopback host and port")
	}
	return endpoint.String(), nil
}

// Validate checks the lab configuration before any broker operations.
func (b Broker) Validate() error {
	if _, err := brokerEndpoint(b.Address); err != nil {
		return err
	}
	if b.Topic == "" || b.Group == "" {
		return errors.New("Kafka topic and consumer group are required")
	}
	return nil
}

// Metadata and coordinator responses can advertise addresses other than
// the seed. Check each destination immediately before opening a connection.
func dialLabBroker(ctx context.Context, network, address string) (net.Conn, error) {
	endpoint, err := brokerEndpoint(address)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	return dialer.DialContext(ctx, network, endpoint)
}

func (b Broker) client(ctx context.Context, opts ...kgo.Opt) (*kgo.Client, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return kgo.NewClient(append(opts, kgo.WithContext(ctx), kgo.SeedBrokers(b.Address),
		kgo.Dialer(dialLabBroker), kgo.RequestTimeoutOverhead(2*time.Second))...)
}

// Seed creates a fresh topic and publishes the only input record. Never
// resume a partially completed run by appending to an existing topic.
func (b Broker) Seed(ctx context.Context, payload []byte) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client, err := b.client(ctx, kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		return -1, err
	}
	defer client.Close()

	req := kmsg.NewPtrCreateTopicsRequest()
	req.TimeoutMillis = 5000
	req.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: b.Topic, NumPartitions: 1, ReplicationFactor: 1}}
	resp, err := req.RequestWith(ctx, client)
	if err != nil {
		return -1, fmt.Errorf("create Kafka topic: %w", err)
	}
	if len(resp.Topics) != 1 || resp.Topics[0].Topic != b.Topic {
		return -1, errors.New("unexpected Kafka topic creation response")
	}
	if err := kerr.ErrorForCode(resp.Topics[0].ErrorCode); err != nil {
		return -1, fmt.Errorf("create Kafka topic: %w", err)
	}
	record := &kgo.Record{Topic: b.Topic, Partition: 0, Value: payload}
	if err := client.ProduceSync(ctx, record).FirstErr(); err != nil {
		return -1, fmt.Errorf("seed Kafka topic: %w", err)
	}
	return record.Offset, nil
}

// Committed reads the next offset from the broker's group coordinator using
// a separate client. A group with no commit for this partition returns -1.
func (b Broker) Committed(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client, err := b.client(ctx)
	if err != nil {
		return -1, err
	}
	defer client.Close()

	req := kmsg.NewPtrOffsetFetchRequest()
	req.Group = b.Group
	req.RequireStable = true
	req.Topics = []kmsg.OffsetFetchRequestTopic{{Topic: b.Topic, Partitions: []int32{0}}}
	resp, err := req.RequestWith(ctx, client)
	if err != nil {
		return -1, fmt.Errorf("fetch Kafka offset: %w", err)
	}
	// franz-go normalizes single-group OffsetFetch replies across versions.
	if len(resp.Groups) != 1 || resp.Groups[0].Group != b.Group {
		return -1, errors.New("Kafka offset response missing expected group")
	}
	group := resp.Groups[0]
	if group.ErrorCode == kerr.GroupIDNotFound.Code {
		return -1, nil
	}
	if err := kerr.ErrorForCode(group.ErrorCode); err != nil {
		return -1, fmt.Errorf("fetch Kafka group: %w", err)
	}
	if len(group.Topics) != 1 || group.Topics[0].Topic != b.Topic {
		return -1, errors.New("Kafka offset response missing expected topic")
	}
	parts := group.Topics[0].Partitions
	if len(parts) != 1 || parts[0].Partition != 0 {
		return -1, errors.New("Kafka offset response missing expected partition")
	}
	partition := parts[0]
	if err := kerr.ErrorForCode(partition.ErrorCode); err != nil {
		return -1, fmt.Errorf("fetch Kafka partition offset: %w", err)
	}
	return partition.Offset, nil
}

// Consume handles one group delivery synchronously. A crash or handler error
// leaves this record uncommitted so a replacement worker can recover it.
func (b Broker) Consume(ctx context.Context, handle func(recordOffset int64, payload []byte) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := b.client(ctx,
		kgo.ConsumerGroup(b.Group), kgo.ConsumeTopics(b.Topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.DisableAutoCommit(),
		kgo.SessionTimeout(6*time.Second), kgo.HeartbeatInterval(time.Second),
		kgo.RebalanceTimeout(10*time.Second), kgo.BlockRebalanceOnPoll(),
	)
	if err != nil {
		return err
	}
	defer client.CloseAllowingRebalance()

	fetches := client.PollRecords(ctx, 1)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fetches.Err(); err != nil {
		return fmt.Errorf("poll Kafka record: %w", err)
	}
	records := fetches.Records()
	if len(records) != 1 || records[0].Topic != b.Topic || records[0].Partition != 0 {
		return errors.New("expected one Kafka record from partition zero")
	}
	record := records[0]
	if err := handle(record.Offset, record.Value); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := client.CommitRecords(ctx, record); err != nil {
		return fmt.Errorf("commit Kafka offset: %w", err)
	}
	return nil
}
