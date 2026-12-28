package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

type button struct {
	Op, Label, Text, Session, Token string
	Free                            bool
}

func (d *delivery) add(op, label, text, session string, free bool) {
	d.buttons = append(d.buttons, button{op, label, text, session, randomID(), free})
	d.Actions = append(d.Actions, op)
}

func label(m message) string {
	fields := []string{}
	if m.Project != "" {
		fields = append(fields, m.Project)
	}
	if m.Session != "" {
		fields = append(fields, m.Name+" #"+m.Session)
	}
	if m.User != "" {
		fields = append(fields, m.User)
	}
	return strings.Join(fields, " · ")
}

var statuses = map[string]string{"queued": "排队中", "running": "执行中", "waiting": "等待回复", "completed": "已完成", "failed": "失败", "cancelled": "已取消", "interrupted": "已中断", "timeout": "已超时"}

func terminal(state string) bool {
	switch state {
	case "completed", "failed", "cancelled", "interrupted", "timeout":
		return true
	}
	return false
}

func (d *delivery) render() {
	type object = map[string]any
	plain := func(s string) object { return object{"tag": "plain_text", "content": s} }
	elements := []object{{"tag": "div", "text": plain(d.Text)}}
	actions := []object{}
	for _, b := range d.buttons {
		value := object{"token": b.Token, "action": b.Op}
		btn := object{"tag": "button", "text": plain(b.Label), "value": value}
		if b.Free {
			btn["name"] = "submit"
			btn["action_type"] = "form_submit"
			placeholder := "请输入回答"
			if b.Op == "deny" {
				placeholder = "可选拒绝理由"
			}
			elements = append(elements, object{"tag": "form", "name": "response", "elements": []object{{"tag": "input", "name": "response_text", "placeholder": plain(placeholder)}, {"tag": "action", "actions": []object{btn}}}})
		} else {
			actions = append(actions, btn)
			if len(actions) == 4 {
				elements = append(elements, object{"tag": "action", "actions": actions})
				actions = nil
			}
		}
	}
	if len(actions) > 0 {
		elements = append(elements, object{"tag": "action", "actions": actions})
	}
	d.Card = object{"config": object{"update_multi": true, "wide_screen_mode": true}, "elements": elements}
}

/* parts splits on Unicode boundaries using the encoded nested JSON string size. */
func parts(text string) []string {
	var out []string
	size, start := 0, 0
	for at, r := range text {
		n := len(string(r))
		switch r {
		case '"', '\\':
			n = 4
		case '<', '>', '&', '\u2028', '\u2029':
			n = 7
		default:
			if r < 32 {
				n = 7
			}
		}
		if size+n > 16000 {
			out = append(out, text[start:at])
			start = at
			size = 0
		}
		size += n
	}
	return append(out, text[start:])
}

func (b *bridge) present(m message) []delivery {
	d := delivery{message: m}
	d.ID = ""
	if _, ok := b.cfg.Groups[m.Chat]; ok {
		d.Group = true
	}
	title := label(m)
	if title != "" {
		title += "｜"
	}
	switch m.Kind {
	case "result", "notice":
		lines := parts(m.Text)
		out := make([]delivery, len(lines))
		for j, s := range lines {
			out[j] = d
			out[j].Text = title + s
			if len(lines) > 1 {
				out[j].Text = fmt.Sprintf("%s%d/%d\n%s", title, j+1, len(lines), s)
			}
		}
		return out
	case "progress":
		d.Text = title + statuses[m.State]
		if m.Text != "" && m.Text != m.State && m.Text != statuses[m.State] {
			d.Text += "\n" + m.Text
		}
		if !terminal(m.State) {
			d.add("cancel", "取消任务", "", m.Session, false)
		}
	case "approval":
		d.Text = title + "工具审批\n" + m.Text
		d.add("allow", "仅允许本次", "", m.Session, false)
		d.add("deny", "拒绝", "", m.Session, true)
	case "question":
		d.Text = title + "需要确认\n" + m.Text
		for _, opt := range m.Options {
			d.add("answer", opt, opt, m.Session, false)
		}
		d.add("answer", "提交回答", "", m.Session, true)
	case "projects":
		d.Text = m.Text
		if d.Text == "" {
			d.Text = "请选择项目，选择后请重新发送任务。"
		}
		allowed := b.eligible(m.User)
		for _, id := range m.Options {
			if slices.Contains(allowed, id) {
				d.add("project", id, id, "", false)
			}
		}
	case "sessions":
		d.Text = title + "选择会话\n" + m.Text
		archived := false
		for _, it := range m.Items {
			if it.State == "archived" {
				archived = true
			}
			if (it.State == "archived") != (m.State == "archived") {
				continue
			}
			name := it.Name + " #" + it.Session
			if it.State == "archived" {
				d.add("restore", "恢复 "+name, it.Name, it.Session, false)
			} else {
				d.add("select", name, it.Name, it.Session, false)
				d.add("archive", "归档 "+name, it.Name, it.Session, false)
			}
		}
		if archived && m.State != "archived" {
			d.add("sessions", "已归档", "archived", "", false)
		}
	}
	if m.Kind == "projects" || m.Kind == "sessions" {
		d.selectorEvent = m.ID
		return selectorPages(d)
	}
	d.render()
	return []delivery{d}
}

