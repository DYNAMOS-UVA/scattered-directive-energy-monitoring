package main

import (
	"sync"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// returnRouter hands messages that RabbitMQ returns as unroutable to the send
// that published them, matched by MessageId.
//
// amqp091 delivers each return to every channel registered with NotifyReturn,
// one after the other, and blocks until each one is read. A channel per send
// therefore blocks the whole AMQP channel as soon as one of those sends has
// finished. The router registers one channel, reads it all the time, and never
// blocks on a send that is no longer waiting.
type returnRouter struct {
	mu      sync.Mutex
	waiting map[string]chan amqp.Return
}

// newReturnRouter starts to route the returns of an AMQP channel.
func newReturnRouter(channel *amqp.Channel) *returnRouter {
	return routeReturns(channel.NotifyReturn(make(chan amqp.Return, 16)))
}

// routeReturns routes the returns read from source until it is closed, which
// amqp091 does when the AMQP channel closes.
func routeReturns(source <-chan amqp.Return) *returnRouter {
	r := &returnRouter{waiting: map[string]chan amqp.Return{}}
	go func() {
		for ret := range source {
			r.deliver(ret)
		}
	}()
	return r
}

// register gives a new message ID and the channel on which a return of a
// message with that ID arrives. Call unregister when the send is done.
func (r *returnRouter) register() (string, <-chan amqp.Return) {
	id := uuid.NewString()
	returns := make(chan amqp.Return, 1)

	r.mu.Lock()
	r.waiting[id] = returns
	r.mu.Unlock()

	return id, returns
}

func (r *returnRouter) unregister(id string) {
	r.mu.Lock()
	delete(r.waiting, id)
	r.mu.Unlock()
}

// deliver never blocks: a return for a send that is not waiting, or that has
// not read its previous return yet, is dropped.
func (r *returnRouter) deliver(ret amqp.Return) {
	r.mu.Lock()
	returns, ok := r.waiting[ret.MessageId]
	r.mu.Unlock()

	if !ok {
		logger.Sugar().Debugf("Dropping return for a message that no send waits for: %s %s", ret.RoutingKey, ret.ReplyText)
		return
	}

	select {
	case returns <- ret:
	default:
	}
}
