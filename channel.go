package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type config struct {
	Groups  map[string]string   `json:"groups"`
	Users   map[string][]string `json:"users"`
	Fixture string              `json:"fixture"`
}

type reference struct {
	Chat, Session, Project string
	Thread                 bool
}

type topicSource struct {
	Chat, Thread string
	Order        uint64
}

type records struct {
	Topics       map[string]topicSource `json:",omitempty"`
	Version      int
	App          string
	Links        map[string]reference
	Progress     map[string]string
	Decisions    map[string]string
	Delivered    map[string]time.Time
	PendingParts map[string]bool `json:",omitempty"`
}

type bridge struct {
	init   message
	cfg    config
	send   func(context.Context, delivery) (string, error)
	submit func(context.Context, message) error
	mu     sync.Mutex
	records
	statePath string
	cards     map[string]delivery
	finished  map[string]time.Time
}

/* uniqueObject rejects duplicate keys before decoding can merge authorization maps. */
func uniqueObject(d *json.Decoder, depth int) bool {
	if depth > 6 {
		return false
	}
	tok, err := d.Token()
	if err != nil {
		return false
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			name, err := d.Token()
			s, ok := name.(string)
			if err != nil || !ok || seen[s] || depth == 0 && s != "groups" && s != "users" && s != "fixture" {
				return false
			}
			seen[s] = true
			if !uniqueObject(d, depth+1) {
				return false
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		for d.More() {
			if !uniqueObject(d, depth+1) {
				return false
			}
		}
		_, err = d.Token()
	}
	return err == nil
}

func validID(id string) bool {
	return id != "" && len(id) <= 256 && !strings.ContainsAny(id, " \t\r\n\x00/\\")
}

func openBridge(init message, app string) (*bridge, error) {
	if init.Kind != "init" || init.Version != 1 || init.Package != "feishu" || len(init.Projects) == 0 || !filepath.IsAbs(init.Config) || !validID(app) {
		return nil, errors.New("invalid Feishu initialization")
	}
	b := &bridge{init: init, statePath: filepath.Join(filepath.Dir(init.Config), "channel-state.json"), records: records{Version: 1, App: app, Links: map[string]reference{}, Progress: map[string]string{}, Decisions: map[string]string{}, Delivered: map[string]time.Time{}}, cards: map[string]delivery{}, finished: map[string]time.Time{}}
	file, err := os.Open(init.Config)
	if err != nil {
		return nil, errors.New("cannot read channel.json")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 1<<20+1))
	if err != nil || len(data) > 1<<20 || !uniqueObject(json.NewDecoder(bytes.NewReader(data)), 0) || json.Unmarshal(data, &b.cfg) != nil || !strings.HasPrefix(strings.TrimSpace(string(data)), "{") || !allowFixture && b.cfg.Fixture != "" {
		return nil, errors.New("invalid channel.json")
	}
	for group, project := range b.cfg.Groups {
		if !validID(group) || !slices.Contains(init.Projects, project) {
			return nil, errors.New("invalid channel.json groups binding")
		}
	}
	for project, users := range b.cfg.Users {
		if !slices.Contains(init.Projects, project) {
			return nil, errors.New("unknown channel.json users project")
		}
		for _, user := range users {
			if !validID(user) {
				return nil, errors.New("invalid channel.json users entry")
			}
		}
	}
	info, err := os.Lstat(b.statePath)
	if err == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.New("invalid channel-state.json file")
		}
		data, err := os.ReadFile(b.statePath)
		var state records
		if err != nil || json.Unmarshal(data, &state) != nil || state.Version != 1 || state.App != app || state.Links == nil || state.Progress == nil {
			return nil, errors.New("invalid channel-state.json or app mismatch")
		}
		if state.Decisions == nil {
			state.Decisions = map[string]string{}
		}
		if state.Delivered == nil {
			state.Delivered = map[string]time.Time{}
		}
		b.records = state
	} else if !os.IsNotExist(err) {
		return nil, errors.New("cannot inspect channel-state.json")
	}
	if err := b.checkInitialization(info != nil); err != nil {
		return nil, err
	}
	if b.Topics == nil {
		b.Topics = make(map[string]topicSource)
	}
	if b.PendingParts == nil {
		b.PendingParts = make(map[string]bool)
	}
	return b, nil
}

