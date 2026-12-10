package eventhub

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azeventhubs"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"gofr.dev/pkg/gofr/datasource/pubsub"
)

// subscribeBackstop bounds a Subscribe call a test expects to return. It only ever matters when
// the code under test is wrong; a correct run never waits on it.
const subscribeBackstop = 30 * time.Second

// scriptedBatch is what one ReceiveEvents call of a streamPartition returns.
type scriptedBatch struct {
	events []*azeventhubs.ReceivedEventData
	err    error
}

// streamPartition is a partitionReceiver that serves scripted batches and then, like a real partition
// client with nothing to read, blocks until its context ends.
type streamPartition struct {
	fakePartition

	script []scriptedBatch

	closedOnce sync.Once
	closedCh   chan struct{}
}

func newStreamPartition(id string, script ...scriptedBatch) *streamPartition {
	return &streamPartition{fakePartition: fakePartition{id: id}, script: script, closedCh: make(chan struct{})}
}

func (s *streamPartition) ReceiveEvents(ctx context.Context, _ int, _ *azeventhubs.ReceiveEventsOptions) (
	[]*azeventhubs.ReceivedEventData, error) {
	s.mu.Lock()

	if len(s.script) > 0 {
		batch := s.script[0]
		s.script = s.script[1:]

		s.mu.Unlock()

		return batch.events, batch.err
	}

	s.mu.Unlock()

	<-ctx.Done()

	return nil, ctx.Err()
}

func (s *streamPartition) Close(ctx context.Context) error {
	err := s.fakePartition.Close(ctx)

	s.closedOnce.Do(func() { close(s.closedCh) })

	return err
}

func (s *streamPartition) closeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.closed
}

func (s *streamPartition) checkpointedEvents() []*azeventhubs.ReceivedEventData {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]*azeventhubs.ReceivedEventData(nil), s.checkpointed...)
}

func eventWith(body string, seq int64) *azeventhubs.ReceivedEventData {
	return &azeventhubs.ReceivedEventData{EventData: azeventhubs.EventData{Body: []byte(body)}, SequenceNumber: seq}
}

// handOut returns a NextPartitionClient that hands each client out once and then reports none. The
// SDK's call blocks until a client is due and returns nil only when its context ends or the
// processor closes; returning at once keeps the fake simple. handedOut counts the clients given out.
func handOut(handedOut *atomic.Int32, clients ...partitionReceiver) func(context.Context) partitionReceiver {
	var (
		mu   sync.Mutex
		next int
	)

	return func(context.Context) partitionReceiver {
		mu.Lock()
		defer mu.Unlock()

		if next >= len(clients) {
			return nil
		}

		c := clients[next]
		next++

		handedOut.Add(1)

		return c
	}
}

// newStreamingClient builds a connected client whose processor hands out the given partition clients.
func newStreamingClient(t *testing.T, handedOut *atomic.Int32, clients ...partitionReceiver) *supervisedClient {
	t.Helper()

	client := newSupervisedClient(t, scriptedFactory(&atomic.Int32{}))
	client.producer = newTestProducer(t)

	metrics := NewMockMetrics(gomock.NewController(t))
	metrics.EXPECT().IncrementCounter(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()

	client.UseMetrics(metrics)

	client.startProcessor(&fakeProcessor{next: handOut(handedOut, clients...)})
	t.Cleanup(func() { _ = client.Close() })

	return client
}

// mustSubscribe reads the next message for topic and fails the test if there is none.
func mustSubscribe(t *testing.T, c *Client, topic string) *pubsub.Message {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), subscribeBackstop)
	defer cancel()

	msg, err := c.Subscribe(ctx, topic)

	require.NoError(t, err)
	require.NotNil(t, msg, "Subscribe returned without a message")

	return msg
}

func TestSubscribe_KeepsPartitionClientOpen(t *testing.T) {
	events := []*azeventhubs.ReceivedEventData{
		eventWith("e1", 1), eventWith("e2", 2), eventWith("e3", 3), eventWith("e4", 4), eventWith("e5", 5),
	}
	partition := newStreamPartition("0", scriptedBatch{events: events[:3]}, scriptedBatch{events: events[3:]})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	for i, want := range events {
		msg, err := client.Subscribe(t.Context(), "t")

		require.NoError(t, err, "Subscribe %d failed while the partition client was still open", i+1)
		require.NotNil(t, msg)
		require.Equal(t, want.Body, msg.Value, "events must arrive in order")

		msg.Commit()
	}

	require.EqualValues(t, 1, handedOut.Load(), "the partition client must be taken from the processor once")
	require.Zero(t, partition.closeCount(), "the partition client must stay open while the processor owns the partition")
	require.Equal(t, events, partition.checkpointedEvents())
}