/* selectorPages keeps selection and archive buttons together. Reserve room
 * for a page label and the message wrapper, including nested JSON escaping. */
func selectorPages(d delivery) []delivery {
	width := 1
	if d.Kind == "sessions" && d.State != "archived" {
		width = 2
	}
	choices := d.buttons
	var archiveView []button
	if n := len(choices); n > 0 && choices[n-1].Op == "sessions" {
		archiveView = choices[n-1:]
		choices = choices[:n-1]
	}
	var pages []delivery
	for {
		count := min(len(choices), 16)
		var page delivery
		for {
			page = d
			page.buttons = append(slices.Clone(choices[:count]), archiveView...)
			page.Actions = nil
			for _, option := range page.buttons {
				page.Actions = append(page.Actions, option.Op)
			}
			page.render()
			raw, _ := json.Marshal(page.Card)
			encoded, _ := json.Marshal(string(raw))
			if len(encoded) <= 22000 || count <= width {
				break
			}
			count -= width
		}
		pages = append(pages, page)
		choices = choices[count:]
		if len(choices) == 0 {
			break
		}
	}
	if len(pages) > 1 {
		for index := range pages {
			pages[index].Text = fmt.Sprintf("%s %d/%d", d.Text, index+1, len(pages))
			pages[index].render()
		}
	}
	return pages
}

// bindSource records the host's decision before presenting the response.
// Topics also holds non-threaded inputs until their direct links are known.
func (b *bridge) bindSource(m message) (bool, error) {
	if m.Reply == "" {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	source, ok := b.Topics[m.Reply]
	if !ok || source.Chat != m.Chat {
		return false, nil
	}
	pending := maps.Clone(b.Topics)
	inTopic := source.Thread != ""
	if m.Session != "" {
		b.Links[m.Reply] = reference{m.Chat, m.Session, m.Project, inTopic}
	} else if inTopic && m.Kind == "ack" {
		// Deliver a selector or refusal in the thread without routing later
		// tasks to a session that the host never chose.
		b.Links[m.Reply] = reference{Chat: m.Chat, Thread: true}
	}
	if !inTopic || m.Session == "" {
		delete(b.Topics, m.Reply)
	}
	if inTopic {
		b.settleTopic(source)
	}
	if err := b.save(); err != nil {
		b.Topics = pending
		return false, err
	}
	return inTopic, nil
}

// settleTopic binds the first input with a session in original intake order.
// A later direct link is usable immediately, even if an older source is still
// being recovered. A sessionless response removes that source from contention.
func (b *bridge) settleTopic(topic topicSource) {
	key := "thread:" + topic.Thread
	if b.Links[key].Session == "" {
		var first string
		for id, s := range b.Topics {
			if s.Chat == topic.Chat && s.Thread == topic.Thread &&
				(first == "" || s.Order < b.Topics[first].Order || s.Order == b.Topics[first].Order && id < first) {
				first = id
			}
		}
		if first == "" || b.Links[first].Session == "" {
			return
		}
		b.Links[key] = b.Links[first]
	}
	for id, s := range b.Topics {
		if s.Chat == topic.Chat && s.Thread == topic.Thread && b.Links[id].Session != "" {
			delete(b.Topics, id)
		}
	}
}

/* link records both original and generated IDs. A topic association never changes a default. */
func (b *bridge) link(d delivery, id string) {
	if d.Session == "" {
		return
	}
	ref := reference{d.Chat, d.Session, d.Project, d.thread}
	b.Links[id] = ref
	if d.Reply != "" {
		if _, exists := b.Links[d.Reply]; !exists {
			b.Links[d.Reply] = ref
		}
	}
}

func (b *bridge) prepare(m message, d *delivery) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.HasPrefix(d.Reply, "action-") {
		d.Reply = ""
	}
	if d.Reply != "" {
		d.thread = d.thread || b.Links[d.Reply].Thread
	}
	if m.Kind == "result" && !b.Delivered[d.uuid].IsZero() {
		b.PendingParts[d.uuid] = true
		return false
	}
	if m.Kind == "progress" {
		if _, finished := b.finished[m.Task]; finished {
			return false
		}
		d.ID = b.Progress[m.Task]
		if previous, ok := b.cards[d.ID]; ok {
			if previous.Text == d.Text && previous.State == m.State {
				return false
			}
			if len(previous.buttons) == 1 && len(d.buttons) == 1 {
				d.buttons[0].Token = previous.buttons[0].Token
				d.render()
			}
		}
		if terminal(m.State) {
			b.finished[m.Task] = time.Now()
		}
	}
	if m.Task != "" && (m.Kind == "result" || m.Kind == "progress" && m.State != "waiting" || m.Kind == "question" || m.Kind == "approval") {
		for id, prev := range b.cards {
			if prev.Task == m.Task && (prev.Kind != "progress" || m.Kind == "result" || terminal(m.State)) {
				delete(b.cards, id)
			}
		}
	}
	return true
}