// Mark the first successful publication before submitting any input. Opening
// a validated legacy file also establishes the marker. A topic without a
// surviving mapping could otherwise follow the sender's current selection.
func (b *bridge) checkInitialization(hasState bool) error {
	path := b.statePath + ".initialized"
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("invalid channel-state.json.initialized file")
		}
		if !hasState {
			return errors.New("missing channel-state.json, restore the channel backup before starting")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return errors.New("cannot inspect channel-state.json.initialized")
	}
	if !hasState {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

/* save replaces metadata only. No prompts, credential values or active grants are serialized. */
func (b *bridge) save() error {
	dir := filepath.Dir(b.statePath)
	f, err := os.CreateTemp(dir, ".channel-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(b.records)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), b.statePath); err != nil {
		return err
	}
	return b.checkInitialization(true)
}

func (b *bridge) eligible(user string) []string {
	var ids []string
	for _, id := range b.init.Projects {
		if slices.Contains(b.cfg.Users[id], user) {
			ids = append(ids, id)
		}
	}
	return ids
}

// syncAccess lets the host invalidate an old private preference without
// submitting the rejected text, reply reference, or card action as a task.
func (b *bridge) syncAccess(ctx context.Context, i incoming) error {
	return b.submit(ctx, message{
		routed: i.routed, Kind: "access", ID: "access-" + i.ID,
		Chat: i.Chat, User: i.User, Allowed: b.eligible(i.User),
	})
}

func (b *bridge) notice(ctx context.Context, i incoming, text string) (string, error) {
	if !i.Group && strings.TrimSpace(i.Text) != "/whoami" {
		if err := b.syncAccess(ctx, i); err != nil {
			return "", err
		}
	} else if i.routed != nil {
		// No host write will follow. Release the next input before the IM reply.
		close(i.routed)
	}
	_, err := b.send(ctx, delivery{message: message{Kind: "notice", Chat: i.Chat, Reply: i.ID, Text: text}, uuid: i.ID, thread: i.Thread != ""})
	return "", err
}

/* accept validates the sender and group before asking the host to admit an operation. */
func (b *bridge) accept(ctx context.Context, i incoming) (string, error) {
	if !validID(i.Chat) || !validID(i.ID) || !validID(i.User) {
		return "", nil
	}
	m := message{routed: i.routed, Kind: "input", ID: i.ID, Chat: i.Chat, User: i.User, Group: i.Group, Allowed: b.eligible(i.User)}
	if i.Card != "" {
		return b.act(ctx, i, m)
	}
	if i.Group && !i.Mention {
		return "", nil
	}
	text := strings.TrimSpace(i.Text)
	if text == "" {
		return "", nil
	}
	if text == "/whoami" {
		if i.Group {
			return b.notice(ctx, i, "当前群 ID 为 "+i.Chat)
		}
		return b.notice(ctx, i, "你的用户 ID 为 "+i.User)
	}
	if i.Group {
		m.Project = b.cfg.Groups[i.Chat]
		if m.Project == "" {
			return b.notice(ctx, i, "当前群未绑定项目")
		}
		if !slices.Contains(m.Allowed, m.Project) {
			return b.notice(ctx, i, "你无权使用该项目")
		}
	}
	if len(m.Allowed) == 0 {
		return b.notice(ctx, i, "你无权使用该项目")
	}
	verb := strings.Fields(text)[0]
	arg := strings.TrimSpace(strings.TrimPrefix(text, verb))
	m.Text = arg
	switch verb {
	case "/project":
		if m.Group {
			return b.notice(ctx, i, "本群已绑定"+m.Project+"，请到对应群或私聊切换")
		}
		m.Op = "projects"
		if arg != "" {
			m.Op = "project"
			if !slices.Contains(m.Allowed, arg) {
				return b.notice(ctx, i, "无权使用该项目，请用 /project 选择")
			}
		}
	case "/new":
		if arg == "" {
			return b.notice(ctx, i, "请输入 /new 会话名")
		}
		m.Op = "new"
	case "/session":
		m.Op = "sessions"
		if arg != "" {
			m.Op = "select"
		}
	default:
		m.Text = text
		m.Op = "task"
		b.mu.Lock()
		ref, ok := b.lookup(i)
		b.mu.Unlock()
		if !ok || ref.Session != "" && (!slices.Contains(m.Allowed, ref.Project) || i.Group && ref.Project != m.Project) {
			return b.notice(ctx, i, "无法定位可用会话，请稍后重发，或直接回复目标会话的消息。")
		}
		m.Session = ref.Session
	}
	m.State = "track"
	if err := b.rememberSource(i); err != nil {
		return "", err
	}
	return "", b.submit(ctx, m)
}

// Keep only the identifiers needed to match a later host event. A restart can
// turn the first progress event into an interrupted result.
func (b *bridge) rememberSource(i incoming) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Links[i.ID].Session != "" {
		return nil
	}
	if _, pending := b.Topics[i.ID]; pending {
		return nil
	}
	// Intake is serialized until the host write. Only simultaneously
	// outstanding inputs need a relative order, including across a restart.
	var order uint64
	for _, source := range b.Topics {
		order = max(order, source.Order)
	}
	b.Topics[i.ID] = topicSource{Chat: i.Chat, Thread: i.Thread, Order: order + 1}
	if err := b.save(); err != nil {
		// Intake stays live. Neither a redelivery nor a later command may
		// depend on a record that never reached disk or the host.
		delete(b.Topics, i.ID)
		return err
	}
	return nil
}

