package graphql

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestSubscriptionCloseHandshake(t *testing.T) {
	for _, tc := range []struct {
		name         string
		readTimeout  time.Duration
		stop         func(*SubscriptionClient, context.CancelFunc) error
		reconnect    bool
		noCloseReply bool
	}{
		{name: "read timeout reconnects", readTimeout: 200 * time.Millisecond, reconnect: true},
		{name: "explicit close", readTimeout: 30 * time.Second, stop: func(c *SubscriptionClient, _ context.CancelFunc) error { return c.Close() }},
		{name: "run cancellation", readTimeout: 30 * time.Second, stop: func(_ *SubscriptionClient, cancel context.CancelFunc) error { cancel(); return nil }},
		{name: "no close reply still reconnects", readTimeout: 200 * time.Millisecond, reconnect: true, noCloseReply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peerCtx, cancelPeer := context.WithCancel(context.Background())
			nextConnection := make(chan struct{})
			firstClose := make(chan error, 1)
			var connections atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"graphql-transport-ws"}})
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				n := connections.Add(1)
				if n == 2 {
					close(nextConnection)
				}
				var msg OperationMessage
				if err := wsjson.Read(peerCtx, c, &msg); err != nil || msg.Type != GQLConnectionInit {
					if n == 1 {
						firstClose <- fmt.Errorf("expected connection_init: %s, %v", msg.Type, err)
					}
					return
				}
				if err := wsjson.Write(peerCtx, c, OperationMessage{Type: GQLConnectionAck}); err != nil {
					if n == 1 {
						firstClose <- err
					}
					return
				}
				if n == 1 && tc.noCloseReply {
					// Do not read (and thus do not reply to) the first Close
					// frame until the replacement connection has arrived.
					select {
					case <-nextConnection:
					case <-peerCtx.Done():
						return
					}
				}
				for {
					if _, _, err := c.Read(peerCtx); err != nil {
						if n == 1 {
							firstClose <- err
						}
						return
					}
				}
			}))
			t.Cleanup(func() { cancelPeer(); srv.Close() })

			runCtx, cancelRun := context.WithCancel(context.Background())
			connected := make(chan struct{}, 1)
			c := NewSubscriptionClient("ws" + strings.TrimPrefix(srv.URL, "http")).
				WithProtocol(GraphQLWS).
				WithExitWhenNoSubscription(false).
				WithConnectionInitialisationTimeout(0).
				WithReadTimeout(tc.readTimeout).
				WithRetryDelay(time.Millisecond).
				OnConnected(func() {
					select {
					case connected <- struct{}{}:
					default:
					}
				})
			done := make(chan struct{})
			var runErr error
			go func() { runErr = c.RunWithContext(runCtx); close(done) }()
			t.Cleanup(func() {
				cancelRun()
				select {
				case <-done:
				case <-time.After(12 * time.Second):
					t.Error("run did not stop")
				}
			})
			select {
			case <-connected:
			case <-time.After(3 * time.Second):
				t.Fatal("client never acknowledged")
			}
			if tc.stop != nil {
				if err := tc.stop(c, cancelRun); err != nil {
					t.Fatal(err)
				}
			}
			if tc.reconnect {
				select {
				case <-nextConnection:
				case <-time.After(8 * time.Second):
					t.Fatal("client did not reconnect after read timeout")
				}
			}
			select {
			case err := <-firstClose:
				if status := websocket.CloseStatus(err); status != websocket.StatusNormalClosure {
					t.Fatalf("peer did not receive a normal WebSocket Close frame: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("peer did not observe the connection close")
			}
			if tc.stop != nil {
				select {
				case <-done:
					if runErr != nil {
						t.Fatal(runErr)
					}
					if connections.Load() != 1 {
						t.Fatal("stopped client opened a replacement connection")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("run did not stop")
				}
			}
		})
	}
}
