package core

// Спойлеры (TG-58). Скрытое отправителем под спойлер агент по умолчанию не
// видит: текст — маской, медиа — отказом до скачивания (tgc/spoiler.go).
// Заглянуть можно только с согласия владельца: tg_request_spoiler шлёт ему
// карточку в бот (запрос — в access_requests, scopeSpoiler, тем же путём,
// что запросы доступа), нажатие «Открыть» записывает согласие на эти
// сообщения (spoiler_grants) вместе с решением. Согласие привязано к
// отпечатку спойлеров: сообщение поправили — оно больше не действует.
// Агентам из контейнеров спойлеры не открываются вовсе.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tg"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/store"
	"tgagent/internal/tgc"
)

const scopeSpoiler = "spoiler"

// maxSpoilerIDs — сколько сообщений можно открыть одним запросом.
const maxSpoilerIDs = 10

// spoilerItem — сообщение со спойлером в запросе (и в карточке владельцу).
type spoilerItem struct {
	MsgID        int    `json:"msg_id"`
	Author       string `json:"author,omitempty"`
	Date         string `json:"date,omitempty"`
	PreviewHTML  string `json:"preview_html,omitempty"`
	MediaLabel   string `json:"media_label,omitempty"`
	MediaSpoiler bool   `json:"media_spoiler,omitempty"`
	Fingerprint  string `json:"fingerprint"`
}

// spoilerGrant — согласие владельца на спойлеры одного сообщения.
type spoilerGrant struct {
	Fingerprint string    `json:"fingerprint"`
	GrantedAt   time.Time `json:"granted_at"`
	RequestID   string    `json:"request_id"`
}

var spoilerTab = store.NewTable[*spoilerGrant](store.TSpoilerGrants)

// spoilerKey — ключ согласия: стабильный marked id чата (не alias) и сообщение.
func spoilerKey(peer int64, msgID int) string { return fmt.Sprintf("%d:%d", peer, msgID) }

// spoilerAllowFunc — открыл ли владелец спойлеры сообщения чата peer (и не
// изменились ли они с тех пор). Агенту из контейнера — никогда; база не
// читается — тоже нет.
func spoilerAllowFunc(s *config.Settings, peer int64) tgc.SpoilerAllow {
	if s.Agent != nil {
		return func(tg.MessageClass) bool { return false }
	}
	return func(m tg.MessageClass) bool {
		switch v := m.(type) {
		case *tg.Message:
			if v == nil {
				return false
			}
		case *tg.MessageService:
			if v == nil {
				return false
			}
		default:
			return false
		}
		db, err := stateDB(s)
		if err != nil {
			return false
		}
		g, ok, err := spoilerTab.Get(context.Background(), db.Q(), spoilerKey(peer, m.GetID()))
		return err == nil && ok && g != nil && g.Fingerprint == tgc.SpoilerFingerprint(m)
	}
}

// editAccessDecision — записать решение по запросу (saveAccessDecision):
// согласие на спойлеры (запрос scopeSpoiler стал granted) — в той же
// транзакции, что и решение.
func editAccessDecision(s *config.Settings, fn func(m map[string]*accessRequest) bool) error {
	db, err := stateDB(s)
	if err != nil {
		return err
	}
	ctx := context.Background()
	return db.Write(ctx, func(tx *sql.Tx) error {
		return accessTab.EditTx(ctx, tx, func(m map[string]*accessRequest) (bool, error) {
			pending := map[string]bool{}
			for id, r := range m {
				if r.Status == accessPending {
					pending[id] = true
				}
			}
			if !fn(m) {
				return false, nil
			}
			for id := range pending {
				r := m[id]
				if r == nil || r.Scope != scopeSpoiler || r.Status != accessGranted {
					continue
				}
				for _, it := range r.Spoilers {
					g := &spoilerGrant{Fingerprint: it.Fingerprint, GrantedAt: r.Decided, RequestID: r.ID}
					if err := spoilerTab.Put(ctx, tx, spoilerKey(r.Peer, it.MsgID), g); err != nil {
						return false, err
					}
				}
			}
			return true, nil
		})
	})
}

// spoilerDenied — отказ медиа под спойлером (tgc.SpoilerDenied) агенту: с
// подсказкой, как попросить владельца.
func spoilerDenied(err error, s *config.Settings, rule config.ChatRule, id int) error {
	var sd *tgc.SpoilerDenied
	if !errors.As(err, &sd) {
		return err
	}
	if s.Agent != nil {
		return denied("Медиа сообщения %d под спойлером — агенту из контейнера спойлеры не открываются.", id)
	}
	return denied("Медиа сообщения %d под спойлером: открыть его может только владелец. Попроси: "+
		"tg_request_spoiler(chat=%q, message_ids=[%d], reason=…), затем tg_wait_access(request_id).", id, s.Ref(rule.Alias), id)
}

