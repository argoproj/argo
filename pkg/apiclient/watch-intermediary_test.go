package apiclient

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
)

func testWatchIntermediarySend[T comparable](t *testing.T, event T) {
	t.Run("delivers the event to Recv", func(t *testing.T) {
		intermediary := newWatchIntermediary[T](t.Context())
		sent := make(chan error, 1)
		go func() { sent <- intermediary.Send(event) }()

		received, err := intermediary.Recv()

		require.NoError(t, err)
		assert.Equal(t, event, received)
		require.NoError(t, <-sent)
	})

	t.Run("returns the context error when cancelled with no receiver", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		intermediary := newWatchIntermediary[T](ctx)
		sent := make(chan error, 1)
		go func() { sent <- intermediary.Send(event) }()

		cancel()

		select {
		case err := <-sent:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("Send did not return after the context was cancelled")
		}
	})
}

func TestWatchIntermediarySend(t *testing.T) {
	t.Run("workflow", func(t *testing.T) {
		testWatchIntermediarySend(t, &workflowpkg.WorkflowWatchEvent{Type: "ADDED"})
	})
	t.Run("event", func(t *testing.T) {
		testWatchIntermediarySend(t, &workflowpkg.EventWatchEvent{Type: "ADDED"})
	})
	t.Run("pod", func(t *testing.T) {
		testWatchIntermediarySend(t, &workflowpkg.WorkflowPodWatchEvent{Type: "ADDED"})
	})
}

func TestWatchIntermediaryRecvReturnsTheError(t *testing.T) {
	intermediary := newWatchIntermediary[*workflowpkg.EventWatchEvent](t.Context())
	intermediary.error <- assert.AnError

	received, err := intermediary.Recv()

	require.ErrorIs(t, err, assert.AnError)
	assert.Nil(t, received)
}
