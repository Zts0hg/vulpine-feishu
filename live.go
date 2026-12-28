//go:build !fixture

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	core "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	im "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"golang.org/x/net/websocket"
)

const allowFixture = false
const baseURL = "https://open.feishu.cn"

/* transport uses SDK REST services and event structures. The connection must
 * be cancellable, unlike the uninterruptible Start loop in SDK v3.6.1. */
type transport struct {
	app, secret, bot, base string
	http                   *http.Client
	im                     *im.V1
	socketMu               sync.Mutex
	patches                map[string]time.Time
	socket                 *websocket.Conn
	service                uint64
	ping                   time.Duration
}

func connect(ctx context.Context, cfg config, app, secret string) (platform, error) {
	return openTransport(ctx, baseURL, app, secret)
}

/* openTransport fetches the bot's open ID in the same app scope as sender mentions. */
func openTransport(ctx context.Context, base, app, secret string) (*transport, error) {
	p := &transport{app: app, secret: secret, base: base, http: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	cfg := &core.Config{BaseUrl: base, AppId: app, AppSecret: secret, AppType: core.AppTypeSelfBuilt, EnableTokenCache: true, HttpClient: p.http, Logger: core.NewDefaultLogger(core.LogLevelError + 1)}
	core.NewCache(cfg)
	core.NewSerialization(cfg)
	p.im = im.New(cfg)
	resp, err := core.Request(ctx, &core.ApiReq{HttpMethod: http.MethodGet, ApiPath: "/open-apis/bot/v3/info", SupportedAccessTokenTypes: []core.AccessTokenType{core.AccessTokenTypeTenant}}, cfg)
	type bot struct {
		OpenID string `json:"open_id"`
	}
	var info struct {
		Code int
		Bot  bot
		Data bot
	}
	if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(resp.RawBody, &info) != nil || info.Code != 0 {
		return nil, errors.New("无法获取飞书机器人信息，请检查应用凭据和机器人权限")
	}
	p.bot = info.Bot.OpenID
	if p.bot == "" {
		p.bot = info.Data.OpenID
	}
	if !validID(p.bot) {
		return nil, errors.New("飞书未返回机器人 open_id")
	}
	if err = p.dial(ctx); err != nil {
		return nil, errors.New("无法建立飞书长连接，请检查网络和应用配置")
	}
	return p, nil
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

/* stripMention matches a specific numeric mention marker without consuming a longer one. */
func stripMention(s, key string) (string, bool) {
	if key == "" {
		return s, false
	}
	for start := 0; start < len(s); {
		i := strings.Index(s[start:], key)
		if i < 0 {
			break
		}
		i += start
		end := i + len(key)
		if end == len(s) || s[end] < '0' || s[end] > '9' {
			return strings.TrimSpace(s[:i] + s[end:]), true
		}
		start = end
	}
	return s, false
}

func (p *transport) parse(data []byte) (incoming, bool) {
	var env struct {
		Header struct {
			App  string `json:"app_id"`
			ID   string `json:"event_id"`
			Type string `json:"event_type"`
		}
		Event json.RawMessage
	}
	var i incoming
	if json.Unmarshal(data, &env) != nil || env.Header.App != p.app {
		return i, false
	}
	switch env.Header.Type {
	case "im.message.receive_v1":
		var e im.P2MessageReceiveV1Data
		if json.Unmarshal(env.Event, &e) != nil || e.Message == nil || e.Sender == nil || e.Sender.SenderId == nil || value(e.Sender.SenderType) != "user" {
			return i, false
		}
		msg := e.Message
		var body struct {
			Text string `json:"text"`
		}
		if value(msg.MessageType) != "text" || json.Unmarshal([]byte(value(msg.Content)), &body) != nil {
			return i, false
		}
		i = incoming{ID: value(msg.MessageId), User: value(e.Sender.SenderId.OpenId), Chat: value(msg.ChatId), Text: strings.TrimSpace(body.Text), Reply: value(msg.ParentId), Root: value(msg.RootId), Thread: value(msg.ThreadId)}
		switch value(msg.ChatType) {
		case "p2p":
		case "group", "topic_group":
			i.Group = true
			for _, mention := range msg.Mentions {
				if mention == nil || mention.Id == nil || value(mention.Id.OpenId) != p.bot {
					continue
				}
				if s, ok := stripMention(i.Text, value(mention.Key)); ok {
					i.Text = s
					i.Mention = true
				}
			}
			if !i.Mention {
				return i, false
			}
		default:
			return i, false
		}
		return i, i.Text != "" && i.User != p.bot
	case "card.action.trigger":
		var e callback.CardActionTriggerRequest
		if json.Unmarshal(env.Event, &e) != nil || e.Action == nil || e.Context == nil || e.Operator == nil {
			return i, false
		}
		i = incoming{ID: env.Header.ID, User: e.Operator.OpenID, Chat: e.Context.OpenChatID, Card: e.Context.OpenMessageID}
		i.Token, _ = e.Action.Value["token"].(string)
		i.Action, _ = e.Action.Value["action"].(string)
		i.Text, _ = e.Action.FormValue["response_text"].(string)
		if i.Text == "" {
			i.Text = e.Action.InputValue
		}
		return i, validID(i.Token) && validID(i.Card) && i.Action != ""
	}
	return i, false
}

/* throttle applies the per-card PATCH limit documented by the SDK.
 * Only the protocol's ordered delivery loop sends patches. */
func (p *transport) throttle(ctx context.Context, id string, now time.Time) error {
	const interval = 220 * time.Millisecond
	if p.patches == nil {
		p.patches = map[string]time.Time{}
	}
	for key, expiry := range p.patches {
		if !now.Before(expiry) {
			delete(p.patches, key)
		}
	}
	if next, ok := p.patches[id]; ok {
		timer := time.NewTimer(next.Sub(now))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			now = time.Now()
		}
	}
	p.patches[id] = now.Add(interval)
	return nil
}

func (p *transport) send(ctx context.Context, d delivery) (string, error) {
	kind := "text"
	var content any = map[string]string{"text": d.Text}
	if d.Card != nil {
		kind = "interactive"
		content = d.Card
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	failed := errors.New("Feishu message delivery failed")
	client := p.im.Message
	if d.ID != "" {
		if err := p.throttle(ctx, d.ID, time.Now()); err != nil {
			return "", err
		}
		body := im.NewPatchMessageReqBodyBuilder().Content(string(raw)).Build()
		resp, e := client.Patch(ctx, im.NewPatchMessageReqBuilder().MessageId(d.ID).Body(body).Build())
		if e != nil || !resp.Success() {
			return "", failed
		}
		return d.ID, nil
	}
	if d.Reply != "" {
		body := im.NewReplyMessageReqBodyBuilder().MsgType(kind).Content(string(raw)).ReplyInThread(d.thread).Uuid(d.uuid).Build()
		resp, e := client.Reply(ctx, im.NewReplyMessageReqBuilder().MessageId(d.Reply).Body(body).Build())
		if e != nil || !resp.Success() || resp.Data == nil || value(resp.Data.MessageId) == "" {
			return "", failed
		}
		return *resp.Data.MessageId, nil
	}
	body := im.NewCreateMessageReqBodyBuilder().ReceiveId(d.Chat).MsgType(kind).Content(string(raw)).Uuid(d.uuid).Build()
	resp, e := client.Create(ctx, im.NewCreateMessageReqBuilder().ReceiveIdType("chat_id").Body(body).Build())
	if e != nil || !resp.Success() || resp.Data == nil || value(resp.Data.MessageId) == "" {
		return "", failed
	}
	return *resp.Data.MessageId, nil
}