func TestSubscribe_ReadsEveryOwnedPartition(t *testing.T) {
	partitionA := newStreamPartition("0", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("a1", 1), eventWith("a2", 2)}})
	partitionB := newStreamPartition("1", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("b1", 1), eventWith("b2", 2)}})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partitionA, partitionB)

	got := make([]string, 0, 4)

	for range 4 {
		msg := mustSubscribe(t, client.Client, "t")
		got = append(got, string(msg.Value))

		msg.Commit()
	}

	require.ElementsMatch(t, []string{"a1", "a2", "b1", "b2"}, got)
	require.Less(t, indexOf(got, "a1"), indexOf(got, "a2"), "partition 0 must keep its order")
	require.Less(t, indexOf(got, "b1"), indexOf(got, "b2"), "partition 1 must keep its order")
}

func indexOf(items []string, want string) int {
	for i, item := range items {
		if item == want {
			return i
		}
	}

	return -1
}

func TestPartitionPump_ClosesOnOwnershipLost(t *testing.T) {
	lost := &azeventhubs.Error{Code: azeventhubs.ErrorCodeOwnershipLost}
	partition := newStreamPartition("0",
		scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("e1", 1)}},
		scriptedBatch{err: lost})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	msg := mustSubscribe(t, client.Client, "t")
	msg.Commit()

	<-partition.closedCh

	require.Equal(t, 1, partition.closeCount(), "a partition the instance no longer owns must be closed exactly once")

	// A live context: Subscribe must get past the processor-state check and wait for events.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	next, err := client.Subscribe(ctx, "t")

	require.NoError(t, err, "losing a partition is not a Subscribe error")
	require.Nil(t, next)
	require.Error(t, ctx.Err(), "Subscribe must have waited for its context, not returned early")
}

func TestPartitionPump_KeepsReadingAfterReceiveDeadline(t *testing.T) {
	partition := newStreamPartition("0",
		scriptedBatch{err: context.DeadlineExceeded},
		scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("e1", 1)}, err: context.DeadlineExceeded},
		scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("e2", 2)}})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	require.Equal(t, []byte("e1"), mustSubscribe(t, client.Client, "t").Value, "events returned with a deadline must still be delivered")

	// e1 was not committed, so it is redelivered before e2.
	first := mustSubscribe(t, client.Client, "t")
	require.Equal(t, []byte("e1"), first.Value)

	first.Commit()

	require.Equal(t, []byte("e2"), mustSubscribe(t, client.Client, "t").Value)
	require.Zero(t, partition.closeCount(), "an empty receive window must not close the partition")
}

func TestSubscribe_CommitCheckpointsThatEvent(t *testing.T) {
	events := []*azeventhubs.ReceivedEventData{eventWith("e1", 1), eventWith("e2", 2), eventWith("e3", 3)}
	partition := newStreamPartition("0", scriptedBatch{events: events})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	msg := mustSubscribe(t, client.Client, "t")
	msg.Commit()

	require.Equal(t, events[:1], partition.checkpointedEvents(), "Commit must checkpoint the delivered event, not a later one of its batch")
}

func TestSubscribe_RedeliversUncommittedEvent(t *testing.T) {
	events := []*azeventhubs.ReceivedEventData{eventWith("e1", 1), eventWith("e2", 2)}
	partition := newStreamPartition("0", scriptedBatch{events: events})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	first := mustSubscribe(t, client.Client, "t")
	require.Equal(t, []byte("e1"), first.Value)

	// The handler failed: nothing was committed, so the same event comes back, not e2.
	again := mustSubscribe(t, client.Client, "t")
	require.Equal(t, []byte("e1"), again.Value, "a failed event must be delivered again, not skipped")
	require.Empty(t, partition.checkpointedEvents())

	again.Commit()

	require.Equal(t, []byte("e2"), mustSubscribe(t, client.Client, "t").Value, "the next event follows once the failed one is committed")
}

