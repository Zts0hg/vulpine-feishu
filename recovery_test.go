package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// TestOverlappingSourceAck pauses the old submitter after the channel has
// consumed its sessionless acknowledgement but before submit's deferred cleanup.
func TestOverlappingSourceAck(t *testing.T) {
	ctx := t.Context()
	b, h, writes := intakeBridge(t)
	i := incoming{ID: "picker", User: "u", Chat: "oc1", Group: true, Mention: true, Thread: "topic", Text: "/session"}
	if err := b.rememberSource(i); err != nil {
		t.Fatal(err)
	}
	old := make(chan struct{}, 1)
	h.waiting.Store(i.ID, old)
	resolve := func() {
		t.Helper()
		ack := `{"kind":"ack","id":"picker","chat":"oc1","state":"resolved"}` + "\n"
		if err := h.receive(ctx, hostInput(strings.NewReader(ack)), b, nil); err != io.EOF {
			t.Fatal(err)
		}
	}
	resolve()
	if len(old) != 1 || len(b.Topics) != 0 {
		t.Fatal("original acknowledgement was not processed")
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.accept(ctx, i)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatal("overlap skipped the new submission", err)
	case m := <-writes:
		if m.ID != i.ID || m.State != "track" {
			t.Fatal("unexpected input", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no input")
	}
	h.waiting.CompareAndDelete(i.ID, old)
	resolve()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok := b.lookup(incoming{ID: "follow", Chat: i.Chat, Thread: i.Thread}); !ok || len(b.Topics) != 0 {
		t.Fatal("a resolved duplicate blocked the topic")
	}
}

// A topic-only follow-up must never fall back to a different personal
// selection because a partial restore omitted the adapter's records.
func TestMissingChannelStateAfterTopicSelection(t *testing.T) {
	b, _ := setup(t)
	for _, i := range []incoming{
		{ID: "login", Thread: "login-topic", Text: "/new login"},
		{ID: "payment", Text: "/new payment"},
	} {
		i.Chat, i.User, i.Group, i.Mention = "oc1", "u", true, true
		if _, err := b.accept(t.Context(), i); err != nil {
			t.Fatal(err)
		}
		if _, err := b.bindSource(message{Kind: "ack", Reply: i.ID, Chat: i.Chat, Project: "client", Session: i.ID}); err != nil {
			t.Fatal(err)
		}
	}
	follow := incoming{ID: "follow", Chat: "oc1", Thread: "login-topic"}
	checkTopic := func() {
		t.Helper()
		next, err := openBridge(b.init, "app")
		if err != nil {
			t.Fatal(err)
		}
		if ref, ok := next.lookup(follow); !ok || ref.Session != "login" {
			t.Fatalf("lost topic association: %+v, ok=%v", ref, ok)
		}
	}
	backup := b.statePath + ".backup"
	if err := os.Rename(b.statePath, backup); err != nil {
		t.Fatal(err)
	}
	if next, err := openBridge(b.init, "app"); err == nil {
		ref, ok := next.lookup(follow)
		t.Fatalf("reopened without channel-state.json: target %q, allowed=%v", ref.Session, ok)
	}
	if err := os.Rename(backup, b.statePath); err != nil {
		t.Fatal(err)
	}
	checkTopic()
}

func TestChannelStateInitialization(t *testing.T) {
	b, c := setup(t)
	marker := b.statePath + ".initialized"
	if _, err := openBridge(b.init, "app"); err != nil {
		t.Fatal("unused channel cannot reopen", err)
	}
	// A failed marker write must prevent submission even after the state
	// rename. The resulting markerless file is also a valid legacy store.
	if err := os.Mkdir(marker, 0700); err != nil {
		t.Fatal(err)
	}
	source := incoming{ID: "source", Chat: "oc1", User: "u", Group: true, Mention: true, Thread: "topic", Text: "/new login"}
	if _, err := b.accept(t.Context(), source); err == nil || len(c.in) != 0 {
		t.Fatal("submitted without recording initialization")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	next, err := openBridge(b.init, "app")
	if err != nil || next.Topics[source.ID].Thread != source.Thread {
		t.Fatal("could not recover the pending source", err)
	}
	if err := os.Remove(b.statePath); err != nil {
		t.Fatal(err)
	}
	if _, err := openBridge(b.init, "app"); err == nil {
		t.Fatal("missing legacy state was treated as an unused channel")
	}
}

// TestSourcePersistenceFailure retries both sides of the source record commit.
func TestSourcePersistenceFailure(t *testing.T) {
	t.Run("new delivery", func(t *testing.T) {
		b, c := setup(t)
		ctx := t.Context()
		i := incoming{ID: "lost", User: "u", Chat: "oc1", Group: true, Mention: true, Thread: "topic", Text: "/new login"}
		path := b.statePath
		b.statePath = path + "/missing/state.json"
		if _, err := b.accept(ctx, i); err == nil {
			t.Fatal("missing storage failure")
		}
		b.statePath = path
		i.ID, i.Text = "current", "/new payment"
		if _, err := b.accept(ctx, i); err != nil || len(c.in) != 1 {
			t.Fatal(err, c.in)
		}
		m := message{Kind: "ack", Reply: i.ID, Chat: i.Chat, Project: "client", Session: "payment"}
		if _, err := b.bindSource(m); err != nil || b.Links["thread:topic"].Session != "payment" || len(b.Topics) != 0 {
			t.Fatal("the failed first input blocked a new source", err)
		}
	})
	for _, tc := range []struct {
		chat, thread string
		group        bool
	}{{"dm", "", false}, {"oc1", "", true}, {"oc1", "topic", true}, {"dm", "topic", false}} {
		b, c := setup(t)
		ctx := t.Context()
		source := incoming{ID: "original", User: "u", Chat: tc.chat, Group: tc.group, Mention: true, Thread: tc.thread, Text: "/new login"}
		path := b.statePath
		b.statePath = path + "/missing/state.json"
		for range 2 {
			if _, err := b.accept(ctx, source); err == nil || len(c.in) != 0 || len(b.Topics) != 0 {
				t.Error("failed source write left an admission or a pending source")
			}
		}
		b.statePath = path
		if _, err := b.accept(ctx, source); err != nil || len(c.in) != 1 {
			t.Error("retry not submitted exactly once", err)
		}
		recovered, err := openBridge(b.init, "app")
		if err != nil || recovered.Topics[source.ID].Chat != source.Chat {
			t.Fatal("retry cannot recover the committed route", err)
		}
		m := message{Kind: "ack", Reply: source.ID, Chat: source.Chat, Project: "client", Session: "login"}
		recovered.statePath = path + "/missing/state.json"
		if _, err := recovered.bindSource(m); err == nil || len(recovered.Topics) != 1 {
			t.Error("failed confirmation lost its recovery source")
		}
		recovered, err = openBridge(b.init, "app")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := recovered.bindSource(m); err != nil {
			t.Fatal(err)
		}
		next, err := openBridge(b.init, "app")
		if err != nil || next.Links[source.ID].Session != m.Session || len(next.Topics) != 0 {
			t.Fatal("association not durable after successful retry", err)
		}
	}
}

// TestSourcePrecedence checks the strongest reference before any weaker alternative.
func TestSourcePrecedence(t *testing.T) {
	for _, thread := range []string{"", "bound"} {
		for _, group := range []bool{false, true} {
			for _, parent := range []bool{true, false} {
				b, c := setup(t)
				ctx := t.Context()
				first := incoming{ID: "new", User: "u", Chat: "dm", Group: group, Mention: true, Thread: thread, Text: "/new payment"}
				if group {
					first.Chat = "oc1"
				}
				old := reference{Chat: first.Chat, Session: "login", Project: "client", Thread: thread != ""}
				b.Links["old"] = old
				if thread != "" {
					b.Links["thread:"+thread] = old
				}
				if _, err := b.accept(ctx, first); err != nil {
					t.Fatal(err)
				}
				follow := first
				follow.ID, follow.Text, follow.Root = "early", "run", first.ID
				if group {
					follow.User = "v"
				}
				if parent {
					follow.Reply, follow.Root = first.ID, "old"
				}
				if _, err := b.accept(ctx, follow); err != nil || len(c.in) != 1 || len(c.out) != 1 {
					t.Errorf("pending reference fell through: thread=%q parent=%t, inputs=%+v", thread, parent, c.in)
				}
				if c.in[0].State != "track" {
					t.Error("missing source lookup")
				}
				restart := func() {
					t.Helper()
					next, err := openBridge(b.init, "app")
					if err != nil {
						t.Fatal(err)
					}
					next.send, next.submit = c.send, b.submit
					b = next
				}
				restart()
				m := message{Kind: "notice", Reply: first.ID, ID: "response", Chat: first.Chat, User: first.User, Group: group, Project: "client", Session: "payment", Text: "created"}
				c.fail = true
				if err := b.deliver(ctx, m); err == nil {
					t.Fatal("missing delivery failure")
				}
				c.fail = false
				restart()
				want := reference{Chat: first.Chat, Session: m.Session, Project: m.Project, Thread: thread != ""}
				if b.Links[first.ID] != want || b.Links["thread:"].Session != "" {
					t.Errorf("lost original reference: thread=%q, links=%+v", thread, b.Links)
				}
				follow.ID = "late"
				n := len(c.in)
				if _, err := b.accept(ctx, follow); err != nil || len(c.in) != n+1 || c.in[n].Session != m.Session {
					t.Errorf("resolved target did not win: %+v", c.in)
				}
				if thread != "" && b.Links["thread:"+thread] != old {
					t.Error("rebound a shared thread")
				}
			}
		}
	}
}

// TestTopicSourceOrder replays confirmations in reverse order with an intervening restart.
func TestTopicSourceOrder(t *testing.T) {
	for _, first := range []string{"login", ""} {
		b, c := setup(t)
		ctx := t.Context()
		for _, id := range []string{"z-first", "a-second", "z-first"} {
			if _, err := b.accept(ctx, incoming{ID: id, Chat: "oc1", User: "u", Group: true, Mention: true, Thread: "topic", Text: "/session " + id}); err != nil {
				t.Fatal(err)
			}
		}
		restore := func() {
			t.Helper()
			next, err := openBridge(b.init, "app")
			if err != nil {
				t.Fatal(err)
			}
			next.send, next.submit = c.send, b.submit
			b = next
		}
		resolve := func(id, session string) {
			t.Helper()
			_, err := b.bindSource(message{Kind: "ack", Reply: id, Chat: "oc1", Project: "client", Session: session})
			if err != nil {
				t.Fatal(err)
			}
		}
		restore()
		resolve("a-second", "payment")
		restore()
		if b.Links["thread:topic"].Session != "" {
			t.Error("later command bound a pending topic")
		}
		if ref, ok := b.lookup(incoming{Chat: "oc1", Reply: "a-second", Root: "z-first", Thread: "topic"}); !ok || ref.Session != "payment" {
			t.Error("known direct response blocked by pending root")
		}
		resolve("z-first", first)
		restore()
		want := first
		if want == "" {
			want = "payment"
		}
		if len(b.Topics) != 0 || b.Links["thread:topic"].Session != want || b.Links["a-second"].Session != "payment" {
			t.Fatalf("first=%q links=%+v sources=%+v", first, b.Links, b.Topics)
		}
	}
}

// TestTopicDuplicateAck models the host's acknowledgement-only path after a redelivery.
func TestTopicDuplicateAck(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{"picker", "command"} {
		t.Run(mode, func(t *testing.T) {
			b, c := setup(t)
			first := incoming{ID: "source", User: "u", Chat: "oc1", Group: true, Mention: true, Thread: "topic", Text: "/session"}
			if mode == "command" {
				first.Text = "/new login"
			}
			if _, err := b.accept(ctx, first); err != nil {
				t.Fatal(err)
			}
			if c.in[0].State != "track" {
				t.Error("missing route tracking")
			}
			want := "login"
			if mode == "picker" {
				want = ""
				if err := b.deliver(ctx, message{Kind: "sessions", Chat: first.Chat, ID: "picker", Reply: first.ID}); err != nil {
					t.Fatal(err)
				}
				if _, err := b.accept(ctx, first); err != nil {
					t.Fatal(err)
				}
			}
			next, err := openBridge(b.init, "app")
			if err != nil {
				t.Fatal(err)
			}
			next.send, next.submit = b.send, b.submit
			b = next
			ack := `{"kind":"ack","id":"source","chat":"oc1","state":"resolved","project":"client","session":"` + want + `"}` + "\n"
			h := new(host)
			if err := h.receive(ctx, hostInput(strings.NewReader(ack)), b, nil); err != io.EOF {
				t.Fatal(err)
			}
			n := len(c.in)
			first.User, first.ID, first.Text = "v", "follow", "run"
			if _, err := b.accept(ctx, first); err != nil || len(c.in) != n+1 || c.in[n].Session != want {
				t.Fatal("unresolved source after acknowledgement", c.in, err)
			}
		})
	}
}

// TestBufferedTopicRoute uses a host decision even when the outbound loop has not run yet.
func TestBufferedTopicRoute(t *testing.T) {
	b, c := setup(t)
	ctx := t.Context()
	i := incoming{ID: "first", User: "u", Chat: "oc1", Group: true, Mention: true, Thread: "topic", Text: "work"}
	if _, err := b.accept(ctx, i); err != nil {
		t.Fatal(err)
	}
	h := new(host)
	queue := make(chan message, 1)
	stream := hostInput(strings.NewReader(`{"kind":"progress","id":"event","chat":"oc1","project":"client","session":"login","reply":"first","state":"queued","task":"t"}` + "\n"))
	if err := h.receive(ctx, stream, b, queue); err != io.EOF {
		t.Fatal(err)
	}
	i.User, i.ID = "v", "second"
	if _, err := b.accept(ctx, i); err != nil || len(c.in) != 2 || c.in[1].Session != "login" {
		t.Fatalf("host route still waiting for IM delivery: %+v", c.in)
	}
	if err := b.deliver(ctx, <-queue); err != nil || len(c.out) != 1 || !c.out[0].thread {
		t.Fatal("buffered event lost its topic")
	}
}

// TestPendingTopicFollowup covers intake while an unrelated platform send delays the first output.
func TestPendingTopicFollowup(t *testing.T) {
	for _, mode := range []string{"queued", "recovered"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			b, c := setup(t)
			first := incoming{ID: "first", User: "u", Chat: "oc1", Group: true, Mention: true, Thread: "topic", Text: "work"}
			accept := func(i incoming) {
				t.Helper()
				if _, err := b.accept(ctx, i); err != nil {
					t.Fatal(err)
				}
			}
			accept(first)
			if mode == "recovered" {
				next, err := openBridge(b.init, "app")
				if err != nil {
					t.Fatal(err)
				}
				next.send, next.submit = c.send, b.submit
				b = next
			}
			follow := first
			follow.User, follow.ID = "v", "second"
			accept(follow)
			if len(c.in) != 1 || len(c.out) != 1 || !strings.Contains(c.out[0].Text, "重发") {
				t.Fatalf("pending topic fell through to sender preference: %+v", c.in)
			}
			accept(first)
			other := follow
			other.Thread, other.ID = "different", "third"
			accept(other)
			if len(c.in) != 3 || c.in[1].ID != first.ID || c.in[2].Session != "" {
				t.Fatal("blocked redelivery or a separate topic")
			}
			m := message{Kind: "progress", ID: "queued", Reply: first.ID, Chat: first.Chat, User: first.User, Group: true, Project: "client", Session: "login", Task: "t", State: "queued"}
			if err := b.deliver(ctx, m); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"new1", "new2"} {
				follow.ID = id
				accept(follow)
			}
			if len(c.in) != 5 || c.in[3].Session != m.Session || c.in[4].Session != m.Session {
				t.Fatalf("lost bound session: %+v", c.in)
			}
		})
	}
}

