//go:build !fixture

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestLiveMessageAndCardParsing(t *testing.T) {
	p := &transport{app: "app", bot: "bot"}
	raw := `{"schema":"2.0","header":{"event_id":"evt","app_id":"app","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou1"},"sender_type":"user"},"message":{"chat_type":"group","chat_id":"oc","message_id":"om","message_type":"text","content":"{\"text\":\"@_user_1 hello @_user_10\"}","mentions":[{"key":"@_user_1","id":{"open_id":"bot"}}],"parent_id":"mom","thread_id":"th"}}}`
	i, ok := p.parse([]byte(raw))
	if !ok || i.ID != "om" || i.User != "ou1" || !i.Group || !i.Mention || i.Text != "hello @_user_10" || i.Reply != "mom" || i.Thread != "th" {
		t.Fatalf("%+v", i)
	}
	for _, change := range [][2]string{{"bot", "other"}, {"@_user_1 hello", "hello"}, {`"text","content"`, `"file","content"`}, {`"app"`, `"other"`}, {`"user"`, `"app"`}} {
		if _, ok := p.parse([]byte(strings.Replace(raw, change[0], change[1], 1))); ok {
			t.Errorf("accepted %s", change[0])
		}
	}
	card := `{"schema":"2.0","header":{"event_id":"evt","app_id":"app","event_type":"card.action.trigger"},"event":{"operator":{"open_id":"ou1"},"context":{"open_message_id":"om","open_chat_id":"oc"},"action":{"value":{"action":"deny","token":"abc"},"form_value":{"response_text":"no thanks"}}}}`
	i, ok = p.parse([]byte(card))
	if !ok || i.Action != "deny" || i.Token != "abc" || i.Card != "om" || i.Text != "no thanks" || i.ID != "evt" {
		t.Fatalf("%+v", i)
	}
}

func TestConnectionAndReconnect(t *testing.T) {
	var connections atomic.Int32
	mux := http.NewServeMux()
	s := httptest.NewServer(mux)
	defer s.Close()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"offline","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/bot/v3/info", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"bot":{"open_id":"robot"}}`)
	})
	mux.HandleFunc("/callback/ws/endpoint", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":0,"data":{"URL":"%s/ws?service_id=1","ClientConfig":{"PingInterval":60}}}`, "ws"+strings.TrimPrefix(s.URL, "http"))
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if r.Header.Get("Authorization") != "Bearer offline" || json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("bad message")
		}
		if r.Method == "PATCH" && r.URL.Path != "/open-apis/im/v1/messages/out" {
			t.Error("wrong card id")
		}
		if r.Method == "POST" && r.URL.Path != "/open-apis/im/v1/messages/original/reply" {
			t.Error("wrong reply id")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"out"}}`)
	})
	events := make(chan string, 4)
	mux.Handle("/ws", websocket.Handler(func(ws *websocket.Conn) {
		defer ws.Close()
		attempt := connections.Add(1)
		body := []byte(`{"header":{"app_id":"app","event_type":"im.message.receive_v1","event_id":"evt"},"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"ou1"}},"message":{"message_id":"msg","chat_id":"chat","chat_type":"p2p","message_type":"text","content":"{\"text\":\"hi\"}"}}}`)
		f := frame{method: 1, service: 1, headers: map[string]string{"type": "event", "message_id": "mid", "sum": "2", "seq": "0"}, payload: body[:100]}
		websocket.Message.Send(ws, f.encode())
		f.payload = body[100:]
		f.headers["seq"] = "1"
		websocket.Message.Send(ws, f.encode())
		for {
			var data []byte
			if websocket.Message.Receive(ws, &data) != nil {
				return
			}
			ack, e := decodeFrame(data)
			if e != nil {
				t.Error(e)
				return
			}
			if ack.method == 1 {
				if !strings.Contains(string(ack.payload), `"code":200`) {
					t.Error("no ack")
				}
				events <- "ack"
				if attempt == 1 {
					return
				}
			}
		}
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	p, err := openTransport(ctx, s.URL, "app", "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	d := delivery{message: message{Kind: "progress", Reply: "original", Chat: "chat", Text: "card"}}
	d.render()
	id, err := p.send(ctx, d)
	if err != nil || id != "out" {
		t.Fatalf("send: %v", err)
	}
	d.ID = id
	if _, err = p.send(ctx, d); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- p.listen(ctx, func(ctx context.Context, i incoming) (string, error) { events <- i.Text; return "", nil })
	}()
	for _, want := range []string{"hi", "ack", "hi", "ack"} {
		select {
		case s := <-events:
			if s != want {
				t.Fatal(s)
			}
		case <-ctx.Done():
			t.Fatal("no event")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("connection not cancelled")
	}
}

func TestFrameValidation(t *testing.T) {
	f := frame{method: 1, service: 7, headers: map[string]string{"seq": "1"}, payload: []byte("x")}
	data := f.encode()
	valid, err := decodeFrame(data)
	if err != nil || !slices.Equal(valid.payload, f.payload) || valid.service != 7 || valid.headers["seq"] != "1" {
		t.Fatal("frame round trip")
	}
	if _, err = decodeFrame([]byte{0xff}); err == nil {
		t.Fatal("bad frame accepted")
	}
}
