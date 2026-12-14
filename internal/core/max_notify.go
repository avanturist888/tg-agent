package core

// Прямой форвард входящих уведомлений MAX в Telegram-бот владельца
// (TG_MAX_NOTIFY). Не ослабляет белый список chats.toml и не передаёт текст
// сообщений агентам или в аудит.

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"
	"sync"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/maxc"
)

const (
	maxNotifySeenCap  = 256
	maxNotifyMaxRunes = 3500
)

type maxNotifyKey struct {
	chatID int64
	msgID  int64
}

var maxNotifySeen struct {
	sync.Mutex
	keys map[maxNotifyKey]struct{}
	ring []maxNotifyKey
	pos  int
}

func maxNotifyMarkSeen(chatID, msgID int64) bool {
	if msgID == 0 {
		return false
	}
	key := maxNotifyKey{chatID: chatID, msgID: msgID}
	maxNotifySeen.Lock()
	defer maxNotifySeen.Unlock()
	if maxNotifySeen.keys == nil {
		maxNotifySeen.keys = make(map[maxNotifyKey]struct{}, maxNotifySeenCap)
		maxNotifySeen.ring = make([]maxNotifyKey, maxNotifySeenCap)
	}
	if _, dup := maxNotifySeen.keys[key]; dup {
		return true
	}
	if len(maxNotifySeen.keys) >= maxNotifySeenCap {
		old := maxNotifySeen.ring[maxNotifySeen.pos]
		delete(maxNotifySeen.keys, old)
	}
	maxNotifySeen.ring[maxNotifySeen.pos] = key
	maxNotifySeen.keys[key] = struct{}{}
	maxNotifySeen.pos = (maxNotifySeen.pos + 1) % maxNotifySeenCap
	return false
}

func maxNotifyUnmarkSeen(chatID, msgID int64) {
	if msgID == 0 {
		return
	}
	maxNotifySeen.Lock()
	delete(maxNotifySeen.keys, maxNotifyKey{chatID: chatID, msgID: msgID})
	maxNotifySeen.Unlock()
}

func maxNotifyErrKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "bot_api_error"
	}
}

func maxNotifyResetSeen() {
	maxNotifySeen.Lock()
	maxNotifySeen.keys = nil
	maxNotifySeen.ring = nil
	maxNotifySeen.pos = 0
	maxNotifySeen.Unlock()
}

// maxForwardNotify — переслать входящее уведомление MAX в бот владельца.
func maxForwardNotify(s *config.Settings, ev maxc.Event) {
	if s == nil || s.MaxNotify == "" || s.MaxNotify == "off" || !s.BotReady() {
		return
	}
	m := ev.Message
	if m == nil || m.Status == "REMOVED" {
		return
	}
	if ev.ChatID == maxc.SavedChat {
		return
	}
	text := strings.TrimSpace(m.Text)
	if text == "" && len(m.Attaches) == 0 {
		return
	}

	maxRT.Lock()
	self := maxRT.self
	ch, hasChat := maxRT.chats[ev.ChatID]
	cl := maxRT.client
	maxRT.Unlock()

	if self != 0 && m.Sender == self {
		return
	}
	if (!hasChat || ch.Type == "") && cl != nil {
		ictx, icancel := context.WithTimeout(context.Background(), 3*time.Second)
		if c, err := cl.Conn(ictx); err == nil && c != nil {
			if chats, cerr := c.ChatsInfo(ictx, []int64{ev.ChatID}); cerr == nil && len(chats) > 0 {
				ch = chats[0]
				hasChat = true
				maxRT.Lock()
				if maxRT.chats != nil {
					maxRT.chats[ev.ChatID] = ch
				}
				maxRT.Unlock()
			}
		}
		icancel()
	}
	if hasChat && ch.Muted(time.Now()) {
		return
	}
	if ch.Type == "CHANNEL" {
		return
	}
	if (s.MaxNotify == "on" || s.MaxNotify == "dialogs") && ch.Type == "CHAT" {
		return
	}

	tags := maxNotifyAttachTags(m.Attaches)
	_, _, hasOTP := maxc.FindOTPButton(m.Attaches)
	if text == "" && len(tags) == 0 && !hasOTP {
		return
	}
	if maxNotifyMarkSeen(ev.ChatID, m.ID) {
		return
	}
	if hasOTP {
		rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
		var c *maxc.Conn
		if cl != nil {
			if conn, err := cl.Conn(rctx); err == nil {
				c = conn
			}
		}
		if resolved, _ := maxResolveOTP(rctx, s, c, ev.ChatID, m); resolved != "" {
			text = resolved
			tags = nil // баннер-заглушка [photo] не нужен, когда код уже раскрыт
		}
		rcancel()
	}
	if text == "" && len(tags) == 0 {
		maxNotifyUnmarkSeen(ev.ChatID, m.ID)
		return
	}

	header := maxNotifyHeader(ev.ChatID, ch, m.Sender)
	if r := []rune(text); len(r) > maxNotifyMaxRunes {
		text = string(r[:maxNotifyMaxRunes]) + "…"
	}

	var b strings.Builder
	b.WriteString(header)
	if text != "" {
		b.WriteByte('\n')
		b.WriteString(html.EscapeString(text))
	}
	if len(tags) > 0 {
		b.WriteByte('\n')
		b.WriteString(strings.Join(tags, " "))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	if err := botCall(ctx, s, "sendMessage", map[string]any{
		"chat_id":              s.ApprovalChatID,
		"text":                 b.String(),
		"parse_mode":           "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
	}, nil); err != nil {
		maxNotifyUnmarkSeen(ev.ChatID, m.ID)
		logEvent(s, "max_notify_failed", "chat_id", ev.ChatID, "kind", maxNotifyErrKind(err))
	}
}

func maxNotifyHeader(chatID int64, ch maxc.Chat, senderID int64) string {
	if ch.Type == "CHAT" {
		group := strings.TrimSpace(ch.Title)
		if group == "" {
			group = fmt.Sprintf("id %d", chatID)
		}
		sender := maxNotifySenderName(senderID)
		if sender == "" && senderID != 0 {
			sender = fmt.Sprintf("id %d", senderID)
		}
		if sender != "" {
			return fmt.Sprintf("💬 <b>MAX · %s</b> — %s", html.EscapeString(group), html.EscapeString(sender))
		}
		return fmt.Sprintf("💬 <b>MAX · %s</b>", html.EscapeString(group))
	}
	name := strings.TrimSpace(ch.Title)
	if name == "" {
		name = maxNotifySenderName(senderID)
	}
	if name == "" {
		name = fmt.Sprintf("id %d", chatID)
	}
	return fmt.Sprintf("💬 <b>MAX · %s</b>", html.EscapeString(name))
}

func maxNotifySenderName(senderID int64) string {
	if senderID == 0 {
		return ""
	}
	maxRT.Lock()
	name, ok := maxRT.names[senderID]
	cl := maxRT.client
	maxRT.Unlock()
	if ok && name != "" {
		return strings.TrimSpace(name)
	}
	if cl == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := cl.Conn(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(maxName(ctx, c, senderID))
}

func maxNotifyAttachTags(attaches []map[string]any) []string {
	var tags []string
	for _, a := range attaches {
		switch attachType(a) {
		case "", "INLINE_KEYBOARD", "CONTROL":
			continue
		}
		if kind := maxMediaKind(a); kind != "" {
			tags = append(tags, "["+html.EscapeString(kind)+"]")
		}
	}
	return tags
}