/* TestTopicOnFailedFirstDelivery keeps a colleague's topic attached across delivery failures and restarts. */
func TestTopicOnFailedFirstDelivery(t *testing.T) {
	for _, mode := range []string{"failed", "restart", "restart-before-progress"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			b, c := setup(t)
			first := incoming{ID: "first", User: "u", Chat: "oc1", Group: true, Mention: true, Thread: "topic", Text: "private prompt"}
			if _, err := b.accept(ctx, first); err != nil {
				t.Fatal(err)
			}
			reopen := func() {
				t.Helper()
				raw, err := os.ReadFile(b.statePath)
				if err != nil || strings.Contains(string(raw), first.Text) {
					t.Fatal("expected durable topic metadata only")
				}
				next, err := openBridge(b.init, "app")
				if err != nil {
					t.Fatal(err)
				}
				next.submit, next.send = b.submit, c.send
				b = next
			}
			m := message{Kind: "progress", ID: "queue", Reply: first.ID, Chat: first.Chat, User: first.User, Group: true, Project: "client", Session: "login", Task: "task", State: "queued"}
			if mode == "restart-before-progress" {
				reopen()
			} else {
				c.fail = true
				if err := b.deliver(ctx, m); err == nil {
					t.Fatal("missing send failure")
				}
				c.fail = false
				if mode == "restart" {
					reopen()
				}
			}
			m.Kind, m.ID, m.State, m.Text = "result", "final", "interrupted", "interrupted"
			if err := b.deliver(ctx, m); err != nil {
				t.Fatal(err)
			}
			if len(c.out) != 1 || !c.out[0].thread {
				t.Fatal("result lost the original topic")
			}
			reopen()
			for _, reply := range []string{"", first.ID, c.out[0].ID} {
				follow := incoming{ID: randomID(), User: "v", Chat: "oc1", Group: true, Mention: true, Thread: "topic", Reply: reply, Text: "continue"}
				before := len(c.in)
				if _, err := b.accept(ctx, follow); err != nil || len(c.in) != before+1 || c.in[before].Session != m.Session {
					t.Fatalf("wrong session for %q", reply)
				}
			}
			before := len(c.in)
			if _, err := b.accept(ctx, incoming{ID: "foreign", User: "u", Chat: "oc2", Group: true, Mention: true, Thread: "topic", Text: "other"}); err != nil || len(c.in) != before {
				t.Fatal("cross-chat topic fallback")
			}
		})
	}
}

