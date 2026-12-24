package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type capture struct {
	out    []delivery
	in     []message
	access []message
	fail   bool
}

func (c *capture) send(_ context.Context, d delivery) (string, error) {
	if c.fail {
		return "", errors.New("private error")
	}
	if d.ID == "" {
		d.ID = randomID()
	}
	c.out = append(c.out, d)
	return d.ID, nil
}

func setup(t *testing.T) (*bridge, *capture) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "channel.json")
	os.WriteFile(p, []byte(`{"groups":{"oc1":"client","oc2":"server"},"users":{"client":["u","v"],"server":["u"]}}`), 0600)
	b, err := openBridge(message{Kind: "init", Version: 1, Package: "feishu", Projects: []string{"client", "server"}, Config: p}, "app")
	if err != nil {
		t.Fatal(err)
	}
	c := new(capture)
	b.send = c.send
	b.submit = func(_ context.Context, m message) error {
		if m.Kind == "access" {
			c.access = append(c.access, m)
		} else {
			c.in = append(c.in, m)
		}
		return nil
	}
	return b, c
}

func TestChannelConfigurationAndManifest(t *testing.T) {
	data, err := os.ReadFile("vulpine-package.json")
	if err != nil || !json.Valid(data) {
		t.Fatal("manifest unavailable")
	}
	p := filepath.Join(t.TempDir(), "channel.json")
	for _, s := range []string{`{"groups":{"oc":"unknown"}}`, `{"users":{"unknown":["uid"]}}`, `{"Users":{"a":["u"]},"users":{}}`, `{"users":{},"users":{"a":["u"]}}`, `{"groups":{"oc":"a","oc":"a"}}`, `{"users":{"a":[""]}}`, `{"secret":"bad"}`} {
		os.WriteFile(p, []byte(s), 0600)
		if _, err := openBridge(message{Kind: "init", Version: 1, Package: "feishu", Projects: []string{"a"}, Config: p}, "app"); err == nil {
			t.Fatalf("accepted %s", s)
		}
	}
	if _, err := openBridge(message{Kind: "init", Version: 2, Package: "feishu", Projects: []string{"a"}, Config: p}, "app"); err == nil {
		t.Error("unknown protocol")
	}
}

/* TestPrivateRefusalAccess checks the notification contains no denied command or card content. */
func TestPrivateRefusalAccess(t *testing.T) {
	for _, i := range []incoming{
		{ID: "none", Chat: "dm", User: "x", Text: "private task"},
		{ID: "project", Chat: "dm", User: "v", Text: "/project server"},
		{ID: "link", Chat: "dm", User: "v", Reply: "old", Text: "private task"},
		{ID: "callback", Chat: "dm", User: "v", Card: "expired", Action: "allow", Token: "private token"},
		{ID: "identity", Chat: "dm", User: "x", Text: "/whoami"},
		{ID: "group", Chat: "oc2", User: "v", Group: true, Mention: true, Text: "private task"},
	} {
		t.Run(i.ID, func(t *testing.T) {
			b, c := setup(t)
			b.Links["old"] = reference{Chat: "dm", Project: "server", Session: "old session"}
			if _, err := b.accept(t.Context(), i); err != nil {
				t.Fatal(err)
			}
			if len(c.in) != 0 {
				t.Fatal("submitted a rejected operation")
			}
			if i.ID == "identity" || i.Group {
				if len(c.access) != 0 {
					t.Fatal("unrelated access update")
				}
				return
			}
			if len(c.access) != 1 {
				t.Fatal("lost access update")
			}
			m := c.access[0]
			if m.ID != "access-"+i.ID || m.Chat != "dm" || m.User != i.User || !slices.Equal(m.Allowed, b.eligible(i.User)) {
				t.Fatalf("wrong authorization scope: %+v", m)
			}
			raw, err := json.Marshal(m)
			var fields map[string]any
			if err != nil || json.Unmarshal(raw, &fields) != nil {
				t.Fatal("bad access frame")
			}
			for key := range fields {
				switch key {
				case "kind", "id", "chat", "user", "allowed":
				default:
					t.Fatalf("unexpected payload field %q", key)
				}
			}
			b.submit = func(context.Context, message) error { return os.ErrClosed }
			if _, err := b.accept(t.Context(), i); !errors.Is(err, os.ErrClosed) {
				t.Fatal("lost update was acknowledged")
			}
		})
	}
}