// spoilerHint — подсказка к выдаче, где есть скрытые спойлеры.
const spoilerHint = "Есть скрытые спойлеры (spoiler_hidden). Открыть их может только владелец: " +
	"tg_request_spoiler(chat, message_ids, reason) → tg_wait_access(request_id), потом перечитай сообщения. " +
	"Без нужды не проси."

// fetchSpoilerMessages — сообщения чата по id и marked id чата (тесты подменяют).
var fetchSpoilerMessages = func(ctx context.Context, s *config.Settings, rule config.ChatRule, isPublic bool,
	ids []int) (peer int64, batch *tgc.Batch, err error) {
	err = tgc.Run(ctx, s, tgc.Opts{Wait: 30 * time.Second, Caller: "request_spoiler"}, func(ctx context.Context, c *tgc.Conn) error {
		t, err := resolveReadTarget(ctx, s, c, rule, isPublic)
		if err != nil {
			return err
		}
		peer = t.MarkedID()
		batch, err = c.Messages(ctx, t, ids)
		return err
	})
	return peer, batch, err
}

// RequestSpoiler — tg_request_spoiler: карточка владельцу в бот с просьбой
// открыть спойлеры этих сообщений.
func RequestSpoiler(ctx context.Context, s *config.Settings, chat string, ids []int, reason string) (*omap.Map, error) {
	if err := onlyLocal(s); err != nil {
		return nil, err
	}
	if n := netOf(s); n != nil {
		return nil, &Bad{Msg: "Спойлеры открываются только в Telegram (" + n.name() + " их не прячет)."}
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, &Bad{Msg: "reason обязателен: по нему владелец решает, открывать ли спойлер. Напиши, зачем и для какой задачи."}
	}
	if len(ids) == 0 || len(ids) > maxSpoilerIDs {
		return nil, &Bad{Msg: fmt.Sprintf("message_ids — от 1 до %d id сообщений со спойлерами.", maxSpoilerIDs)}
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	for i, id := range ids {
		if id <= 0 {
			return nil, &Bad{Msg: fmt.Sprintf("message_ids: %d — не id сообщения.", id)}
		}
		if i > 0 && ids[i-1] == id {
			return nil, &Bad{Msg: fmt.Sprintf("message_ids: %d повторяется.", id)}
		}
	}
	rule, isPublic, err := readableOrPublic(s, chat)
	if err != nil {
		return nil, err
	}
	if !s.BotReady() {
		return nil, &Bad{Msg: "Бот подтверждений не настроен — открыть спойлер кнопкой владельца нельзя."}
	}
	peer, batch, err := fetchSpoilerMessages(ctx, s, rule, isPublic, ids)
	if err != nil {
		return nil, err
	}
	var (
		items   []spoilerItem
		msgs    []tg.MessageClass
		skipped []int
	)
	found := map[int]tg.MessageClass{}
	for _, m := range batch.Messages {
		if tgc.HasSpoilers(m) {
			found[m.GetID()] = m
		}
	}
	for _, id := range ids {
		if msg := found[id]; msg != nil {
			msgs = append(msgs, msg)
		} else {
			skipped = append(skipped, id)
		}
	}
	if len(msgs) == 0 {
		return nil, &Bad{Msg: fmt.Sprintf("В сообщениях %v чата '%s' спойлеров нет (или сообщений нет) — просить нечего.",
			ids, s.Ref(rule.Alias))}
	}
	budget := max(40, (3000-210*len(msgs))/len(msgs)) // карточка — меньше 4000 символов
	for _, m := range msgs {
		it := spoilerItem{MsgID: m.GetID(), Author: tgc.SenderName(m, batch),
			Date:        time.Unix(int64(tgc.MessageDate(m)), 0).Format("02.01.2006 15:04"),
			PreviewHTML: tgc.SpoilerPreviewHTML(m, budget), Fingerprint: tgc.SpoilerFingerprint(m)}
		if msg, ok := m.(*tgc.MessageT); ok && tgc.MediaHiddenBySpoiler(msg) {
			it.MediaSpoiler, it.MediaLabel = true, tgc.MediaLabel(msg)
		}
		items = append(items, it)
	}
	msgIDs := make([]int, len(items))
	for i, it := range items {
		msgIDs[i] = it.MsgID
	}
	out := omap.New().Set("chat", s.Ref(rule.Alias)).Set("message_ids", msgIDs)
	if len(skipped) > 0 {
		out.Set("skipped", skipped).Set("skipped_note", "в этих сообщениях спойлеров нет (или их нет в чате)")
	}
	allow := spoilerAllowFunc(s, peer)
	if !slices.ContainsFunc(msgs, func(m tg.MessageClass) bool { return !allow(m) }) {
		return out.Set("status", "already_granted").Set("next_step",
			"Владелец уже открыл эти спойлеры — перечитай: tg_read_chat(chat, ids=message_ids)."), nil
	}
	title := rule.Title
	if title == "" {
		title = rule.Alias
	}
	req := &accessRequest{ID: outbox.NewID(), Scope: scopeSpoiler, Peer: peer, Alias: rule.Alias, Title: title,
		Reason: reason, Status: accessPending, Agent: agentFrom(ctx), Created: time.Now(), Spoilers: items}
	// такой же запрос ещё ждёт кнопки — вторую карточку не шлём (проверка и
	// запись нового — одной транзакцией)
	dup, sent, err := publishAccessOnce(ctx, s, req, nil, func(r *accessRequest) bool {
		return r.Scope == scopeSpoiler && r.Peer == peer && sameSpoilers(r.Spoilers, items)
	})
	if err != nil {
		return nil, err
	}
	if dup != "" {
		if _, err := adoptOrphan(ctx, s, dup); err != nil { // карточка того запроса не ушла — отправить
			return nil, err
		}
		return out.Set("request_id", dup).Set("status", accessPending).Set("next_step",
			"Такой запрос уже ждёт владельца. Дождись: tg_wait_access(request_id)."), nil
	}
	logEvent(s, "spoiler_requested", "request_id", req.ID, "chat", rule.Alias, "message_ids", msgIDs, "reason", reason)
	out.Set("request_id", req.ID).Set("status", accessPending)
	if !sent {
		return out.Set("next_step", cardPendingStep), nil
	}
	return out.Set("next_step", "Карточка ушла владельцу в бот. Решение придёт уведомлением (если сессия жива); "+
		"дождаться явно — tg_wait_access(request_id). Не проси повторно."), nil
}

func sameSpoilers(a, b []spoilerItem) bool {
	return slices.EqualFunc(a, b, func(x, y spoilerItem) bool { return x.MsgID == y.MsgID && x.Fingerprint == y.Fingerprint })
}

func spoilerKeyboard(s *config.Settings, r *accessRequest) map[string]any {
	p := s.CallbackPrefix() + "a:" + r.ID + ":"
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "👁 Открыть спойлер", "callback_data": p + "ok"}},
		{{"text": "✋ Отказать", "callback_data": p + "no"}},
	}}
}

