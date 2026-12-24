//go:build !fixture

package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRepeatedPatchesRespectCancellation(t *testing.T) {
	p := &transport{}
	now := time.Now()
	if err := p.throttle(context.Background(), "card", now); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.throttle(ctx, "card", now); !errors.Is(err, context.Canceled) {
		t.Fatal("patch limit ignored")
	}
	if err := p.throttle(context.Background(), "card", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}
