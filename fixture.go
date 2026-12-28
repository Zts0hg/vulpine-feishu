//go:build fixture

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"time"
)

/* fixtureTransport accepts only loopback TCP in explicitly tagged offline builds. */
type fixtureTransport struct {
	conn    net.Conn
	mu      sync.Mutex
	buttons map[string][]button
}

func connect(ctx context.Context, cfg config, _, _ string) (platform, error) {
	addr, _, err := net.SplitHostPort(cfg.Fixture)
	if err != nil || addr != "127.0.0.1" {
		return nil, errors.New("fixture requires a loopback address")
	}
	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", cfg.Fixture)
	if err != nil {
		return nil, errors.New("fixture connection failed")
	}
	return &fixtureTransport{conn: conn, buttons: map[string][]button{}}, nil
}

func (p *fixtureTransport) send(_ context.Context, d delivery) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d.ID == "" {
		d.ID = randomID()
	}
	if len(d.buttons) > 0 {
		p.buttons[d.ID] = d.buttons
	} else {
		delete(p.buttons, d.ID)
	}
	p.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	return d.ID, json.NewEncoder(p.conn).Encode(d)
}

func (p *fixtureTransport) listen(ctx context.Context, receive func(context.Context, incoming) (string, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	window := newIntakeWindow()
	stop := context.AfterFunc(ctx, func() { p.conn.SetDeadline(time.Now()) })
	defer stop()
	defer func() { cancel(); window.wg.Wait() }()
	s := bufio.NewScanner(p.conn)
	s.Buffer(nil, maxFrame)
	for ctx.Err() == nil && s.Scan() {
		var in incoming
		if json.Unmarshal(s.Bytes(), &in) != nil {
			return errors.New("bad fixture input")
		}
		if in.Card != "" && in.Token == "" {
			p.mu.Lock()
			for _, btn := range p.buttons[in.Card] {
				if btn.Op == in.Action && (in.Text == "" || btn.Free || btn.Text == in.Text) {
					in.Token = btn.Token
					break
				}
			}
			p.mu.Unlock()
		}
		window.dispatch(ctx, in, receive, func(msg string, err error) {
			m := message{Kind: "notice", Chat: in.Chat, Text: msg}
			if err != nil {
				m = message{Kind: "nack", Reply: in.ID, Text: "host did not acknowledge input in time"}
			} else if msg == "" {
				return
			}
			if _, e := p.send(ctx, delivery{message: m}); e != nil {
				cancel()
			}
		})
	}
	return s.Err()
}

func (p *fixtureTransport) close() { p.conn.Close() }

const allowFixture = true
