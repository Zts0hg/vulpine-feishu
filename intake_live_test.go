//go:build !fixture

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

/*
TestWebSocketIndependentAcks uses real frames, a real bridge and the host
writer. A response must belong to the original connection and sequence.
*/
func TestWebSocketIndependentAcks(t *testing.T) {
	b, h, inputs := intakeBridge(t)
	p := &transport{app: "app", bot: "bot"}
	for attempt := range 2 {
		t.Run(fmt.Sprint(attempt), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan struct{})
			server := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
				defer close(done)
				p.read(ctx, ws, time.Minute, 1, b.accept)
			}))
			defer server.Close()
			ws, err := websocket.Dial("ws"+strings.TrimPrefix(server.URL, "http"), "", server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			ws.SetDeadline(time.Now().Add(4 * time.Second))
			send := func(seq uint64, id string) {
				t.Helper()
				body := fmt.Sprintf(`{"header":{"app_id":"app","event_type":"im.message.receive_v1","event_id":"evt"},"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"u"}},"message":{"message_id":"%s","chat_id":"dm","chat_type":"p2p","message_type":"text","content":"{\"text\":\"run\"}"}}}`, id)
				if id == "allow" || id == "cancel" {
					body = fmt.Sprintf(`{"header":{"app_id":"app","event_type":"card.action.trigger","event_id":"%s"},"event":{"operator":{"open_id":"u"},"context":{"open_message_id":"%s","open_chat_id":"dm"},"action":{"value":{"action":"%s","token":"token"}}}}`, id, id, id)
				}
				f := frame{method: 1, seq: seq, service: 1, headers: map[string]string{"type": "event"}, payload: []byte(body)}
				if err := websocket.Message.Send(ws, f.encode()); err != nil {
					t.Fatal(err)
				}
			}
			ack := func(id string, seq uint64) {
				t.Helper()
				hostAck(t, h, id)
				for {
					var data []byte
					if err := websocket.Message.Receive(ws, &data); err != nil {
						t.Fatal(err)
					}
					got, err := decodeFrame(data)
					if err != nil {
						t.Fatal(err)
					}
					if got.method != 1 {
						continue
					}
					var result struct {
						Code int
						Data []byte
					}
					if got.seq != seq || json.Unmarshal(got.payload, &result) != nil || result.Code != 200 || (strings.HasPrefix(id, "action-") && len(result.Data) == 0) {
						t.Fatalf("expected ACK for %s (seq %d), got seq %d: %s", id, seq, got.seq, got.payload)
					}
					return
				}
			}
			if attempt == 0 {
				send(1, "first")
				send(2, "second")
				send(3, "allow")
				send(4, "cancel")
				inputs.expectInputs(t, "first", "second", "action-allow", "action-cancel")
				ack("action-allow", 3)
				ack("action-cancel", 4)
				ack("second", 2)
				ack("first", 1)
			}
			send(5+uint64(attempt), "retry")
			inputs.expectInputs(t, "retry")
			if attempt == 1 {
				ack("retry", 6)
			}
			ws.Close()
			expectDisconnect(t, ctx, h, done)
		})
	}
}
