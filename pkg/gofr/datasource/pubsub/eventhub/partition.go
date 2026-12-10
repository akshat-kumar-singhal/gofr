package eventhub

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azeventhubs"
	"gofr.dev/pkg/gofr/datasource/pubsub"
)

const (
	// redeliveryDelay is the least time between handing an event to a subscription and handing it to
	// that subscription again after its handler failed. A recovered panic makes the subscriber call
	// Subscribe again at once, so without it a failing event would be retried in a tight loop.
	redeliveryDelay = 2 * time.Second

	// receiveBatchSize is how many events one ReceiveEvents call asks for. The SDK's call returns
	// only when it has that many events or its context ends, so a larger count would hold an event
	// from a quiet partition back until receiveWindow ends. The SDK prefetches events on the link,
	// so asking for one at a time costs no throughput: the call returns at once when one is buffered.
	receiveBatchSize = 1

	// receiveWindow is how long one ReceiveEvents call waits for an event before the reader checks
	// whether it should stop and asks again.
	receiveWindow = time.Second

	// partitionCloseTimeout bounds closing a partition client.
	partitionCloseTimeout = 5 * time.Second
)

// delivery is one event on its way to a handler. The goroutine reading the partition holds it until
// the handler's commit succeeds, so the events of a partition reach the handlers in order and a
// failed event is not skipped.
type delivery struct {
	event       *azeventhubs.ReceivedEventData
	receiver    partitionReceiver
	partitionID string

	// committed is closed when the event's checkpoint was written.
	committed  chan struct{}
	commitOnce sync.Once

	// released is signaled when the subscription the event went to asks for the next event without
	// having committed this one, which means its handler failed.
	released chan struct{}

	// topic and handedOutAt describe the latest hand-over; Client.track sets them.
	topic       string
	handedOutAt time.Time
}

func newDelivery(receiver partitionReceiver, event *azeventhubs.ReceivedEventData) *delivery {
	return &delivery{
		event:       event,
		receiver:    receiver,
		partitionID: receiver.PartitionID(),
		committed:   make(chan struct{}),
		released:    make(chan struct{}, 1),
	}
}

func (d *delivery) markCommitted() {
	d.commitOnce.Do(func() { close(d.committed) })
}

// streamPartitions starts a reader for every partition client the processor hands out and returns
// once the processor stops handing them out and every reader has closed its client.
func (c *Client) streamPartitions(ctx context.Context, proc eventProcessor) {
	var readers sync.WaitGroup

	defer readers.Wait()

	for {
		partitionClient := proc.NextPartitionClient(ctx)
		if partitionClient == nil {
			return
		}

		readers.Add(1)

		go func() {
			defer readers.Done()

			c.readPartition(ctx, partitionClient)
		}()
	}
}

// readPartition reads one partition for as long as the processor owns it. It closes the client when
// ownership is lost, the read fails, or ctx ends; the processor creates a new client for the
// partition on its next load-balancing tick if this instance still owns it.
func (c *Client) readPartition(ctx context.Context, partitionClient partitionReceiver) {
	defer closePartitionResources(partitionClient)

	for ctx.Err() == nil {
		receiveCtx, cancel := context.WithTimeout(ctx, receiveWindow)

		// The SDK returns either events or an error, never both. Delivering events before looking at
		// err keeps the loop correct for a receiver that returns both.
		events, err := partitionClient.ReceiveEvents(receiveCtx, receiveBatchSize, nil)

		cancel()

		for _, event := range events {
			if !c.deliver(ctx, partitionClient, event) {
				return
			}
		}

		if err == nil || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
			continue
		}

		c.logReadStopped(ctx, partitionClient.PartitionID(), err)

		return
	}
}

func (c *Client) logReadStopped(ctx context.Context, partitionID string, err error) {
	if ctx.Err() != nil {
		return
	}

	var ehErr *azeventhubs.Error

	if errors.As(err, &ehErr) && ehErr.Code == azeventhubs.ErrorCodeOwnershipLost {
		c.logger.Debugf("Event Hub partition %s is now owned by another instance", partitionID)

		return
	}

	c.logger.Errorf("error receiving events from partition %s: %v", partitionID, err)
}

