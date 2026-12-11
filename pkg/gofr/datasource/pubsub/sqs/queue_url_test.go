package sqs

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_Subscribe_GetQueueURLCanceled(t *testing.T) {
	logger := NewMockLogger()
	client := newTestClient(&mockSQSClient{
		getQueueURLFunc: func(context.Context, *sqs.GetQueueUrlInput) (*sqs.GetQueueUrlOutput, error) {
			return nil, fmt.Errorf("operation error SQS: GetQueueUrl, %w", context.Canceled)
		},
	})
	client.UseLogger(logger)

	msg, err := client.Subscribe(context.Background(), "test-queue")

	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, errQueueNotFound)
	assert.Nil(t, msg)
	assert.Empty(t, logger.lastError, "a shutdown cancellation must not be logged as an error")
}

func TestClient_getQueueURL_QueueDoesNotExist(t *testing.T) {
	mockClient := &mockSQSClient{
		getQueueURLFunc: func(context.Context, *sqs.GetQueueUrlInput) (*sqs.GetQueueUrlOutput, error) {
			return nil, &types.QueueDoesNotExist{}
		},
	}
	client := newTestClient(mockClient)

	_, err := client.getQueueURL(context.Background(), mockClient, "test-queue")

	require.ErrorIs(t, err, errQueueNotFound)

	var notExist *types.QueueDoesNotExist

	require.ErrorAs(t, err, &notExist)
}

func TestClient_Subscribe_GetQueueURLQueueDoesNotExist(t *testing.T) {
	logger := NewMockLogger()
	client := newTestClient(&mockSQSClient{
		getQueueURLFunc: func(context.Context, *sqs.GetQueueUrlInput) (*sqs.GetQueueUrlOutput, error) {
			return nil, &types.QueueDoesNotExist{}
		},
	})
	client.UseLogger(logger)

	_, err := client.Subscribe(context.Background(), "test-queue")

	require.ErrorIs(t, err, errQueueNotFound)
	assert.Equal(t, "queue %s not found: %v", logger.lastError)
}

func TestClient_Subscribe_GetQueueURLOtherError(t *testing.T) {
	logger := NewMockLogger()
	client := newTestClient(&mockSQSClient{
		getQueueURLFunc: func(context.Context, *sqs.GetQueueUrlInput) (*sqs.GetQueueUrlOutput, error) {
			return nil, errMockGetQueueURL
		},
	})
	client.UseLogger(logger)

	msg, err := client.Subscribe(context.Background(), "test-queue")

	require.ErrorIs(t, err, errMockGetQueueURL)
	require.NotErrorIs(t, err, errQueueNotFound)
	assert.Nil(t, msg)
	assert.Equal(t, "failed to get queue URL for %s: %v", logger.lastError)
}

func TestClient_Publish_GetQueueURLOtherError(t *testing.T) {
	client := newTestClient(&mockSQSClient{
		getQueueURLFunc: func(context.Context, *sqs.GetQueueUrlInput) (*sqs.GetQueueUrlOutput, error) {
			return nil, errMockGetQueueURL
		},
	})

	err := client.Publish(context.Background(), "test-queue", []byte("test"))

	require.ErrorIs(t, err, errMockGetQueueURL)
	assert.NotErrorIs(t, err, errQueueNotFound)
}
