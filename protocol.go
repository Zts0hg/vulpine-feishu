/* Package main implements the Feishu adapter for Vulpine service protocol v1. */
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

const maxFrame = 8 << 20

type item struct {
	Session string `json:"session"`
	Name    string `json:"name"`
	State   string `json:"state"`
}

/* message contains only the portable Vulpine protocol fields. */
type message struct {
	routed    chan<- struct{}
	ExpiresAt int64    `json:"expiresAt,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	ID        string   `json:"id,omitempty"`
	App       string   `json:"app,omitempty"`
	Package   string   `json:"package,omitempty"`
	Config    string   `json:"config,omitempty"`
	Chat      string   `json:"chat,omitempty"`
	User      string   `json:"user,omitempty"`
	Project   string   `json:"project,omitempty"`
	Op        string   `json:"op,omitempty"`
	Text      string   `json:"text,omitempty"`
	Session   string   `json:"session,omitempty"`
	Task      string   `json:"task,omitempty"`
	Request   string   `json:"request,omitempty"`
	Reply     string   `json:"reply,omitempty"`
	Name      string   `json:"name,omitempty"`
	State     string   `json:"state,omitempty"`
	Error     string   `json:"error,omitempty"`
	Version   int      `json:"version,omitempty"`
	Group     bool     `json:"group,omitempty"`
	Allowed   []string `json:"allowed,omitempty"`
	Projects  []string `json:"projects,omitempty"`
	Options   []string `json:"options,omitempty"`
	Items     []item   `json:"items,omitempty"`
}

/* incoming describes an authenticated event after extracting platform identifiers. */
type incoming struct {
	routed  chan<- struct{}
	ID      string `json:"id,omitempty"`
	Chat    string `json:"chat,omitempty"`
	User    string `json:"user,omitempty"`
	Text    string `json:"text,omitempty"`
	Reply   string `json:"reply,omitempty"`
	Root    string `json:"root,omitempty"`
	Thread  string `json:"thread,omitempty"`
	Card    string `json:"card,omitempty"`
	Action  string `json:"action,omitempty"`
	Token   string `json:"token,omitempty"`
	Group   bool   `json:"group,omitempty"`
	Mention bool   `json:"mention,omitempty"`
}

/* delivery is a single platform message or a patch to an existing card. */
type delivery struct {
	message
	Actions       []string       `json:"actions,omitempty"`
	Card          map[string]any `json:"card,omitempty"`
	buttons       []button
	uuid          string
	thread        bool
	selectorEvent string
}

type platform interface {
	send(context.Context, delivery) (string, error)
	listen(context.Context, func(context.Context, incoming) (string, error)) error
	close()
}

/*
intakeWindow bounds pending delivery acknowledgements per connection. Reserve
separate capacity for decisions and cancellation while Git checkouts are slow.
*/
type intakeWindow struct {
	ordinary, actions chan struct{}
	wg                sync.WaitGroup
}

func newIntakeWindow() *intakeWindow {
	return &intakeWindow{ordinary: make(chan struct{}, 64), actions: make(chan struct{}, 16)}
}

/*
dispatch preserves input order until routing finishes locally or the host
write completes. Waiting for a local IM reply or durable host acknowledgement
does not block the next input. Each event retains its own response.
*/
func (w *intakeWindow) dispatch(ctx context.Context, i incoming, receive func(context.Context, incoming) (string, error), reply func(string, error)) {
	if ctx.Err() != nil {
		return
	}
	slots := w.ordinary
	if i.Card != "" {
		switch i.Action {
		case "allow", "deny", "answer", "cancel":
			slots = w.actions
		}
	}
	select {
	case slots <- struct{}{}:
	default:
		reply("", errors.New("too many pending acknowledgements"))
		return
	}
	routed, finished := make(chan struct{}), make(chan struct{})
	i.routed = routed
	w.wg.Go(func() {
		defer func() { <-slots }()
		if ctx.Err() != nil {
			return
		}
		msg, err := receive(ctx, i)
		close(finished)
		if ctx.Err() == nil {
			reply(msg, err)
		}
	})
	select {
	case <-routed:
	case <-finished:
	case <-ctx.Done():
	}
}

func randomID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

/* host keeps intake acknowledgements independent of slower outbound IM calls. */
type host struct {
	out     io.Writer
	output  sync.Mutex
	waiting sync.Map
}

func (h *host) write(m message) error {
	data, err := json.Marshal(m)
	if err != nil || len(data) > maxFrame {
		return errors.New("invalid protocol frame")
	}
	h.output.Lock()
	defer h.output.Unlock()
	_, err = h.out.Write(append(data, '\n'))
	return err
}

func (h *host) submit(ctx context.Context, m message) error {
	started := time.Now()
	m.ExpiresAt = 0
	switch m.Op {
	case "allow", "deny", "answer":
		m.ExpiresAt = started.Add(1600 * time.Millisecond).UnixMilli()
	}
	ack := make(chan struct{}, 1)
	if _, loaded := h.waiting.LoadOrStore(m.ID, ack); loaded {
		return errors.New("duplicate pending input")
	}
	defer h.waiting.CompareAndDelete(m.ID, ack)
	if err := h.write(m); err != nil {
		return err
	}
	if m.routed != nil {
		close(m.routed)
	}
	if m.Kind == "resolve" {
		// Recovery can wait for the host to open its store. No incoming
		// platform callback or human response is waiting for this lookup.
		select {
		case <-ack:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	timer := time.NewTimer(time.Until(started.Add(1800 * time.Millisecond)))
	defer timer.Stop()
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("host acknowledgement timeout")
	}
}

/*
	hostInput reads complete JSON lines from the parent process. A saved

result can exceed the network event limit before presentation splits it.
*/
func hostInput(r io.Reader) *bufio.Reader { return bufio.NewReader(r) }

type suppliedVersion int

func (v *suppliedVersion) UnmarshalJSON(raw []byte) error {
	if string(raw) != "1" || *v != 0 {
		return errors.New("invalid service version")
	}
	*v = 1
	return nil
}

func readMessage(s *bufio.Reader) (message, error) {
	line, err := s.ReadBytes('\n')
	if err != nil && (err != io.EOF || len(line) == 0) {
		return message{}, err
	}
	var frame struct {
		message
		Version suppliedVersion `json:"version"`
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if d.Decode(&frame) != nil || d.Decode(new(any)) != io.EOF {
		return message{}, errors.New("invalid service frame")
	}
	frame.message.Version = int(frame.Version)
	return frame.message, nil
}

func (h *host) receive(ctx context.Context, s *bufio.Reader, b *bridge, out chan<- message) error {
	for {
		m, err := readMessage(s)
		if err != nil {
			return err
		}
		if m.ID == "" {
			return errors.New("missing service event id")
		}
		switch m.Kind {
		case "ack":
			// Retire this waiter before clearing the source. A redelivery
			// which records a fresh source must be able to submit it.
			ch, waiting := h.waiting.LoadAndDelete(m.ID)
			if m.State == "resolved" {
				m.Reply = m.ID
				if _, err := b.bindSource(m); err != nil {
					return err
				}
			}
			if waiting {
				select {
				case ch.(chan struct{}) <- struct{}{}:
				default:
				}
			}
		case "notice", "progress", "approval", "question", "projects", "sessions", "result":
			if m.Chat == "" {
				return errors.New("missing destination")
			}
			// Intake continues while earlier platform requests are in flight.
			// Publish a resolved topic before buffering the presentation.
			if m.Session != "" {
				if _, err := b.bindSource(m); err != nil {
					return err
				}
			}
			select {
			case out <- m:
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
			return errors.New("invalid service event")
		}
	}
}

// reconnect completes pending references without resubmitting the original
// input. The host reader and notification loop remain available throughout.
func (b *bridge) reconnect(ctx context.Context, p platform) error {
	b.mu.Lock()
	pending := make([]message, 0, len(b.Topics))
	for id, source := range b.Topics {
		pending = append(pending, message{Kind: "resolve", ID: id, Chat: source.Chat})
	}
	b.mu.Unlock()
	for _, query := range pending {
		if err := b.submit(ctx, query); err != nil {
			return err
		}
	}
	return p.listen(ctx, b.accept)
}

func (h *host) run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s := hostInput(os.Stdin)
	m, err := readMessage(s)
	if err != nil {
		return errors.New("invalid service initialization")
	}
	app := strings.TrimSpace(os.Getenv("FEISHU_APP_ID"))
	secret := strings.TrimSpace(os.Getenv("FEISHU_APP_SECRET"))
	if app == "" {
		return errors.New("请设置 FEISHU_APP_ID 后重试")
	}
	if secret == "" {
		return errors.New("请设置 FEISHU_APP_SECRET 后重试")
	}
	b, err := openBridge(m, app)
	if err != nil {
		return err
	}
	p, err := connect(ctx, b.cfg, app, secret)
	if err != nil {
		return err
	}
	defer p.close()
	b.send = p.send
	b.submit = h.submit
	if err = h.write(message{Kind: "ready", Version: 1, App: app}); err != nil {
		return errors.New("host unavailable")
	}
	out := make(chan message, 128)
	done := make(chan error, 2)
	go func() { done <- h.receive(ctx, s, b, out) }()
	go func() { done <- b.reconnect(ctx, p) }()
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-done:
			if errors.Is(e, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return errors.New("service transport terminated")
		case event := <-out:
			receipt := message{Kind: "receipt", ID: event.ID}
			if b.deliver(ctx, event) != nil {
				receipt.Error = "飞书消息发送失败，请检查消息权限、内容和网络"
			}
			if h.write(receipt) != nil {
				return errors.New("host unavailable")
			}
		}
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h := host{out: os.Stdout}
	if err := h.run(ctx); err != nil {
		h.write(message{Kind: "error", Error: err.Error()})
		os.Exit(1)
	}
}
