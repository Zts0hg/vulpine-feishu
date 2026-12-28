package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

/* capturedInputs observes the actual writes to the host protocol. */
type capturedInputs chan message

func (c capturedInputs) Write(data []byte) (int, error) {
	var m message
	if err := json.Unmarshal(data, &m); err != nil {
		return 0, err
	}
	c <- m
	return len(data), nil
}

func intakeBridge(t *testing.T) (*bridge, *host, capturedInputs) {
	t.Helper()
	b, _ := setup(t)
	inputs := make(capturedInputs, 10)
	h := &host{out: inputs}
	b.submit = h.submit
	for _, op := range []string{"allow", "cancel"} {
		b.cards[op] = delivery{message: message{Chat: "dm", User: "u", Project: "client", Task: "task-" + op, Request: "request-" + op}, buttons: []button{{Op: op, Token: "token"}}}
	}
	return b, h, inputs
}

/*
expectInputs requires processing within one human response budget, before
the host acknowledges either ordinary input.
*/
func (c capturedInputs) expectInputs(t *testing.T, ids ...string) {
	t.Helper()
	until := time.After(time.Second)
	for _, id := range ids {
		select {
		case got := <-c:
			if got.ID != id {
				t.Fatalf("want %s, got %+v", id, got)
			}
			if id == "action-allow" && (got.Request != "request-allow" || got.ExpiresAt <= time.Now().UnixMilli()) {
				t.Fatalf("invalid decision: %+v", got)
			}
			if id == "action-cancel" && got.Task != "task-cancel" {
				t.Fatalf("invalid cancellation: %+v", got)
			}
		case <-until:
			t.Fatalf("%s did not reach the host within one second while an ordinary acknowledgement was pending", id)
		}
	}
}

func hostAck(t *testing.T, h *host, id string) {
	t.Helper()
	waiter, ok := h.waiting.Load(id)
	if !ok {
		t.Fatalf("missing ACK waiter for %s", id)
	}
	select {
	case waiter.(chan struct{}) <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("blocked acknowledgement")
	}
}

func expectDisconnect(t *testing.T, ctx context.Context, h *host, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("connection did not finish")
	}
	h.waiting.Range(func(id, _ any) bool {
		t.Errorf("old connection still waiting for %s", id)
		return true
	})
}

/*
TestIntakeWindowCapacity verifies that a full ordinary window cannot consume
the card capacity. Disconnects must neither reply nor consume new actions.
*/
func TestIntakeWindowCapacity(t *testing.T) {
	b, h, inputs := intakeBridge(t)
	w := &intakeWindow{ordinary: make(chan struct{}, 1), actions: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	replies := make(chan error, 4)
	dispatch := func(id, op string) {
		i := incoming{ID: id, Chat: "dm", User: "u", Text: "run", Card: op, Action: op, Token: "token"}
		w.dispatch(ctx, i, b.accept, func(_ string, err error) { replies <- err })
	}
	dispatch("first", "")
	dispatch("overflow", "")
	dispatch("allow", "allow")
	inputs.expectInputs(t, "first", "action-allow")
	select {
	case err := <-replies:
		if err == nil {
			t.Fatal("overflow was acknowledged")
		}
	case <-time.After(time.Second):
		t.Fatal("overflow did not receive a negative reply")
	}
	cancel()
	w.wg.Wait()
	dispatch("cancel", "cancel")
	w.wg.Wait()
	if len(inputs) != 0 || len(replies) != 0 || b.cards["cancel"].Task == "" {
		t.Fatal("disconnected intake consumed an action or sent a response")
	}
	h.waiting.Range(func(id, _ any) bool { t.Errorf("still waiting for %s", id); return true })
}

/* TestLocalNoticeIntake blocks the direct platform reply without delaying a later decision. */
func TestLocalNoticeIntake(t *testing.T) {
	for _, i := range []incoming{
		{ID: "identity", User: "u", Chat: "dm", Text: "/whoami"},
		{ID: "denial", User: "x", Chat: "dm", Text: "run"},
		{ID: "unbound", User: "u", Chat: "oc3", Group: true, Mention: true, Text: "task"},
		{ID: "invalid", User: "u", Chat: "dm", Text: "/new"},
		{ID: "reply", User: "u", Chat: "dm", Reply: "missing", Text: "run"},
	} {
		t.Run(i.ID, func(t *testing.T) {
			b, h, inputs := intakeBridge(t)
			w := newIntakeWindow()
			ctx, cancel := context.WithCancel(t.Context())
			started, release := make(chan struct{}), make(chan struct{})
			b.send = func(ctx context.Context, d delivery) (string, error) {
				close(started)
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-release:
					return "", context.DeadlineExceeded
				}
			}
			sent := make(chan struct{})
			reply := make(chan error, 1)
			go func() {
				defer close(sent)
				w.dispatch(ctx, i, b.accept, func(_ string, err error) { reply <- err })
				for _, op := range []string{"allow", "cancel"} {
					w.dispatch(ctx, incoming{ID: op, User: "u", Chat: "dm", Card: op, Action: op, Token: "token"}, b.accept, func(string, error) {})
				}
			}()
			defer func() {
				cancel()
				<-sent
				w.wg.Wait()
			}()
			if !i.Group && i.ID != "identity" {
				inputs.expectInputs(t, "access-"+i.ID)
				hostAck(t, h, "access-"+i.ID)
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("notice did not reach the platform")
			}
			inputs.expectInputs(t, "action-allow", "action-cancel")
			hostAck(t, h, "action-allow")
			hostAck(t, h, "action-cancel")
			select {
			case <-reply:
				t.Fatal("acknowledged before local response")
			default:
			}
			close(release)
			select {
			case err := <-reply:
				if err != context.DeadlineExceeded {
					t.Fatalf("notice delivery failure lost: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("no reply for local failure")
			}
		})
	}
}