func TestSubscribe_FailedCheckpointRedelivers(t *testing.T) {
	events := []*azeventhubs.ReceivedEventData{eventWith("e1", 1)}
	partition := newStreamPartition("0", scriptedBatch{events: events})
	partition.checkpointErr = errHealthProbe

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	mustSubscribe(t, client.Client, "t").Commit()

	require.Equal(t, []byte("e1"), mustSubscribe(t, client.Client, "t").Value, "an event whose checkpoint failed must be delivered again")
}

func TestSubscribe_RedeliveryDoesNotBlockOtherPartitions(t *testing.T) {
	partitionA := newStreamPartition("0", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("a1", 1)}})
	partitionB := newStreamPartition("1", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("b1", 1)}})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partitionA, partitionB)

	// The redelivery wait parks until the test lets it go, so "other partitions keep flowing meanwhile"
	// is observed without a sleep.
	gate := make(chan struct{})
	waiting := make(chan struct{}, 1)

	client.wait = func(ctx context.Context, d time.Duration) bool {
		if d != redeliveryDelay {
			return ctx.Err() == nil
		}

		waiting <- struct{}{}

		select {
		case <-gate:
			return true
		case <-ctx.Done():
			return false
		}
	}

	failed := mustSubscribe(t, client.Client, "t")

	other := mustSubscribe(t, client.Client, "t")
	require.NotEqual(t, failed.Value, other.Value, "the held-back event must not stop the other partition")

	other.Commit()

	<-waiting
	close(gate)

	require.Equal(t, failed.Value, mustSubscribe(t, client.Client, "t").Value, "the failed event comes back once the delay is over")
}

func TestSubscribe_RedeliveryWaitsMinimumDelay(t *testing.T) {
	testCases := []struct {
		name         string
		elapsed      time.Duration
		expectedWait []time.Duration
	}{
		{name: "failed_at_once", elapsed: 0, expectedWait: []time.Duration{redeliveryDelay}},
		{name: "failed_after_a_quarter", elapsed: redeliveryDelay / 4, expectedWait: []time.Duration{redeliveryDelay * 3 / 4}},
		{name: "failed_after_the_delay", elapsed: redeliveryDelay, expectedWait: nil},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			partition := newStreamPartition("0", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("e1", 1)}})

			var handedOut atomic.Int32

			client := newStreamingClient(t, &handedOut, partition)

			mustSubscribe(t, client.Client, "t")
			client.advance(tc.elapsed)

			// A recovered panic returns nil without a commit, and the subscriber calls Subscribe again at once.
			mustSubscribe(t, client.Client, "t")

			require.Equal(t, tc.expectedWait, client.recordedDelays())
		})
	}
}

func TestSubscribe_FailedEventGoesOnlyToItsOwnSubscription(t *testing.T) {
	partition := newStreamPartition("0", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("e1", 1)}})

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	first := mustSubscribe(t, client.Client, "a")

	// A second subscription starts reading while the first one's handler is still failing.
	otherCtx, stopOther := context.WithCancel(t.Context())
	otherDone := make(chan *pubsub.Message, 1)

	go func() {
		msg, _ := client.Subscribe(otherCtx, "b")
		otherDone <- msg
	}()

	again := mustSubscribe(t, client.Client, "a")
	require.Equal(t, first.Value, again.Value, "the failed event must go back to the subscription it failed in")

	again.Commit()
	stopOther()

	require.Nil(t, <-otherDone, "an uncommitted event must never be handed to another subscription")
}

func TestSubscribe_ReturnsOnContextCancel(t *testing.T) {
	partition := newStreamPartition("0")

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	ctx, cancel := context.WithCancel(t.Context())

	type result struct {
		msg *pubsub.Message
		err error
	}

	done := make(chan result, 1)

	go func() {
		msg, err := client.Subscribe(ctx, "t")
		done <- result{msg: msg, err: err}
	}()

	cancel()

	res := <-done

	require.NoError(t, res.err)
	require.Nil(t, res.msg)
}

func TestClose_ClosesPartitionClients(t *testing.T) {
	partitionA := newStreamPartition("0", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("a1", 1)}})
	partitionB := newStreamPartition("1")

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partitionA, partitionB)

	mustSubscribe(t, client.Client, "t").Commit()

	require.NoError(t, client.Close())

	<-partitionA.closedCh
	<-partitionB.closedCh

	require.Equal(t, 1, partitionA.closeCount(), "Close must close every open partition client once")
	require.Equal(t, 1, partitionB.closeCount())

	select {
	case <-client.processorDone:
	default:
		t.Fatal("Close returned before the supervisor and its partition readers had exited")
	}
}