// escTrunc — экранированный текст не длиннее n рун HTML.
func escTrunc(s string, n int) string { return tgc.RenderSpoilerHTML(s, nil, n) }

// mdBoldHTML — итог карточки (markdown с **…**) в HTML.
func mdBoldHTML(md string) string {
	parts := strings.Split(md, "**")
	if len(parts)%2 == 0 { // непарные — как есть
		return html.EscapeString(md)
	}
	var b strings.Builder
	for i, p := range parts {
		if i%2 == 1 {
			b.WriteString("<b>" + html.EscapeString(p) + "</b>")
		} else {
			b.WriteString(html.EscapeString(p))
		}
	}
	return b.String()
}

// spoilerCardHTML — карточка запроса владельцу (HTML, меньше 4000 символов):
// спойлеры в превью — под <tg-spoiler>.
func spoilerCardHTML(r *accessRequest, status string) string {
	build := func(previews bool) string {
		var b strings.Builder
		b.WriteString("🙈 <b>Запрос на просмотр спойлера</b>")
		if p := config.Profile(); p != "" {
			b.WriteString(" · аккаунт <b>" + escTrunc(p, 40) + "</b>")
		}
		b.WriteString("\n\n<b>Чат:</b> " + escTrunc(r.Title, 100))
		b.WriteString("\n<b>Зачем:</b> " + escTrunc(r.Reason, 500) + "\n")
		for _, it := range r.Spoilers {
			fmt.Fprintf(&b, "\n<b>#%d</b> · %s", it.MsgID, escTrunc(it.Author, 60))
			if it.Date != "" {
				b.WriteString(" · " + escTrunc(it.Date, 20))
			}
			b.WriteString("\n")
			if previews && it.PreviewHTML != "" {
				b.WriteString(it.PreviewHTML + "\n")
			}
			if it.MediaSpoiler {
				// имя файла — тоже часть спойлера: и в карточке под <tg-spoiler>
				b.WriteString("🖼 <i>медиа под спойлером</i>")
				if it.MediaLabel != "" {
					b.WriteString(": <tg-spoiler>" + escTrunc(it.MediaLabel, 60) + "</tg-spoiler>")
				}
				b.WriteString("\n")
			}
		}
		if status != "" {
			b.WriteString("\n" + mdBoldHTML(status))
		}
		return b.String()
	}
	card := build(true)
	if utf8.RuneCountInString(card) >= 4000 { // не должно случиться: превью уже урезаны
		card = build(false)
	}
	return card
}