func TestChatRouting(t *testing.T) {
	b, c := setup(t)
	ctx := context.Background()
	for _, tc := range []struct {
		chat, user, text, op, contains string
		group, mentioned               bool
	}{
		{"oc1", "u", "ignored", "", "", true, false},
		{"oc1", "u", "hello", "task", "", true, true},
		{"oc1", "u", "/new 登录", "new", "", true, true},
		{"oc1", "u", "/session", "sessions", "", true, true},
		{"oc1", "u", "/session 登录", "select", "", true, true},
		{"oc1", "u", "/project server", "", "绑定", true, true},
		{"oc2", "v", "secret", "", "无权", true, true},
		{"oc3", "v", "secret", "", "未绑定", true, true},
		{"oc3", "x", "/whoami", "", "oc3", true, true},
		{"dm", "x", "/whoami", "", "x", false, false},
		{"dm", "x", "project", "", "无权", false, false},
		{"dm", "u", "/project", "projects", "", false, false},
		{"dm", "v", "/project client", "project", "", false, false},
		{"dm", "u", "test", "task", "", false, false},
	} {
		c.in = nil
		c.out = nil
		_, err := b.accept(ctx, incoming{ID: "m", Chat: tc.chat, User: tc.user, Group: tc.group, Mention: tc.mentioned, Text: tc.text})
		if err != nil {
			t.Fatal(err)
		}
		if tc.op != "" {
			if len(c.in) != 1 || c.in[0].Op != tc.op || !slices.Contains(c.in[0].Allowed, "client") || tc.group && c.in[0].Project != "client" {
				t.Fatalf("%+v: %+v", tc, c.in)
			}
		} else if len(c.in) != 0 {
			t.Fatalf("admitted %+v", tc)
		}
		if tc.contains != "" && (len(c.out) != 1 || !strings.Contains(c.out[0].Text, tc.contains)) {
			t.Fatalf("%+v: %+v", tc, c.out)
		}
		if tc.contains == "" && len(c.out) != 0 {
			t.Fatal("unexpected reply")
		}
	}
}

func TestReferencesAndCards(t *testing.T) {
	b, c := setup(t)
	ctx := context.Background()
	b.accept(ctx, incoming{ID: "m", Chat: "oc1", User: "u", Text: "run", Group: true, Mention: true, Thread: "th"})
	m := message{Kind: "progress", ID: "e", Chat: "oc1", User: "u", Project: "client", Session: "0123456789ab", Name: "login", Task: "t", Reply: "m", State: "queued"}
	deliver := func() {
		t.Helper()
		if err := b.deliver(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	deliver()
	m.State = "running"
	m.ID = "e2"
	deliver()
	if len(c.out) != 2 || c.out[0].ID != c.out[1].ID || !strings.Contains(c.out[0].Text, m.Session) {
		t.Fatalf("progress %+v", c.out)
	}
	m.Kind = "approval"
	m.ID = "e3"
	m.Text = "risk"
	m.Request = "r"
	deliver()
	approval := c.out[2]
	if approval.ID == c.out[0].ID {
		t.Fatal("approval replaced progress")
	}
	i := incoming{ID: "click", Chat: m.Chat, User: "v", Card: approval.ID, Action: "allow", Token: approval.buttons[0].Token}
	b.accept(ctx, i)
	i.User = "u"
	i.Chat = "oc2"
	b.accept(ctx, i)
	if len(c.in) != 1 {
		t.Fatal("accepted foreign response")
	}
	i.Chat = m.Chat
	b.accept(ctx, i)
	b.accept(ctx, i)
	if len(c.in) != 2 || c.in[1].Request != "r" || c.in[1].Op != "allow" {
		t.Fatalf("response %+v", c.in)
	}
	m.Kind = "question"
	m.ID = "e4"
	m.Request = "q"
	m.Text = "where?"
	m.Options = []string{"a", "b"}
	deliver()
	q := c.out[len(c.out)-1]
	i.ID = "a2"
	i.Card = q.ID
	i.Action = "answer"
	i.Token = q.buttons[len(q.buttons)-1].Token
	i.Text = "free"
	b.accept(ctx, i)
	if len(c.in) != 3 || c.in[2].Text != "free" {
		t.Fatalf("bad answer %+v", c.in)
	}
	m.Kind = "progress"
	m.State = "timeout"
	m.ID = "e5"
	deliver()
	i.Card = c.out[0].ID
	i.Action = "cancel"
	i.Token = c.out[0].buttons[0].Token
	b.accept(ctx, i)
	if len(c.in) != 3 {
		t.Fatal("stale cancellation")
	}
	reopened, err := openBridge(b.init, "app")
	if err != nil {
		t.Fatal(err)
	}
	reopened.submit = b.submit
	reopened.send = b.send
	for _, ref := range []string{"m", c.out[0].ID, approval.ID, ""} {
		_, err := reopened.accept(ctx, incoming{ID: randomID(), Chat: "oc1", User: "v", Group: true, Mention: true, Reply: ref, Thread: "th", Text: "more"})
		if err != nil || c.in[len(c.in)-1].Session != m.Session {
			t.Fatalf("lost reply to %q", ref)
		}
	}
}

func TestCompleteDelivery(t *testing.T) {
	b, c := setup(t)
	m := message{Kind: "result", ID: "a", Chat: "oc1", Project: "client", Session: "sid", Name: "登录", Task: "t", Text: strings.Repeat("🦊中\\\n", 25000)}
	if err := b.deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(c.out) < 2 {
		t.Fatal("not split")
	}
	var got strings.Builder
	for _, d := range c.out {
		_, body, ok := strings.Cut(d.Text, "\n")
		if !ok || !strings.Contains(d.Text, "client") || !strings.Contains(d.Text, "sid") {
			t.Fatal("lost label")
		}
		got.WriteString(body)
	}
	if got.String() != m.Text {
		t.Fatal("incomplete output")
	}
	c.fail = true
	m.ID = "b"
	if err := b.deliver(context.Background(), m); err == nil {
		t.Fatal("lost failure")
	}
}
