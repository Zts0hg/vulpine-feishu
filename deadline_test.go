package main

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

/* TestDecisionExpiry verifies the service wire format independently of the Go field names. */
func TestDecisionExpiry(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	decoder := json.NewDecoder(reader)
	h := host{out: writer}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, op := range []string{"allow", "deny", "answer", "task", "new", "select", "cancel"} {
		start := time.Now()
		done := make(chan error, 1)
		go func() { done <- h.submit(ctx, message{Kind: "input", Op: op, ID: op}) }()
		var raw map[string]json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			t.Fatal(err)
		}
		received := time.Now()
		ch, ok := h.waiting.Load(op)
		if !ok {
			t.Fatal("missing waiter")
		}
		ch.(chan struct{}) <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		switch op {
		case "allow", "deny", "answer":
			var exp int64
			if json.Unmarshal(raw["expiresAt"], &exp) != nil || exp < start.Add(1600*time.Millisecond).UnixMilli() || exp > received.Add(1600*time.Millisecond).UnixMilli() {
				t.Fatalf("incorrect decision expiry for %s: %d", op, exp)
			}
		default:
			if _, exists := raw["expiresAt"]; exists {
				t.Fatalf("unexpected expiry on %s", op)
			}
		}
	}
}
