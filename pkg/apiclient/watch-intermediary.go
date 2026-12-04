package apiclient

import (
	"context"

	"google.golang.org/grpc/metadata"
)

type watchIntermediary[T any] struct {
	abstractIntermediary
	events chan T
}

func (w watchIntermediary[T]) Send(e T) error {
	select {
	case w.events <- e:
		return nil
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
}

func (w watchIntermediary[T]) Recv() (T, error) {
	select {
	case e := <-w.error:
		var zero T
		return zero, e
	case event := <-w.events:
		return event, nil
	}
}

func (w *watchIntermediary[T]) SendHeader(metadata.MD) error {
	// The server calls SendHeader to flush SSE headers early; there is nothing to flush in-process.
	return nil
}

func newWatchIntermediary[T any](ctx context.Context) *watchIntermediary[T] {
	return &watchIntermediary[T]{newAbstractIntermediary(ctx), make(chan T)}
}
