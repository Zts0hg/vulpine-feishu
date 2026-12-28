package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestSelectorPagesStayUsable(t *testing.T) {
	for _, kind := range []string{"sessions", "archived", "projects"} {
		t.Run(kind, func(t *testing.T) {
			b, c := setup(t)
			ctx := context.Background()
			m := message{ID: "evt", Kind: "sessions", Chat: "oc1", User: "u", Group: true, Project: "client"}
			op := "archive"
			switch kind {
			case "archived":
				m.State = "archived"
				op = "restore"
			case "projects":
				m.Kind = "projects"
				m.Group = false
				m.Project = ""
				m.Chat = "dm"
				op = "project"
			}
			for n := 0; n < 80; n++ {
				id := fmt.Sprintf("%012d", n)
				name := strings.Repeat("测<", 34) + id
				if kind == "projects" {
					b.cfg.Users[name] = []string{"u"}
					b.init.Projects = append(b.init.Projects, name)
					m.Options = append(m.Options, name)
				} else {
					m.Items = append(m.Items, item{id, name, m.State})
				}
			}
			if kind == "sessions" {
				m.Items = append(m.Items, item{"old", "old", "archived"})
			}
			if err := b.deliver(ctx, m); err != nil {
				t.Fatal(err)
			}
			if len(c.out) < 2 {
				t.Fatal("expected multiple pages")
			}
			seen := make(map[string]bool)
			for index, d := range c.out {
				raw, _ := json.Marshal(d.Card)
				encoded, _ := json.Marshal(string(raw))
				if len(encoded) > 24000 || !strings.Contains(d.Text, fmt.Sprintf("%d/%d", index+1, len(c.out))) {
					t.Fatalf("oversized or unnumbered page %s", d.Text)
				}
				view := false
				for i, btn := range d.buttons {
					if btn.Op == "sessions" {
						view = true
						continue
					}
					if btn.Op == "select" {
						if i+1 >= len(d.buttons) || d.buttons[i+1].Op != "archive" || btn.Session != d.buttons[i+1].Session {
							t.Fatal("split operation pair")
						}
						continue
					}
					if seen[btn.Text] || btn.Op != op {
						t.Fatal("duplicate or invalid option")
					}
					seen[btn.Text] = true
				}
				if kind == "sessions" && !view {
					t.Fatal("archive entry unreachable")
				}
			}
			if len(seen) != 80 {
				t.Fatalf("missing choices: %d", len(seen))
			}
			for _, d := range []delivery{c.out[0], c.out[len(c.out)-1]} {
				for _, btn := range d.buttons {
					if btn.Op != op {
						continue
					}
					_, err := b.accept(ctx, incoming{ID: randomID(), User: "u", Chat: m.Chat, Card: d.ID, Action: op, Token: btn.Token})
					if err != nil {
						t.Fatal(err)
					}
					break
				}
			}
			if len(c.in) != 2 {
				t.Fatalf("expired a sibling page: %+v", c.in)
			}
			old := c.out[1]
			m.ID = "fresh"
			if err := b.deliver(ctx, m); err != nil {
				t.Fatal(err)
			}
			if _, ok := b.cards[old.ID]; ok {
				t.Fatal("replaced selector is still actionable")
			}
		})
	}
}