// htmlCard — карточка запроса в HTML; false — карточка в Markdown.
func htmlCard(r *accessRequest, status string) (string, bool) {
	switch r.Scope {
	case scopeSpoiler:
		return spoilerCardHTML(r, status), true
	case scopeTriage:
		return triageCardHTML(r, status), true
	}
	return "", false
}

func postHTMLCard(ctx context.Context, s *config.Settings, r *accessRequest, card string) (int64, error) {
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	err := botCall(ctx, s, "sendMessage", map[string]any{
		"chat_id": s.ApprovalChatID, "text": card, "parse_mode": "HTML",
		"disable_web_page_preview": true, "reply_markup": accessKeyboard(s, r),
	}, &msg)
	return msg.MessageID, err
}

// editHTMLCard — итог в карточку; кнопки снимаются (reply_markup нет).
func editHTMLCard(ctx context.Context, s *config.Settings, r *accessRequest, card string) error {
	return botCall(ctx, s, "editMessageText", map[string]any{
		"chat_id": s.ApprovalChatID, "message_id": r.CardID, "text": card,
		"parse_mode": "HTML", "disable_web_page_preview": true,
	}, nil)
}

// decideSpoiler — решение владельца по кнопке: ok — открыть, иначе отказ.
func decideSpoiler(r *accessRequest, verdict string) (status, reply string) {
	if verdict == "ok" {
		r.Status = accessGranted
		return "✅ **Спойлеры открыты** — агент увидит эти сообщения целиком, пока их не поправят.", "Спойлеры открыты."
	}
	r.Status = accessDenied
	return "✋ **Отказано** — спойлеры остаются скрытыми.", "Отказано."
}

func spoilerIDs(r *accessRequest) []int {
	ids := make([]int, len(r.Spoilers))
	for i, it := range r.Spoilers {
		ids[i] = it.MsgID
	}
	return ids
}

func idList(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ", ")
}

// spoilerDecisionText — сообщение агенту о решении владельца.
func spoilerDecisionText(s *config.Settings, r *accessRequest) string {
	if r.Status == accessGranted {
		return fmt.Sprintf("tg-agent: владелец открыл спойлеры в «%s» (запрос %s): сообщения %s. Перечитай их: "+
			"tg_read_chat(chat=%q, ids=[%s]).", r.Title, r.ID, idList(spoilerIDs(r)), s.Ref(r.Alias), idList(spoilerIDs(r)))
	}
	return fmt.Sprintf("tg-agent: владелец не стал открывать спойлеры в «%s» (запрос %s). Не проси снова без новой просьбы владельца.",
		r.Title, r.ID)
}

// spoilerWaitResult — ответ tg_wait_access по запросу спойлера.
func spoilerWaitResult(s *config.Settings, r *accessRequest) *omap.Map {
	out := omap.New().Set("request_id", r.ID).Set("scope", scopeSpoiler).Set("chat", s.Ref(r.Alias)).
		Set("message_ids", spoilerIDs(r)).Set("status", r.Status)
	switch r.Status {
	case accessGranted:
		out.Set("hint", fmt.Sprintf("Спойлеры открыты — перечитай: tg_read_chat(chat=%q, ids=[%s]). Сообщение поправят — "+
			"спойлер снова скроется.", s.Ref(r.Alias), idList(spoilerIDs(r))))
	case accessDenied:
		out.Set("hint", "Владелец отказал. Не проси снова без его новой просьбы.")
	default:
		out.Set("status", "waiting").Set("hint", "Владелец ещё не нажал кнопку. Это не отказ: решение придёт уведомлением; займись другим.")
	}
	return out
}
