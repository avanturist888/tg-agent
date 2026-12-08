package core

// Правка отправленного агентом сообщения (tg_edit_message).
//
// Править можно только то, что ушло через tg-agent (черновик со статусом
// sent и этим message_id), и только в течение TG_EDIT_WINDOW_MIN минут
// после отправки (по умолчанию час). Правка меняет то, что уже видят
// собеседники, поэтому она — тот же черновик и тот же путь подтверждения:
// карточка «было → станет» с кнопками, в чате с автоотправкой — окно на
// отмену. Отправляет её DeliverApproved (EditOf → messages.editMessage).
// Меняется только текст, файлы не трогаются.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

// editTarget — отправленный через tg-agent черновик с этим сообщением
// (не правка, не удаление, не голос и не BotFather). Если wantPeer != 0
// (Telegram), допускается только черновик с этим PeerID.
func editTarget(s *config.Settings, alias string, msgID, wantPeer int64) (*outbox.Draft, error) {
	drafts, err := outbox.New(s.DataDir()).List(outbox.Sent)
	if err != nil {
		return nil, err
	}
	var found *outbox.Draft
	for _, d := range drafts {
		if d.Chat != alias || d.EditOf != 0 || d.DeleteOf != 0 || d.Vote != nil || d.Bot != nil || !d.HasMessageID(msgID) {
			continue
		}
		if s.IsTelegram() && wantPeer != 0 && d.PeerID != wantPeer {
			continue
		}
		found = d
	}
	if found == nil {
		return nil, denied("Сообщение %d в чате '%s' отправлено не через tg-agent — править можно только "+
			"свои сообщения (message_id из ответа tg_wait_approval / tg_send_draft).", msgID, s.Ref(alias))
	}
	return validateEditOrig(s, found, msgID)
}

func validateEditOrig(s *config.Settings, orig *outbox.Draft, msgID int64) (*outbox.Draft, error) {
	if err := visibleDraft(s, orig); err != nil {
		return nil, err
	}
	if s.IsTelegram() {
		if orig.HasScheduledPending() {
			return nil, denied("Сообщение %d в чате '%s' ещё в очереди отложенных — дождись доставки в чат, потом правь.", msgID, s.Ref(orig.Chat))
		}
		if orig.Repaired {
			return nil, denied("ID сообщения %d в чате '%s' восстановлен эвристически по истории — править можно только сообщения с подтверждённым ID из ответа Telegram.", msgID, s.Ref(orig.Chat))
		}
		if orig.PeerID == 0 {
			return nil, denied("У сообщения %d в чате '%s' не сохранён идентификатор чата (отправлено до обновления tg-agent) — править можно только сообщения с подтверждённой привязкой к чату.", msgID, s.Ref(orig.Chat))
		}
	}
	return orig, nil
}

// fetchEditOld — свежая проверка сообщения в Telegram при создании черновика
// правки: проверяет peer, авторство, окно правки и наличие текста, возвращает
// текущий текст и стабильный marked peer ID (тесты подменяют).
var fetchEditOld = func(ctx context.Context, s *config.Settings, rule config.ChatRule, messageID, expectedPeer int64) (old string, peerID int64, err error) {
	window := time.Duration(s.EditWindowMin) * time.Minute
	err = tgc.Run(ctx, s, tgc.Opts{}, func(ctx context.Context, c *tgc.Conn) error {
		t, err := c.Resolve(ctx, rule)
		if err != nil {
			return err
		}
		peerID = t.MarkedID()
		if expectedPeer == 0 || expectedPeer != peerID {
			return denied("Alias '%s' теперь указывает на другой чат — править сообщение %d по прежнему alias нельзя.", s.Ref(rule.Alias), messageID)
		}
		m, _, err := c.Message(ctx, t, int(messageID))
		if err != nil {
			return err
		}
		msg, ok := m.(*tgc.MessageT)
		if !ok || m == nil {
			return &Bad{Msg: fmt.Sprintf("Сообщения %d больше нет (удалено) — править нечего.", messageID)}
		}
		if !msg.Out && t.Kind != "self" { // в Избранном своё приходит без out
			return denied("Сообщение %d отправлено не с этого аккаунта.", messageID)
		}
		if age := time.Since(time.Unix(int64(msg.Date), 0)); age > window {
			return denied("Сообщение %d отправлено %s назад, а править своё можно %d мин после отправки. "+
				"Нужна поправка — напиши новым сообщением.", messageID, age.Round(time.Minute), s.EditWindowMin)
		}
		if strings.TrimSpace(msg.Message) == "" && msg.Media != nil && !hasRich(msg) {
			return &Bad{Msg: "Это сообщение — файл без текста; tg_edit_message правит только текст."}
		}
		old = tgc.MessageText(msg)
		if tgc.HasSpoilers(msg) && !spoilerAllowFunc(s, peerID)(msg) {
			old = tgc.MaskMessageText(msg) // прежний текст уходит агенту и в карточку
		}
		return nil
	})
	return old, peerID, err
}

