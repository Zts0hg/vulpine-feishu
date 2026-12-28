package main

import (
	"context"
	"testing"
)

// TestPrivateSelectorProject preserves the origin across a later project switch.
func TestPrivateSelectorProject(t *testing.T) {
	for _, op := range []string{"sessions", "select", "archive", "restore"} {
		t.Run(op, func(t *testing.T) {
			b, c := setup(t)
			m := message{Kind: "sessions", ID: "id", User: "u", Chat: "dm", Project: "client", Items: []item{{"first", "First", "active"}, {"other", "Other", "archived"}}}
			if op == "restore" {
				m.State = "archived"
			}
			if err := b.deliver(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			card := c.out[0]
			for _, btn := range card.buttons {
				if btn.Op == op {
					i := incoming{ID: "click", Card: card.ID, User: m.User, Chat: m.Chat, Action: op, Token: btn.Token}
					if _, err := b.accept(t.Context(), i); err != nil || len(c.in) != 1 || c.in[0].Project != m.Project {
						t.Fatalf("lost project %s: %+v, %v", m.Project, c.in, err)
					}
					return
				}
			}
			t.Fatal("missing action")
		})
	}
}

func TestArchivedView(t *testing.T) {
	b, c := setup(t)
	m := message{Kind: "sessions", ID: "id", User: "u", Chat: "oc1", Project: "client", Items: []item{{"first", "First", "active"}, {"other", "Other", "archived"}}}
	if err := b.deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	btns := c.out[0].buttons
	if len(btns) != 3 || btns[2].Op != "sessions" || btns[2].Text != "archived" {
		t.Fatalf("expected archived view %+v", btns)
	}
	m.State = "archived"
	if err := b.deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	btns = c.out[1].buttons
	if len(btns) == 0 || btns[0].Op != "restore" || btns[0].Session != "other" {
		t.Fatal("archived items missing")
	}
}
