package broadcasttest_test

import (
	"fmt"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/broadcasttest"
	"go.laravel.com/laraveltest"
)

// recorder keeps a test's failures instead of failing it.
type recorder struct {
	testing.TB
	failures []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

type OrderShipped struct {
	OrderID int `json:"order_id"`
}

func (e OrderShipped) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.OrderID))}
}

type OrderCancelled struct{}

func (OrderCancelled) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Public("orders")}
}

func TestAssertionsPassForWhatWasBroadcastAndFailOtherwise(t *testing.T) {
	r := &recorder{TB: t}
	client := laraveltest.New(r, laravel.Options{})
	broadcasts := broadcasttest.New(client)
	if err := broadcast.From(client.Context()).Event(client.Context(), OrderShipped{OrderID: 42}); err != nil {
		t.Fatal(err)
	}

	broadcasts.AssertBroadcasted[OrderShipped]()
	broadcasts.AssertBroadcastedTimes[OrderShipped](1)
	broadcasts.AssertNotBroadcasted[OrderCancelled]()
	broadcasts.AssertBroadcasted(func(e OrderShipped, b broadcasttest.Broadcast) bool {
		return e.OrderID == 42 && b.Channels[0].String() == "private-orders.42" && b.Payload()["order_id"] == 42.0
	})
	if len(r.failures) > 0 {
		t.Fatalf("passing assertions failed: %v", r.failures)
	}

	broadcasts.AssertBroadcasted[OrderCancelled]()
	broadcasts.AssertBroadcastedTimes[OrderShipped](2)
	broadcasts.AssertNotBroadcasted[OrderShipped]()
	broadcasts.AssertNothingBroadcasted()
	broadcasts.AssertBroadcasted(func(e OrderShipped, _ broadcasttest.Broadcast) bool { return e.OrderID == 7 })
	if len(r.failures) != 5 {
		t.Fatalf("%d of 5 failing assertions failed: %v", len(r.failures), r.failures)
	}
	if !strings.Contains(r.failures[0], "OrderShipped on private-orders.42") || !strings.Contains(r.failures[4], `{"order_id":42}`) {
		t.Errorf("the failures don't show what was broadcast: %v", r.failures)
	}
}