/* TestPendingResultRetention covers a delayed retry after other deliveries and a restart. */
func TestPendingResultRetention(t *testing.T) {
	for _, mode := range []string{"patch", "part"} {
		t.Run(mode, func(t *testing.T) {
			b, c := setup(t)
			ctx := t.Context()
			m := message{ID: "result", Kind: "result", Chat: "chat", User: "u", Task: "t", State: "interrupted", Session: "s", Project: "client", Text: strings.Repeat("中", 12000)}
			if mode == "patch" {
				b.Progress[m.Task] = "patch"
			}
			b.send = func(ctx context.Context, d delivery) (string, error) {
				if d.ID == "patch" || mode == "part" && len(c.out) == 1 {
					return "", os.ErrClosed
				}
				return c.send(ctx, d)
			}
			if b.deliver(ctx, m) == nil {
				t.Fatal("missing delivery failure")
			}
			for id := range b.Delivered {
				b.Delivered[id] = time.Now().Add(-25 * time.Hour)
			}
			b.send = c.send
			other := m
			other.Task, other.ID, other.Text = "other", "second", "different"
			if err := b.deliver(ctx, other); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				recovered, err := openBridge(b.init, "app")
				if err != nil {
					t.Fatal(err)
				}
				recovered.send = c.send
				b = recovered
				if err := recovered.deliver(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			counts := map[string]int{}
			for _, d := range c.out {
				if d.Kind == "result" {
					counts[d.uuid]++
				}
			}
			if len(counts) != 4 {
				t.Fatalf("missing text parts: %v", counts)
			}
			for _, n := range counts {
				if n != 1 {
					t.Fatalf("delivered a recorded part again: %v", counts)
				}
			}
			for id := range b.Delivered {
				b.Delivered[id] = time.Now().Add(-25 * time.Hour)
			}
			other.ID = "third"
			if err := b.deliver(ctx, other); err != nil {
				t.Fatal(err)
			}
			if len(b.Delivered) != 1 {
				t.Fatal("old receipts still retained after successful completion")
			}
		})
	}
}

/* TestRetryTerminalCards keeps failed patches retryable without repeating a delivered result. */
func TestRetryTerminalCards(t *testing.T) {
	for _, failed := range []string{"progress", "decision", "both"} {
		t.Run(failed, func(t *testing.T) {
			b, c := setup(t)
			ctx := t.Context()
			b.Progress["t"] = "progress"
			b.Decisions["t"] = "decision"
			for _, id := range []string{"progress", "decision"} {
				b.cards[id] = delivery{message: message{Task: "t"}}
			}
			if err := b.save(); err != nil {
				t.Fatal(err)
			}
			m := message{ID: "result", Kind: "result", Chat: "chat", User: "u", Task: "t", State: "interrupted", Session: "s", Project: "client", Text: "stopped"}
			b.send = func(ctx context.Context, d delivery) (string, error) {
				if d.ID != "" && (d.ID == failed || failed == "both") {
					return "", context.DeadlineExceeded
				}
				return c.send(ctx, d)
			}
			if b.deliver(ctx, m) == nil || len(b.cards) != 0 {
				t.Fatal("failed patch should revoke authority immediately but retain the delivery error")
			}
			for range 2 {
				recovered, err := openBridge(b.init, "app")
				if err != nil {
					t.Fatal(err)
				}
				recovered.send = c.send
				if err := recovered.deliver(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			count := map[string]int{}
			for _, d := range c.out {
				if d.Kind == "result" {
					count["text"]++
				} else {
					count[d.ID]++
				}
			}
			if count["progress"] != 1 || count["decision"] != 1 || count["text"] != 1 {
				t.Fatalf("successful deliveries: %v", count)
			}
		})
	}
}

/* TestRetryReceiptPersistence never reports a saved terminal receipt after a failed write. */
func TestRetryReceiptPersistence(t *testing.T) {
	b, c := setup(t)
	ctx := t.Context()
	m := message{ID: "result", Kind: "result", Chat: "chat", User: "u", Task: "t", State: "interrupted", Session: "s", Project: "client", Text: "stopped"}
	path := b.statePath
	b.statePath = path + "/missing/state.json"
	for range 2 {
		if b.deliver(ctx, m) == nil {
			t.Fatal("acknowledged an unsaved receipt")
		}
	}
	b.statePath = path
	if err := b.deliver(ctx, m); err != nil {
		t.Fatal(err)
	}
	recovered, err := openBridge(b.init, "app")
	if err != nil {
		t.Fatal(err)
	}
	recovered.send = c.send
	if err := recovered.deliver(ctx, m); err != nil {
		t.Fatal(err)
	}
	if len(c.out) != 1 {
		t.Fatalf("result text delivered %d times", len(c.out))
	}
}

func TestResultReceiptLossAndPartialRecovery(t *testing.T) {
	b, c := setup(t)
	m := message{Kind: "result", ID: "one", Chat: "chat", User: "u", Session: "session", Project: "client", Task: "t", Text: strings.Repeat("中", 12000)}
	ctx := context.Background()
	b.send = func(ctx context.Context, d delivery) (string, error) {
		if len(c.out) == 1 {
			return "", os.ErrClosed
		}
		return c.send(ctx, d)
	}
	if b.deliver(ctx, m) == nil {
		t.Fatal("missing part failure")
	}
	for j := 0; j < 2; j++ {
		recovered, err := openBridge(b.init, "app")
		if err != nil {
			t.Fatal(err)
		}
		recovered.send = c.send
		if err = recovered.deliver(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.out) != 3 {
		t.Fatalf("delivered %d parts, expected 3", len(c.out))
	}
}

func TestRejectedUnlinkedAndForeignReplies(t *testing.T) {
	b, c := setup(t)
	b.Links["other"] = reference{Chat: "oc2", Session: "two", Project: "server"}
	for _, id := range []string{"other", "missing"} {
		b.accept(context.Background(), incoming{ID: "m", Chat: "oc1", User: "u", Group: true, Mention: true, Reply: id, Text: "x"})
	}
	if len(c.in) != 0 || len(c.out) != 2 {
		t.Fatal("fell through to default")
	}
}

func TestPresentationSuppressesDuplicateStateText(t *testing.T) {
	b, _ := setup(t)
	for _, m := range []message{{Kind: "progress", State: "running", Text: "执行中"}, {Kind: "progress", State: "completed", Text: "completed"}, {Kind: "projects", Text: "请选择项目，选好后请重新发送任务。"}} {
		text := b.present(m)[0].Text
		if strings.Count(text, "执行中") > 1 || strings.Contains(text, "completed") || strings.Count(text, "请选择项目") > 1 {
			t.Fatal(text)
		}
	}
}