func TestSubscribe_ReadsAgainAfterProcessorRestart(t *testing.T) {
	first := newStreamPartition("0", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("e1", 1)}})
	second := newStreamPartition("0", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("e2", 2)}})

	var (
		handedOut atomic.Int32
		calls     atomic.Int32
	)

	runFailed := make(chan struct{})
	replacementRunning := make(chan struct{})

	procA := &fakeProcessor{next: handOut(&handedOut, first), run: func(context.Context) error {
		<-runFailed

		return errListOwnership
	}}
	procB := &fakeProcessor{next: handOut(&handedOut, second), run: func(ctx context.Context) error {
		close(replacementRunning)
		<-ctx.Done()

		return nil
	}}

	client := newSupervisedClient(t, scriptedFactory(&calls, procB))
	client.producer = newTestProducer(t)

	metrics := NewMockMetrics(gomock.NewController(t))
	metrics.EXPECT().IncrementCounter(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	client.UseMetrics(metrics)

	client.startProcessor(procA)
	t.Cleanup(func() { _ = client.Close() })

	require.Equal(t, []byte("e1"), mustSubscribe(t, client.Client, "t").Value)

	close(runFailed)

	// The failed processor's partition client is closed, and the replacement's is read.
	<-first.closedCh
	<-replacementRunning

	require.Equal(t, []byte("e2"), mustSubscribe(t, client.Client, "t").Value)
}

func TestSubscribe_CountsAndLabelsTheDeliveredEvent(t *testing.T) {
	partition := newStreamPartition("3", scriptedBatch{events: []*azeventhubs.ReceivedEventData{eventWith("hello", 1)}})

	metrics := NewMockMetrics(gomock.NewController(t))
	metrics.EXPECT().IncrementCounter(gomock.Any(), "app_pubsub_subscribe_total_count", "topic", "t", "subscription_name", "3")
	metrics.EXPECT().IncrementCounter(gomock.Any(), "app_pubsub_subscribe_success_count", "topic", "t", "subscription_name", "3")

	client := newSupervisedClient(t, scriptedFactory(&atomic.Int32{}))
	client.producer = newTestProducer(t)
	client.UseMetrics(metrics)

	var handedOut atomic.Int32

	client.startProcessor(&fakeProcessor{next: handOut(&handedOut, partition)})
	t.Cleanup(func() { _ = client.Close() })

	msg := mustSubscribe(t, client.Client, "t")

	require.Equal(t, []byte("hello"), msg.Value)
	require.Equal(t, "t", msg.Topic)
}

// sdkLikePartition behaves like the SDK's partition client: ReceiveEvents returns only once it has
// count events or its context ends, and then returns the events it has, or only the context's error
// when it has none.
type sdkLikePartition struct {
	fakePartition

	queue []*azeventhubs.ReceivedEventData
	asked []int
}

func (s *sdkLikePartition) ReceiveEvents(ctx context.Context, count int, _ *azeventhubs.ReceiveEventsOptions) (
	[]*azeventhubs.ReceivedEventData, error) {
	s.mu.Lock()
	s.asked = append(s.asked, count)

	if len(s.queue) >= count {
		events := s.queue[:count]
		s.queue = s.queue[count:]

		s.mu.Unlock()

		return events, nil
	}

	events := s.queue
	s.queue = nil

	s.mu.Unlock()

	<-ctx.Done()

	if len(events) > 0 {
		return events, nil
	}

	return nil, ctx.Err()
}

func (s *sdkLikePartition) requestedCounts() []int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]int(nil), s.asked...)
}

func TestSubscribe_DeliversEventWithoutWaitingForFullBatch(t *testing.T) {
	partition := &sdkLikePartition{
		fakePartition: fakePartition{id: "0"},
		queue:         []*azeventhubs.ReceivedEventData{eventWith("e1", 1)},
	}

	var handedOut atomic.Int32

	client := newStreamingClient(t, &handedOut, partition)

	// The receive window is a second, so a Subscribe that has to wait for it misses this deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()

	msg, err := client.Subscribe(ctx, "t")

	require.NoError(t, err)
	require.NotNil(t, msg, "a lone event must be delivered when it arrives, not when the receive window ends")
	require.Equal(t, []byte("e1"), msg.Value)

	for _, count := range partition.requestedCounts() {
		require.Equal(t, 1, count, "a larger batch holds an event back until the batch fills or the window ends")
	}
}