// deliver hands the event to a subscription and returns when it is committed (true) or ctx ended
// (false). An event that was not committed by the time its subscription asks again is handed to
// that subscription only, once redeliveryDelay has passed since it was last handed out.
func (c *Client) deliver(ctx context.Context, partitionClient partitionReceiver, event *azeventhubs.ReceivedEventData) bool {
	d := newDelivery(partitionClient, event)
	target := c.deliveries

	for {
		select {
		case target <- d:
		case <-ctx.Done():
			return false
		}

		select {
		case <-d.committed:
			return true
		case <-d.released:
		case <-ctx.Done():
			return false
		}

		c.logger.Debugf("Event Hub event %d of partition %s was not committed, delivering it again",
			event.SequenceNumber, partitionClient.PartitionID())

		if remaining := redeliveryDelay - c.now().Sub(d.handedOutAt); remaining > 0 && !c.wait(ctx, remaining) {
			return false
		}

		target = c.retryChannel(d.topic)
	}
}

// retryChannel is where a failed event is handed back to the subscription of topic, and to no other.
func (c *Client) retryChannel(topic string) chan *delivery {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()

	ch, ok := c.retries[topic]
	if !ok {
		ch = make(chan *delivery)
		c.retries[topic] = ch
	}

	return ch
}

// track records that d was handed to the subscription of topic.
func (c *Client) track(topic string, d *delivery) {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()

	d.topic = topic
	d.handedOutAt = c.now()
	c.inflight[topic] = d
}

// releaseUncommitted is called when the subscription of topic asks for its next event. If the
// previous one was not committed, its handler failed, and its partition reader is told to hand it
// out again. Only the subscription's own call can do this, so an event that is still being handled
// is never given to anyone else.
func (c *Client) releaseUncommitted(topic string) {
	c.deliveryMu.Lock()
	d := c.inflight[topic]
	delete(c.inflight, topic)
	c.deliveryMu.Unlock()

	if d == nil {
		return
	}

	select {
	case <-d.committed:
		return
	default:
	}

	select {
	case d.released <- struct{}{}:
	default:
	}
}

// Subscribe returns the next event of any partition this instance owns. Partition clients stay open
// while the processor owns the partitions, and their readers feed this call, so the rate is the
// handler's, not the processor's load-balancing interval.
//
// While the processor is stopped it returns errProcessorStopped rather than reading around the
// checkpoint store: the supervisor is re-creating the processor, and reading from the latest
// position instead would skip events. A call already waiting for an event returns
// errProcessorStopped as soon as the processor stops.
//
// A subscription is a topic: call Subscribe for one topic from one goroutine at a time, as gofr's
// subscriber does. A failed event is redelivered to the next Subscribe call for the same topic,
// so two concurrent callers on one topic could both receive it.
func (c *Client) Subscribe(ctx context.Context, topic string) (*pubsub.Message, error) {
	if c.producer == nil || c.consumer == nil || c.currentProcessor() == nil {
		return nil, errClientNotConnected
	}

	c.releaseUncommitted(topic)

	if ctx.Err() != nil {
		return nil, nil
	}

	stopped, failure := c.processorState()
	if failure != nil {
		return nil, c.processorStoppedError()
	}

	start := time.Now()

	var d *delivery

	select {
	case d = <-c.deliveries:
	case d = <-c.retryChannel(topic):
	case <-stopped:
		return nil, c.processorStoppedError()
	case <-ctx.Done():
		return nil, nil
	}

	c.track(topic, d)

	partitionID := d.partitionID

	c.metrics.IncrementCounter(ctx, "app_pubsub_subscribe_total_count", "topic", topic, "subscription_name", partitionID)

	msg := c.toMessage(ctx, topic, d.event, d.receiver, d.markCommitted)

	c.logger.Debug(&Log{
		Mode:          "SUB",
		MessageValue:  strings.Join(strings.Fields(string(msg.Value)), " "),
		Topic:         topic,
		Host:          c.cfg.EventhubName + ":" + c.cfg.ConsumerGroup + ":" + partitionID,
		PubSubBackend: backendName,
		Time:          time.Since(start).Microseconds(),
	})

	c.metrics.IncrementCounter(ctx, "app_pubsub_subscribe_success_count", "topic", topic, "subscription_name", partitionID)

	return msg, nil
}

// toMessage wraps a received event. It is the one place that builds a pubsub.Message from an event.
func (c *Client) toMessage(ctx context.Context, topic string, event *azeventhubs.ReceivedEventData,
	cp checkpointer, committed func()) *pubsub.Message {
	msg := pubsub.NewMessage(ctx)
	msg.Value = event.Body
	msg.Committer = &Message{
		event:     event,
		processor: cp,
		logger:    c.logger,
		committed: committed,
	}
	msg.Topic = topic
	msg.MetaData = event.EventData

	return msg
}

// closePartitionResources releases a partition client on its own deadline: the context that ended
// the read is already done.
func closePartitionResources(partitionClient partitionReceiver) {
	ctx, cancel := context.WithTimeout(context.Background(), partitionCloseTimeout)
	defer cancel()

	_ = partitionClient.Close(ctx)
}
