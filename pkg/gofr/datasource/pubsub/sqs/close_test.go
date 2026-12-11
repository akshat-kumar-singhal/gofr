package sqs

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gofr.dev/pkg/gofr/datasource/pubsub"
)

// closingGetQueueURL returns a GetQueueUrl mock that closes the client first, so Close lands
// between the connection check and the next use of the connection, with no timing involved.
func closingGetQueueURL(client **Client) func(context.Context, *sqs.GetQueueUrlInput) (*sqs.GetQueueUrlOutput, error) {
	return func(context.Context, *sqs.GetQueueUrlInput) (*sqs.GetQueueUrlOutput, error) {
		_ = (*client).Close()

		return &sqs.GetQueueUrlOutput{QueueUrl: aws.String("http://localhost:4566/queue/test-queue")}, nil
	}
}

func TestClient_Subscribe_CloseDuringCall(t *testing.T) {
	var (
		client  *Client
		deleted atomic.Int32
	)

	client = newTestClient(&mockSQSClient{
		getQueueURLFunc: closingGetQueueURL(&client),
		deleteMessageFunc: func(context.Context, *sqs.DeleteMessageInput) (*sqs.DeleteMessageOutput, error) {
			deleted.Add(1)

			return &sqs.DeleteMessageOutput{}, nil
		},
	})

	var (
		msg *pubsub.Message
		err error
	)

	require.NotPanics(t, func() {
		msg, err = client.Subscribe(context.Background(), "test-queue")
	})
	require.NoError(t, err)
	require.NotNil(t, msg)

	msg.Committer.Commit()
	assert.Equal(t, int32(1), deleted.Load(), "commit must delete the message even after Close")
}

func TestClient_Publish_CloseDuringCall(t *testing.T) {
	var client *Client

	client = newTestClient(&mockSQSClient{getQueueURLFunc: closingGetQueueURL(&client)})

	require.NotPanics(t, func() {
		require.NoError(t, client.Publish(context.Background(), "test-queue", []byte("test")))
	})
}

func TestClient_DeleteTopic_CloseDuringCall(t *testing.T) {
	var client *Client

	client = newTestClient(&mockSQSClient{getQueueURLFunc: closingGetQueueURL(&client)})

	require.NotPanics(t, func() {
		require.NoError(t, client.DeleteTopic(context.Background(), "test-queue"))
	})
}

func TestClient_Query_CloseDuringCall(t *testing.T) {
	var client *Client

	client = newTestClient(&mockSQSClient{getQueueURLFunc: closingGetQueueURL(&client)})

	require.NotPanics(t, func() {
		_, err := client.Query(context.Background(), "test-queue")
		require.NoError(t, err)
	})
}

// ConcurrentCloseAndQuery adds evidence under -race only; the CloseDuringCall tests are the deterministic ones.
// It races Query, not Subscribe: Subscribe sleeps for the retry duration once Close has landed.
func TestClient_ConcurrentCloseAndQuery(_ *testing.T) {
	const workers = 8

	client := newTestClient(&mockSQSClient{})
	start := make(chan struct{})

	var wg sync.WaitGroup

	for range workers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			_, _ = client.Query(context.Background(), "test-queue")
		}()
	}

	wg.Add(1)

	go func() {
		defer wg.Done()

		<-start

		_ = client.Close()
	}()

	close(start)
	wg.Wait()
}
