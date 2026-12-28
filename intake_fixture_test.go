//go:build fixture

package main

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

/*
TestFixtureIndependentAcks exercises the same delayed host using the
fixture transport. A timed-out input receives only its own negative reply.
*/
func TestFixtureIndependentAcks(t *testing.T) {
	b, h, inputs := intakeBridge(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, peer := net.Pipe()
	defer peer.Close()
	p := fixtureTransport{conn: a, buttons: map[string][]button{}}
	defer p.close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.listen(ctx, b.accept)
	}()
	peer.SetDeadline(time.Now().Add(4 * time.Second))
	go func() {
		enc := json.NewEncoder(peer)
		for _, id := range []string{"first", "second", "allow", "cancel"} {
			i := incoming{ID: id, Chat: "dm", User: "u", Text: "run"}
			if id == "allow" || id == "cancel" {
				i.Card, i.Token, i.Action = id, "token", id
			}
			if enc.Encode(i) != nil {
				return
			}
		}
	}()
	inputs.expectInputs(t, "first", "second", "action-allow", "action-cancel")
	hostAck(t, h, "action-allow")
	hostAck(t, h, "action-cancel")
	hostAck(t, h, "second")
	var got delivery
	if err := json.NewDecoder(peer).Decode(&got); err != nil || got.Kind != "nack" || got.Reply != "first" {
		t.Fatal(got, err)
	}
	if err := json.NewEncoder(peer).Encode(incoming{ID: "remaining", Chat: "dm", User: "u", Text: "run"}); err != nil {
		t.Fatal(err)
	}
	inputs.expectInputs(t, "remaining")
	peer.Close()
	expectDisconnect(t, ctx, h, done)
}
