//go:build !fixture

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"golang.org/x/net/websocket"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

/* dial obtains a fresh endpoint per attempt and never prints the authenticated URL. */
func (p *transport) dial(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"AppID": p.app, "AppSecret": p.secret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+"/callback/ws/endpoint", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("locale", "zh")
	resp, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var endpoint struct {
		Code int
		Data struct {
			URL          string
			ClientConfig struct{ PingInterval int }
		}
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&endpoint) != nil || endpoint.Code != 0 {
		return errFrame
	}
	u, err := url.Parse(endpoint.Data.URL)
	if err != nil || u.Host == "" || u.Scheme != "wss" && !(p.base != baseURL && u.Scheme == "ws" && u.Hostname() == "127.0.0.1") {
		return errFrame
	}
	service, err := strconv.ParseUint(u.Query().Get("service_id"), 10, 32)
	if err != nil {
		return errFrame
	}
	config, err := websocket.NewConfig(u.String(), p.base)
	if err != nil {
		return err
	}
	ws, err := config.DialContext(ctx)
	if err != nil {
		return err
	}
	ws.MaxPayloadBytes = maxFrame
	ping := endpoint.Data.ClientConfig.PingInterval
	if ping < 1 || ping > 600 {
		ping = 120
	}
	p.socketMu.Lock()
	p.service = service
	p.ping = time.Duration(ping) * time.Second
	p.socket = ws
	p.socketMu.Unlock()
	return nil
}

func (p *transport) close() {
	p.socketMu.Lock()
	ws := p.socket
	p.socket = nil
	p.socketMu.Unlock()
	if ws != nil {
		ws.SetDeadline(time.Now())
		ws.Close()
	}
}

func (p *transport) listen(ctx context.Context, receive func(context.Context, incoming) (string, error)) error {
	defer p.close()
	for ctx.Err() == nil {
		p.socketMu.Lock()
		ws, ping, service := p.socket, p.ping, p.service
		p.socketMu.Unlock()
		if ws == nil {
			return errors.New("connection closed")
		}
		p.read(ctx, ws, ping, service, receive)
		p.close()
		for backoff := time.Second; ctx.Err() == nil; backoff = min(30*time.Second, backoff*2) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if p.dial(ctx) == nil {
				break
			}
		}
	}
	return ctx.Err()
}

/* read preserves receive order. The reply acknowledges intake, independent of model completion. */
func (p *transport) read(ctx context.Context, ws *websocket.Conn, ping time.Duration, service uint64, receive func(context.Context, incoming) (string, error)) {
	ctx, cancel := context.WithCancel(ctx)
	window := newIntakeWindow()
	stop := context.AfterFunc(ctx, func() { ws.SetDeadline(time.Now()) })
	defer stop()
	defer func() { cancel(); window.wg.Wait() }()
	var writes sync.Mutex
	send := func(data []byte) {
		writes.Lock()
		defer writes.Unlock()
		ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if ctx.Err() == nil && websocket.Message.Send(ws, data) != nil {
			cancel()
		}
	}
	window.wg.Go(func() {
		beat := time.NewTicker(ping)
		defer beat.Stop()
		heartbeat := frame{service: service, headers: map[string]string{"type": "ping"}}.encode()
		for {
			send(heartbeat)
			select {
			case <-ctx.Done():
				return
			case <-beat.C:
			}
		}
	})
	cache := map[string]*fragments{}
	for ctx.Err() == nil {
		var data []byte
		ws.SetReadDeadline(time.Now().Add(2*ping + 10*time.Second))
		if ctx.Err() != nil || websocket.Message.Receive(ws, &data) != nil {
			return
		}
		f, err := decodeFrame(data)
		if err != nil {
			return
		}
		if f.method != 1 || f.headers["type"] != "event" {
			continue
		}
		body, err := assemble(cache, f)
		if err != nil {
			return
		}
		if len(body) == 0 {
			continue
		}
		started := time.Now()
		i, ok := p.parse(body)
		f.payload = nil
		card := ok && i.Card != ""
		reply := func(msg string, e error) {
			response := struct {
				Code int    `json:"code"`
				Data []byte `json:"data,omitempty"`
			}{Code: 200}
			if e != nil {
				response.Code = 500
			}
			if card {
				var result callback.CardActionTriggerResponse
				if msg != "" {
					result.Toast = &callback.Toast{Type: "warning", Content: msg}
				}
				response.Data, _ = json.Marshal(result)
			}
			f.payload, _ = json.Marshal(response)
			f.headers["biz_rt"] = strconv.FormatInt(time.Since(started).Milliseconds(), 10)
			send(f.encode())
		}
		if !ok {
			reply("", nil)
			continue
		}
		window.dispatch(ctx, i, receive, reply)
	}
}