// EditMessage — tg_edit_message: черновик правки отправленного сообщения.
func EditMessage(ctx context.Context, s *config.Settings, chat string, messageID int64, draftID, text, note, format string) (*omap.Map, error) {
	rule, err := sendable(s, chat)
	if err != nil {
		return nil, err
	}
	var orig *outbox.Draft
	if draftID != "" { // правку можно указать и черновиком, которым сообщение ушло
		d, err := outbox.New(s.DataDir()).Get(draftID)
		if err != nil {
			return nil, err
		}
		if err := visibleDraft(s, d); err != nil {
			return nil, err
		}
		if d.Chat != rule.Alias || d.Status != outbox.Sent || d.MessageID == nil || d.DeleteOf != 0 || d.Vote != nil || d.Bot != nil {
			return nil, &Bad{Msg: fmt.Sprintf("Черновик %s не отправлен в этот чат — править нечего.", draftID)}
		}
		if s.IsTelegram() {
			if d.HasScheduledPending() {
				return nil, denied("Черновик %s ещё в очереди отложенных — дождись доставки в чат, потом правь.", draftID)
			}
			if d.Repaired {
				return nil, denied("ID сообщения черновика %s восстановлен эвристически по истории — править можно только сообщения с подтверждённым ID из ответа Telegram.", draftID)
			}
			if d.EditOf == 0 {
				messageID = *d.MessageID
				orig, err = validateEditOrig(s, d, messageID)
				if err != nil {
					return nil, err
				}
			} else {
				messageID = d.EditOf
				if d.PeerID == 0 {
					return nil, denied("У правки %s не сохранён идентификатор чата (отправлено до обновления tg-agent) — править можно только сообщения с подтверждённой привязкой к чату.", draftID)
				}
				orig, err = editTarget(s, rule.Alias, messageID, d.PeerID)
				if err != nil {
					return nil, err
				}
			}
		} else {
			messageID = *d.MessageID
			if d.EditOf != 0 {
				messageID = d.EditOf
			}
		}
	}
	if orig == nil {
		if messageID <= 0 {
			return nil, &Bad{Msg: "Укажи message_id своего отправленного сообщения (или draft_id, которым оно ушло)."}
		}
		if s.IsMAX() { // id MAX мог прийти округлённым — это id одного из наших отправленных
			messageID = maxNearestSent(s, rule.Alias, messageID)
		}
		orig, err = editTarget(s, rule.Alias, messageID, 0)
		if err != nil {
			return nil, err
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, &Bad{Msg: "Пустой текст: правка заменяет текст сообщения целиком — передай новый текст."}
	}
	if format == "" {
		format = "markdown"
	}
	if format != "markdown" && format != "plain" {
		return nil, &Bad{Msg: "format: только 'markdown' или 'plain'."}
	}
	if n := len([]rune(text)); n > 32768 {
		return nil, &Bad{Msg: fmt.Sprintf("Слишком длинно: %d символов, предел Telegram — 32768.", n)}
	}
	var old string
	var peerID int64
	if n := netOf(s); n != nil {
		if old, err = n.editOld(ctx, s, rule, messageID); err != nil {
			return nil, err
		}
		return editDraft(ctx, s, rule, orig, messageID, 0, old, text, note, format, nil)
	}
	old, peerID, err = fetchEditOld(ctx, s, rule, messageID, orig.PeerID)
	if err != nil {
		return nil, err
	}
	if orig.PeerID == 0 || orig.PeerID != peerID {
		return nil, denied("Alias '%s' теперь указывает на другой чат — править сообщение %d по прежнему alias нельзя.", s.Ref(rule.Alias), messageID)
	}
	text, mentionNotes := fixMentions(ctx, s, rule, text, format)
	return editDraft(ctx, s, rule, orig, messageID, peerID, old, text, note, format, mentionNotes)
}

// editDraft — черновик правки: тот же путь подтверждения, что у сообщения.
func editDraft(ctx context.Context, s *config.Settings, rule config.ChatRule, orig *outbox.Draft, messageID, peerID int64,
	old, text, note, format string, mentionNotes []*omap.Map) (*omap.Map, error) {
	opts := outbox.CreateOpts{Chat: rule.Alias, Text: text, TTLMin: s.DraftTTLMin, Note: note,
		Fmt: format, Origin: draftOrigin(s), Topic: orig.Topic, TopicTitle: orig.TopicTitle,
		EditOf: messageID, EditOld: old, EditPeer: peerID}
	auto := rule.AutoSend()
	if auto {
		at := time.Now().Add(time.Duration(s.AutoSendDelaySec) * time.Second)
		opts.SendAt = &at
	}
	d, err := outbox.New(s.DataDir()).Create(opts)
	if err != nil {
		return nil, err
	}
	logEvent(s, "edit_draft", "draft_id", d.ID, "chat", rule.Alias, "message_id", messageID,
		"of_draft", orig.ID, "chars", len([]rune(text)))
	out := omap.New().Set("draft_id", d.ID).Set("chat", s.Ref(rule.Alias)).Set("edit_of", messageID)
	if rule.Read {
		out.Set("old_text", old)
	}
	out.Set("text", d.Text).Set("expires_at", d.ExpiresAt)
	if mentionNotes != nil {
		out.Set("mentions", mentionNotes)
	}
	return finishDraft(ctx, s, rule, d, out, note, auto)
}

func hasRich(m *tgc.MessageT) bool {
	_, ok := m.GetRichMessage()
	return ok
}
