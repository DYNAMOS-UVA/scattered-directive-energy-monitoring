package main

import (
	"context"

	amqp "github.com/rabbitmq/amqp091-go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// consumeLoop forwards messages until the stream context ends, the delivery
// channel closes, or forwarding fails. A message is acknowledged only after it
// was forwarded. When the stream could not take it, the message goes back to
// the queue, so another consumer gets it. Other failures drop the message, as
// before.
func consumeLoop(ctx context.Context, messages <-chan amqp.Delivery, forward func(amqp.Delivery) error) error {
	for {
		select {
		case <-ctx.Done():
			return nil

		case msg, ok := <-messages:
			if !ok {
				return nil
			}

			if err := forward(msg); err != nil {
				requeue := ctx.Err() != nil || streamClosed(err)
				if nackErr := msg.Nack(false, requeue); nackErr != nil {
					logger.Sugar().Warnf("Nack failed: %v", nackErr)
				}
				if requeue {
					logger.Sugar().Warnf("Stream closed, message of type %s returned to the queue", msg.Type)
				}
				return err
			}

			if err := msg.Ack(false); err != nil {
				logger.Sugar().Warnf("Ack failed: %v", err)
			}
		}
	}
}

// streamClosed tells if a forward error means the gRPC stream is gone.
func streamClosed(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.Canceled, codes.DeadlineExceeded:
		return true
	}
	return false
}

// handlerError keeps a gRPC status error (for example from a closed stream) and
// reports any other handler error as Internal.
func handlerError(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Internal, err.Error())
}