func (b *bridge) lookup(i incoming) (reference, bool) {
	for _, id := range []string{i.Reply, i.Root, "thread:" + i.Thread} {
		if id == "" || id == "thread:" {
			continue
		}
		if ref, ok := b.Links[id]; ok && ref.Session != "" {
			return ref, ref.Chat == i.Chat
		}
		// An unresolved direct reference outranks a known root or topic.
		if _, pending := b.Topics[id]; pending {
			return reference{}, false
		}
	}
	// A durable source can arrive before the host has chosen its session.
	// Only the original delivery may retry that unresolved first turn.
	if i.Thread != "" {
		for id, pending := range b.Topics {
			if id != i.ID && pending.Chat == i.Chat && pending.Thread == i.Thread {
				return reference{}, false
			}
		}
	}
	return reference{}, i.Reply == "" && i.Root == ""
}

func (b *bridge) consume(i incoming, m message) (message, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.cards[i.Card]
	if !ok || d.Chat != i.Chat {
		return message{}, "卡片已失效"
	}
	if d.User != i.User {
		return message{}, "仅任务发起人可操作"
	}
	m.Group = d.Group
	m.Project = d.Project
	if m.Group {
		m.Project = b.cfg.Groups[m.Chat]
	}
	if len(m.Allowed) == 0 || d.Project != "" && !slices.Contains(m.Allowed, d.Project) || m.Group && (m.Project == "" || m.Project != d.Project) {
		return message{}, "你无权使用该项目"
	}
	for _, btn := range d.buttons {
		if btn.Token != i.Token || btn.Op != i.Action {
			continue
		}
		m.ID = "action-" + i.ID
		m.Op = btn.Op
		m.Text = btn.Text
		m.Session = btn.Session
		m.Task = d.Task
		m.Request = d.Request
		if btn.Free {
			m.Text = strings.TrimSpace(i.Text)
		}
		if m.Op == "answer" && m.Text == "" {
			return message{}, "请填写回答"
		}
		if m.Op == "project" && !slices.Contains(m.Allowed, m.Text) {
			return message{}, "你无权使用该项目"
		}
		delete(b.cards, i.Card)
		return m, ""
	}
	return message{}, "卡片已失效"
}

func (b *bridge) act(ctx context.Context, i incoming, m message) (string, error) {
	m, msg := b.consume(i, m)
	if msg != "" {
		if !i.Group && b.cfg.Groups[i.Chat] == "" {
			return msg, b.syncAccess(ctx, i)
		}
		return msg, nil
	}
	return "", b.submit(ctx, m)
}
