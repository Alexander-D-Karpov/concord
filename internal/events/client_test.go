package events

import (
	"sync"
	"testing"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
)

func newTestClient(buf int) *Client {
	return &Client{
		UserID:   "u1",
		RoomSubs: make(map[string]bool),
		SendChan: make(chan *streamv1.ServerEvent, buf),
	}
}

// TestTrySendNeverPanicsOnConcurrentClose pins the fix for the send-on-closed
// channel crash: broadcasters used to read the client under the hub lock,
// release it, and then send, while RemoveClient/Shutdown closed SendChan under
// the write lock. A disconnect landing in that window panicked, and because
// chat fan-out ran on goroutines the gRPC recovery interceptor does not cover,
// the panic took the whole process down.
//
// Against the pre-fix code this test panics rather than failing.
func TestTrySendNeverPanicsOnConcurrentClose(t *testing.T) {
	for i := 0; i < 200; i++ {
		c := newTestClient(1)

		var wg sync.WaitGroup
		for s := 0; s < 8; s++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 50; k++ {
					c.trySend(&streamv1.ServerEvent{EventId: "e"})
				}
			}()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			c.closeSend()
		}()

		wg.Wait()

		if !c.closed {
			t.Fatal("client should be closed after closeSend")
		}
		if c.trySend(&streamv1.ServerEvent{EventId: "after"}) {
			t.Fatal("trySend must report failure once the client is closed")
		}
	}
}

// TestCloseSendIsIdempotent covers RemoveClient and Shutdown racing over the
// same client. Both used to call close(client.SendChan) directly, so whichever
// ran second panicked on a double close.
func TestCloseSendIsIdempotent(t *testing.T) {
	c := newTestClient(1)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.closeSend()
		}()
	}
	wg.Wait()

	if _, open := <-c.SendChan; open {
		t.Fatal("SendChan should be closed and drained")
	}
}

// TestTrySendDropsWhenFull keeps the non-blocking contract honest. trySend
// holds mu for reading across the send, so a blocking send would deadlock
// against closeSend waiting for the write lock.
func TestTrySendDropsWhenFull(t *testing.T) {
	c := newTestClient(1)

	if !c.trySend(&streamv1.ServerEvent{EventId: "first"}) {
		t.Fatal("first send should be queued into the empty buffer")
	}
	if c.trySend(&streamv1.ServerEvent{EventId: "second"}) {
		t.Fatal("second send should be dropped, not block, when the buffer is full")
	}

	if got := <-c.SendChan; got.EventId != "first" {
		t.Fatalf("expected the queued event to be preserved, got %q", got.EventId)
	}
}
