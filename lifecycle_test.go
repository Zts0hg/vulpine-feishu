package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

/* TestHostResultReplay exercises the production reader before result presentation. */
func TestHostResultReplay(t *testing.T) {
	b, _ := setup(t)
	want := strings.Repeat("正文__", (8<<20)/8+1)
	var wire bytes.Buffer
	enc := json.NewEncoder(&wire)
	for _, frame := range []message{
		{Kind: "result", Chat: "oc1", ID: "replayed", Text: want},
		{Kind: "ack", ID: "next", Version: 1},
	} {
		if err := enc.Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	input := hostInput(&wire)
	m, err := readMessage(input)
	if err != nil || m.ID != "replayed" {
		t.Fatalf("large result not received: %q %v", m.ID, err)
	}
	var rebuilt strings.Builder
	for _, p := range b.present(m) {
		_, part, ok := strings.Cut(p.Text, "\n")
		if !ok {
			t.Fatal("missing part number")
		}
		rebuilt.WriteString(part)
	}
	if rebuilt.String() != want {
		t.Fatal("result changed during delivery")
	}
	if tail, err := readMessage(input); err != nil || tail.ID != "next" {
		t.Fatalf("next frame unavailable: %q %v", tail.ID, err)
	}
}

func TestHostRejectsUnsupportedVersions(t *testing.T) {
	for _, value := range []string{"0", "null", "-1", "2", `0,"version":1`} {
		input := hostInput(strings.NewReader(`{"kind":"ack","id":"a","version":` + value + `}`))
		if _, err := readMessage(input); err == nil {
			t.Errorf("accepted version %s", value)
		}
	}
}

func TestMissingCredentialsAndDisallowedFixture(t *testing.T) {
	if os.Getenv("TEST_STARTUP") == "1" {
		main()
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "channel.json")
	if err := os.WriteFile(path, []byte(`{"fixture":"203.0.113.23:1","users":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	init, _ := json.Marshal(message{Kind: "init", Package: "feishu", Version: 1, Config: path, Projects: []string{"a"}})
	for _, tc := range []struct{ app, secret, want string }{
		{"", "never-print-this", "FEISHU_APP_ID"},
		{"test", " ", "FEISHU_APP_SECRET"},
		{"test", "never-print-this", ""},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMissingCredentialsAndDisallowedFixture$")
		cmd.Stdin = bytes.NewReader(init)
		cmd.Env = []string{"TEST_STARTUP=1", "FEISHU_APP_ID=" + tc.app, "FEISHU_APP_SECRET=" + tc.secret}
		data, err := cmd.CombinedOutput()
		var got message
		if err == nil || json.Unmarshal(data, &got) != nil || got.Kind != "error" || !strings.Contains(got.Error, tc.want) || bytes.Contains(data, []byte("never-print-this")) {
			t.Fatalf("unsafe or missing error: %s", data)
		}
	}
}

func TestInterruptedWorkInvalidatesDecisionAndProgress(t *testing.T) {
	b, c := setup(t)
	m := message{Kind: "progress", ID: "evt", State: "waiting", User: "u", Group: true, Chat: "oc1", Project: "client", Session: "sid", Reply: "incoming", Task: "t"}
	ctx := context.Background()
	if err := b.deliver(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.Kind = "approval"
	m.ID = "req"
	m.Request = "req"
	m.Text = "sensitive prompt"
	if err := b.deliver(ctx, m); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(b.statePath)
	if bytes.Contains(data, []byte("sensitive")) || bytes.Contains(data, []byte(c.out[1].buttons[0].Token)) {
		t.Fatal("secret persisted")
	}
	next, err := openBridge(b.init, "app")
	if err != nil {
		t.Fatal(err)
	}
	next.send = b.send
	next.submit = b.submit
	m.Kind = "result"
	m.ID = "interrupted"
	m.State = "interrupted"
	m.Text = "上次任务中断"
	if err := next.deliver(ctx, m); err != nil {
		t.Fatal(err)
	}
	if len(c.out) != 5 || c.out[4].Kind != "result" {
		t.Fatalf("missing card updates: got %d messages", len(c.out))
	}
	for _, d := range c.out[2:4] {
		if d.ID != c.out[0].ID && d.ID != c.out[1].ID || len(d.buttons) != 0 || d.State != "interrupted" {
			t.Fatal("wrong card update")
		}
	}
	if _, err = next.accept(ctx, incoming{ID: "act", User: m.User, Chat: m.Chat, Card: c.out[1].ID, Token: c.out[1].buttons[0].Token, Action: "allow"}); err != nil || len(c.in) != 0 {
		t.Fatal("stale approval accepted")
	}
}

func TestSuccessfulCancellationAndDenial(t *testing.T) {
	b, c := setup(t)
	ctx := context.Background()
	m := message{Kind: "progress", ID: "e", Chat: "oc1", Project: "client", Session: "session", User: "u", Task: "t", State: "queued"}
	for j, action := range []string{"cancel", "deny"} {
		if j == 1 {
			m.Kind = "approval"
			m.Request = "r"
			m.ID = "f"
		}
		if err := b.deliver(ctx, m); err != nil {
			t.Fatal(err)
		}
		d := c.out[j]
		token := d.buttons[j].Token
		for _, v := range []string{"", "forged", token, token} {
			b.accept(ctx, incoming{ID: randomID(), User: m.User, Chat: m.Chat, Card: d.ID, Action: action, Token: v, Text: "feedback"})
		}
		if len(c.in) != j+1 || c.in[j].Op != action || c.in[j].Task != "t" || !c.in[j].Group || c.in[j].Session != m.Session {
			t.Fatalf("invalid action accepted %+v", c.in)
		}
	}
	if c.in[1].Text != "feedback" {
		t.Fatal("lost denial feedback")
	}
}

func TestProjectPickerAndRevocation(t *testing.T) {
	b, c := setup(t)
	ctx := context.Background()
	m := message{Kind: "projects", ID: "evt", User: "v", Chat: "dm", Options: []string{"client", "server"}}
	if err := b.deliver(ctx, m); err != nil {
		t.Fatal(err)
	}
	d := c.out[0]
	if len(d.buttons) != 1 || d.buttons[0].Text != "client" {
		t.Fatal("invalid project visible")
	}
	i := incoming{User: m.User, ID: "action", Chat: m.Chat, Card: d.ID, Token: d.buttons[0].Token, Action: "project", Text: "/another/path"}
	b.cfg.Users["client"] = nil
	b.accept(ctx, i)
	if len(c.in) > 0 {
		t.Fatal("revoked membership accepted")
	}
	b.cfg.Users["client"] = []string{"v"}
	b.accept(ctx, i)
	if len(c.in) != 1 || c.in[0].Text != "client" {
		t.Fatal("untrusted project name")
	}
}

func TestFailedCardPersistenceDoesNotGrant(t *testing.T) {
	b, c := setup(t)
	b.statePath = filepath.Join(t.TempDir(), "missing", "state.json")
	ctx := context.Background()
	m := message{Kind: "approval", ID: "e", User: "u", Chat: "oc1", Project: "client", Session: "sid", Task: "t", Request: "r"}
	if err := b.deliver(ctx, m); err == nil {
		t.Fatal("ignored storage failure")
	}
	d := c.out[0]
	b.accept(ctx, incoming{ID: "action", User: "u", Chat: m.Chat, Card: d.ID, Token: d.buttons[0].Token, Action: "allow"})
	if len(c.in) > 0 {
		t.Fatal("failed card accepted")
	}
}
