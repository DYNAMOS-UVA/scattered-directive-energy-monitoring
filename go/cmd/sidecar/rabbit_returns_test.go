package main

import (
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func receive(t *testing.T, returns <-chan amqp.Return) amqp.Return {
	t.Helper()
	select {
	case ret := <-returns:
		return ret
	case <-time.After(time.Second):
		t.Fatal("return not delivered")
		return amqp.Return{}
	}
}

func TestReturnRouterDeliversToWaitingSend(t *testing.T) {
	source := make(chan amqp.Return)
	router := routeReturns(source)

	id, returns := router.register()
	defer router.unregister(id)

	source <- amqp.Return{MessageId: id, ReplyText: "NO_ROUTE"}
	if ret := receive(t, returns); ret.ReplyText != "NO_ROUTE" {
		t.Fatalf("ReplyText = %q, want NO_ROUTE", ret.ReplyText)
	}
}

// A send that has finished, or that does not read its returns, must not stop
// the returns of other sends: that blocked the sidecar before.
func TestReturnRouterIsNotBlockedBySendsThatDoNotRead(t *testing.T) {
	source := make(chan amqp.Return)
	router := routeReturns(source)

	finished, _ := router.register()
	router.unregister(finished)
	notReading, _ := router.register()
	defer router.unregister(notReading)
	waiting, returns := router.register()
	defer router.unregister(waiting)

	for range 3 {
		source <- amqp.Return{MessageId: finished}
		source <- amqp.Return{MessageId: notReading}
		source <- amqp.Return{MessageId: "unknown"}
		source <- amqp.Return{} // published without a message ID
	}

	source <- amqp.Return{MessageId: waiting, ReplyText: "NO_ROUTE"}
	if ret := receive(t, returns); ret.MessageId != waiting {
		t.Fatalf("MessageId = %q, want %q", ret.MessageId, waiting)
	}
}

func TestReturnRouterGivesUniqueIDs(t *testing.T) {
	router := routeReturns(make(chan amqp.Return))
	first, _ := router.register()
	second, _ := router.register()
	if first == "" || first == second {
		t.Fatalf("IDs %q and %q must be unique and not empty", first, second)
	}
}