func (b *bridge) record(d delivery, id string, lastPart bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if d.Kind == "result" {
		b.PendingParts[d.uuid] = true
		b.Delivered[d.uuid] = time.Now()
	}
	b.link(d, id)

	if d.Kind == "progress" {
		if terminal(d.State) {
			delete(b.Progress, d.Task)
		} else {
			b.Progress[d.Task] = id
		}
	}
	if d.Kind == "approval" || d.Kind == "question" {
		b.Decisions[d.Task] = id
	}
	// Persist each partial send before attempting another. The last part and
	// the overall result status share one atomic write in finishResult.
	if d.Kind == "result" && lastPart {
		return nil
	}
	if d.Session != "" || d.Kind == "progress" || d.Kind == "result" {
		if err := b.save(); err != nil {
			return err
		}
	}
	if len(d.buttons) != 0 {
		if d.Kind == "sessions" || d.Kind == "projects" {
			for key, prev := range b.cards {
				if prev.Kind == d.Kind && prev.Chat == d.Chat && prev.User == d.User && prev.selectorEvent != d.selectorEvent {
					delete(b.cards, key)
				}
			}
		}
		b.cards[id] = d
	}
	return nil
}

/* closeCards invalidates interaction authority before any network call. Only the IDs
 * survive a restart, allowing a visible interruption update without restoring grants. */
func (b *bridge) closeCards(ctx context.Context, m message) error {
	if m.Task == "" {
		return nil
	}
	b.mu.Lock()
	var updates []delivery
	add := func(id, kind, description string) {
		if id == "" {
			return
		}
		delete(b.cards, id)
		d := delivery{message: m}
		d.Kind = kind
		d.ID = id
		d.Text = label(m) + "｜" + description
		d.render()
		updates = append(updates, d)
	}
	if m.Kind == "result" || m.Kind == "progress" && m.State != "waiting" || m.Kind == "approval" || m.Kind == "question" {
		add(b.Decisions[m.Task], "expired", "此卡片已失效")
	}
	if m.Kind == "result" {
		b.finished[m.Task] = time.Now()
		add(b.Progress[m.Task], "progress", statuses[m.State])
	}
	b.mu.Unlock()
	var err error
	for _, patch := range updates {
		if _, e := b.send(ctx, patch); e != nil {
			err = e
			continue
		}
		// Revoke authority before the request but keep the target ID until
		// the platform accepts its update. A later result can retry failures.
		b.mu.Lock()
		targets := b.Decisions
		if patch.Kind == "progress" {
			targets = b.Progress
		}
		if targets[m.Task] == patch.ID {
			delete(targets, m.Task)
		}
		b.mu.Unlock()
	}
	return err
}

// finishResult starts the receipt retention period only when both the text
// and all card updates have succeeded. The host may retry for longer than a day.
func (b *bridge) finishResult(parts []string, cleanupErr error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if cleanupErr == nil {
		for _, id := range parts {
			delete(b.PendingParts, id)
			b.Delivered[id] = now
		}
	}
	for id, at := range b.Delivered {
		if !b.PendingParts[id] && now.Sub(at) > 24*time.Hour {
			delete(b.Delivered, id)
		}
	}
	for id, at := range b.finished {
		if now.Sub(at) > 24*time.Hour {
			delete(b.finished, id)
		}
	}
	// A retry may have skipped every text part. Save the new card state and
	// receipts even then. A failed save cannot retire the in-memory evidence.
	if err := b.save(); err != nil {
		for _, id := range parts {
			b.PendingParts[id] = true
		}
		return errors.Join(cleanupErr, err)
	}
	return cleanupErr
}

func (b *bridge) deliver(ctx context.Context, m message) error {
	if m.ID == "" || m.Chat == "" {
		return errors.New("missing event information")
	}
	inTopic, err := b.bindSource(m)
	if err != nil {
		return err
	}
	cleanupErr := b.closeCards(ctx, m)
	if cleanupErr != nil && (m.Kind == "approval" || m.Kind == "question") {
		// Do not replace the outstanding update with another decision card.
		return cleanupErr
	}
	var parts []string
	deliveries := b.present(m)
	for index, d := range deliveries {
		d.thread = inTopic
		d.uuid = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%d", m.ID, index))))[:32]
		if m.Kind == "result" {
			parts = append(parts, d.uuid)
		}
		if !b.prepare(m, &d) {
			continue
		}

		if d.Card != nil {
			content, err := json.Marshal(d.Card)
			if err != nil || len(content) > 26000 {
				return errors.New("invalid or oversized card")
			}
		}
		id, err := b.send(ctx, d)
		if err != nil {
			return err
		}
		if id == "" {
			return errors.New("missing delivery id")
		}
		if err = b.record(d, id, index == len(deliveries)-1); err != nil {
			return err
		}
	}
	if m.Kind == "result" {
		return b.finishResult(parts, cleanupErr)
	}
	return cleanupErr
}
