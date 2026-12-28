//go:build fixture

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"
)

func TestFixtureNackDoesNotDisconnect(t *testing.T) {
	a, b := net.Pipe()
	p := fixtureTransport{conn: a, buttons: map[string][]button{}}
	defer p.close()
	defer b.Close()
	b.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		defer a.Close()
		p.listen(context.Background(), func(ctx context.Context, i incoming) (string, error) {
			if i.ID == "bad" {
				return "", errors.New("no ack")
			}
			return "still connected", nil
		})
	}()
	dec := json.NewDecoder(b)
	for _, id := range []string{"bad", "good"} {
		if err := json.NewEncoder(b).Encode(incoming{ID: id}); err != nil {
			t.Fatal(err)
		}
		var event delivery
		if err := dec.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if id == "bad" && event.Kind != "nack" || id == "good" && event.Text != "still connected" {
			t.Fatal(event)
		}
	}
}
