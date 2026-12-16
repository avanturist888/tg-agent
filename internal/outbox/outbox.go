// Package outbox — очередь черновиков (таблица drafts в data/state.db).
//
// Агент кладёт сюда текст, человек подтверждает. Очередь общая для всех
// процессов профиля, каждое изменение — одна транзакция (db.go). Поля,
// которых этот код не знает (от более новой сборки), сохраняются при
// перезаписи: черновик хранится целиком, как JSON.
package outbox

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"tgagent/internal/audit"
	"tgagent/internal/omap"
)

const (
	Pending   = "pending"
	Approved  = "approved"
	Scheduled = "scheduled" // автоотправка: одобрено сразу, уйдёт в send_at, если не отменят
	Sent      = "sent"
	Cancelled = "cancelled"
	Expired   = "expired"
)

// NotFound — нет черновика с таким id.
type NotFound struct{ ID string }

func (e *NotFound) Error() string {
	return fmt.Sprintf("Черновик '%s' не найден", e.ID)
}

// BadState — действие невозможно в текущем статусе.
type BadState struct{ Msg string }

func (e *BadState) Error() string { return e.Msg }

// FileSnap — снимок вложения черновика.
type FileSnap struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Source string `json:"source,omitempty"`
	Kind   string `json:"kind,omitempty"` // photo/audio; пусто — документ без сжатия
}

// PollSpec — опрос вместо текста (tg_draft_poll). Варианты нумеруются с 0.
type PollSpec struct {
	Question  string   `json:"question"`
	Options   []string `json:"options"`
	Anonymous bool     `json:"anonymous"`
	Multiple  bool     `json:"multiple,omitempty"`
	Quiz      bool     `json:"quiz,omitempty"`
	Correct   []int    `json:"correct,omitempty"`
	Solution  string   `json:"solution,omitempty"`
}

// VoteSpec — голос владельца в опросе (tg_vote). Options пусто — снять голос.
// Question и Labels — для карточки: за что именно голос.
type VoteSpec struct {
	MessageID int64    `json:"message_id"`
	Options   []int    `json:"options"`
	Question  string   `json:"question"`
	Labels    []string `json:"labels"`
	// SpoilersMasked — Question и Labels записаны со спойлерами под маской
	// (черновики до TG-58 — нет: их тексты агенту не показываются)
	SpoilersMasked bool `json:"spoilers_masked,omitempty"`
}

// BotSpec — не сообщение, а действие в BotFather (tg_botfather): служба сама
// ведёт диалог, токен из ответа кладёт в хранилище и удаляет из чата.
type BotSpec struct {
	Action   string `json:"action"`             // newbot, token, revoke, setname, …, purge_tokens
	Bot      string `json:"bot,omitempty"`      // @username бота (кроме newbot и purge_tokens)
	Name     string `json:"name,omitempty"`     // newbot: отображаемое имя
	Username string `json:"username,omitempty"` // newbot: username, кончается на bot
	Value    string `json:"value,omitempty"`    // новое значение для set*
	EnvFile  string `json:"env_file,omitempty"` // куда ещё записать токен (KEY=… в .env)
	EnvKey   string `json:"env_key,omitempty"`
}

// LeaveSpec — не сообщение, а выход владельца из каналов и групп
// (tg_leave_chats). Только кнопкой владельца, без автоотправки. Chats —
// снимки на момент создания черновика: выход идёт ровно по ним (id и
// access_hash), без нового поиска по названию или alias.
type LeaveSpec struct {
	Chats []LeaveChat `json:"chats"`
}

// LeaveChat — снимок чата для выхода и итог по нему.
type LeaveChat struct {
	ID       int64  `json:"id"`   // marked peer ID (формат Bot API: -100… канал/супергруппа, -… группа)
	Kind     string `json:"kind"` // channel, supergroup, group
	Hash     int64  `json:"access_hash,omitempty"`
	Title    string `json:"title"`
	Username string `json:"username,omitempty"`
	// итог выполнения: Left — вышел (или уже не участник), Error — не вышло
	Left  bool   `json:"left,omitempty"`
	Error string `json:"error,omitempty"`
}

// KindPhoto — файл уходит фотографией (Telegram покажет его прямо в ленте).
const KindPhoto = "photo"

// KindAudio — аудиотрек в плеере Telegram, не голосовое сообщение.
const KindAudio = "audio"

// KindVideo — видео в ленте Telegram (inline со стримингом), не файл-документ.
const KindVideo = "video"

// Draft — черновик сообщения.
type Draft struct {
	ID             string
	Chat           string
	Text           string
	ReplyTo        *int64
	CreatedAt      string
	ExpiresAt      string
	Status         string
	Origin         string
	ApprovedAt     *string
	SentAt         *string
	MessageID      *int64
	FileMessageIDs []int64
	BotMessageID   *int64
	Fmt            string
	Files          []FileSnap
	SendError      *string
	// MaybeSent — одна из попыток могла дойти целиком или частью (обрыв после
	// начала отправки, ушла часть): новый черновик вслепую задвоил бы её.
	// Не снимается следующим сбоем «точно не ушло», только отправкой.
	MaybeSent bool
	Note      string
	History   []json.RawMessage
	SendAt    *string // только у scheduled
	// ScheduleAt — когда Telegram сам опубликует сообщение (нативное
	// отложенное, schedule_date); nil — сразу. К окну автоотправки SendAt
	// отношения не имеет.
	ScheduleAt *time.Time
	// Topic — тема форума, куда уйдёт сообщение (0 — не форум), TopicTitle — её название
	Topic      int
	TopicTitle string
	// EditOf — это не новое сообщение, а правка уже отправленного (его id);
	// EditOld — его текст до правки (для карточки «было → станет»);
	// EditPeer — стабильный marked peer ID чата на момент создания черновика правки (Telegram).
	EditOf   int64
	EditOld  string
	EditPeer int64
	// DeleteOf — это не новое сообщение, а удаление уже отправленного (его id);
	// DeleteOld — снимок его содержимого (для карточки подтверждения);
	// DeletePeer — стабильный marked peer ID чата на момент создания черновика удаления.
	DeleteOf   int64
	DeleteOld  string
	DeletePeer int64
	// PeerID — стабильный marked peer ID чата, в который сообщение реально ушло (Telegram).
	PeerID int64
	// Scheduled — сообщение ушло в очередь отложенных Telegram (Избранное, schedule_date):
	// в MessageID (и FileMessageIDs) лежат id очереди, пока RelinkScheduled не заменит их на реальные.
	Scheduled bool
	// MainScheduled и FileScheduled — какие именно слоты (MessageID и каждый элемент FileMessageIDs)
	// ещё содержат id очереди отложенных. Заполняются только когда в отложенном черновике есть FileMessageIDs.
	MainScheduled bool
	FileScheduled []bool
	// Repaired — MessageID восстановлен эвристически по истории (repair.go), а не получен от Telegram.
	Repaired bool
	// Poll — черновик опроса (текста и файлов тогда нет)
	Poll *PollSpec
	// Vote — не сообщение, а голос владельца в опросе
	Vote *VoteSpec
	// Bot — не сообщение, а действие в BotFather
	Bot *BotSpec
	// Sticker — отправка стикера в виде "<pack>/<document_id>" (без текста и файлов)
	Sticker string
	// Leave — не сообщение, а выход из каналов и групп (Chat пуст)
	Leave *LeaveSpec
	// CardDue — окончательный итог (отправлено, отменено, протухло) в
	// карточке ещё не показан: ставит та же запись, что меняет статус
	// (MarkSent, Cancel, протухание), CardDueAt — когда; снимает показ
	// (CardShown). Процесс умер или база и Bot API не ответили между ними —
	// итог покажет уборка (core.showDueCards), а не оставит карточку
	// прежней.
	CardDue   bool
	CardDueAt string

	extra *omap.Map // поля от других версий — возвращаем при записи как есть
}

var known = map[string]bool{
	"id": true, "chat": true, "text": true, "reply_to": true, "created_at": true, "expires_at": true,
	"status": true, "origin": true, "approved_at": true, "sent_at": true, "message_id": true,
	"file_message_ids": true, "bot_message_id": true, "fmt": true, "files": true, "send_error": true, "maybe_sent": true, "note": true,
	"history": true, "send_at": true, "schedule_at": true, "topic": true, "topic_title": true, "edit_of": true, "edit_old": true, "edit_peer": true,
	"delete_of": true, "delete_old": true, "delete_peer": true, "peer_id": true, "scheduled": true,
	"main_scheduled": true, "file_scheduled": true, "scheduled_queue_ids": true, "repaired": true,
	"poll": true, "vote": true, "bot": true, "sticker": true, "leave": true, "card_due": true, "card_due_at": true,
}

func (d *Draft) MarshalJSON() ([]byte, error) {
	m := omap.New()
	if d.extra != nil {
		m.Merge(d.extra)
	}
	files := d.Files
	if files == nil {
		files = []FileSnap{}
	}
	history := d.History
	if history == nil {
		history = []json.RawMessage{}
	}
	m.Set("id", d.ID).Set("chat", d.Chat).Set("text", d.Text).Set("reply_to", d.ReplyTo).
		Set("created_at", d.CreatedAt).Set("expires_at", d.ExpiresAt).Set("status", d.Status).
		Set("origin", d.Origin).Set("approved_at", d.ApprovedAt).Set("sent_at", d.SentAt).
		Set("message_id", d.MessageID).Set("bot_message_id", d.BotMessageID).Set("fmt", d.Fmt).
		Set("files", files).Set("send_error", d.SendError).Set("note", d.Note).Set("history", history)
	if len(d.FileMessageIDs) > 0 {
		m.Set("file_message_ids", d.FileMessageIDs)
	}
	if d.MaybeSent {
		m.Set("maybe_sent", true)
	}
	if d.SendAt != nil {
		m.Set("send_at", d.SendAt)
	}
	if d.ScheduleAt != nil {
		m.Set("schedule_at", d.ScheduleAt)
	}
	if d.Topic != 0 {
		m.Set("topic", d.Topic).Set("topic_title", d.TopicTitle)
	}
	if d.EditOf != 0 {
		m.Set("edit_of", d.EditOf).Set("edit_old", d.EditOld)
	}
	if d.EditPeer != 0 {
		m.Set("edit_peer", d.EditPeer)
	}
	if d.DeleteOf != 0 {
		m.Set("delete_of", d.DeleteOf).Set("delete_old", d.DeleteOld)
	}
	if d.DeletePeer != 0 {
		m.Set("delete_peer", d.DeletePeer)
	}
	if d.PeerID != 0 {
		m.Set("peer_id", d.PeerID)
	}
	if d.Scheduled {
		m.Set("scheduled", true)
	}
	if d.MainScheduled {
		m.Set("main_scheduled", true)
	}
	if len(d.FileScheduled) > 0 {
		m.Set("file_scheduled", d.FileScheduled)
	}
	if d.Repaired {
		m.Set("repaired", true)
	}
	if d.Poll != nil {
		m.Set("poll", d.Poll)
	}
	if d.Vote != nil {
		m.Set("vote", d.Vote)
	}
	if d.Bot != nil {
		m.Set("bot", d.Bot)
	}
	if d.Sticker != "" {
		m.Set("sticker", d.Sticker)
	}
	if d.Leave != nil {
		m.Set("leave", d.Leave)
	}
	if d.CardDue {
		m.Set("card_due", true)
		m.Set("card_due_at", d.CardDueAt)
	}
	return m.MarshalJSON()
}

func (d *Draft) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var aux struct {
		ID                string            `json:"id"`
		Chat              string            `json:"chat"`
		Text              string            `json:"text"`
		ReplyTo           *int64            `json:"reply_to"`
		CreatedAt         string            `json:"created_at"`
		ExpiresAt         string            `json:"expires_at"`
		Status            string            `json:"status"`
		Origin            string            `json:"origin"`
		ApprovedAt        *string           `json:"approved_at"`
		SentAt            *string           `json:"sent_at"`
		MessageID         *int64            `json:"message_id"`
		FileMessageIDs    []int64           `json:"file_message_ids,omitempty"`
		BotMessageID      *int64            `json:"bot_message_id"`
		Fmt               string            `json:"fmt"`
		Files             []FileSnap        `json:"files"`
		SendError         *string           `json:"send_error"`
		MaybeSent         bool              `json:"maybe_sent,omitempty"`
		Note              string            `json:"note"`
		History           []json.RawMessage `json:"history"`
		SendAt            *string           `json:"send_at"`
		ScheduleAt        *time.Time        `json:"schedule_at,omitempty"`
		Topic             int               `json:"topic"`
		TopicTitle        string            `json:"topic_title"`
		EditOf            int64             `json:"edit_of"`
		EditOld           string            `json:"edit_old"`
		EditPeer          int64             `json:"edit_peer,omitempty"`
		DeleteOf          int64             `json:"delete_of,omitempty"`
		DeleteOld         string            `json:"delete_old,omitempty"`
		DeletePeer        int64             `json:"delete_peer,omitempty"`
		PeerID            int64             `json:"peer_id,omitempty"`
		Scheduled         bool              `json:"scheduled,omitempty"`
		MainScheduled     bool              `json:"main_scheduled,omitempty"`
		FileScheduled     []bool            `json:"file_scheduled,omitempty"`
		ScheduledQueueIDs []int64           `json:"scheduled_queue_ids,omitempty"`
		Repaired          bool              `json:"repaired,omitempty"`
		Poll              *PollSpec         `json:"poll"`
		Vote              *VoteSpec         `json:"vote"`
		Bot               *BotSpec          `json:"bot"`
		Sticker           string            `json:"sticker"`
		Leave             *LeaveSpec        `json:"leave"`
		CardDue           bool              `json:"card_due"`
		CardDueAt         string            `json:"card_due_at"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*d = Draft{
		ID: aux.ID, Chat: aux.Chat, Text: aux.Text, ReplyTo: aux.ReplyTo, CreatedAt: aux.CreatedAt,
		ExpiresAt: aux.ExpiresAt, Status: aux.Status, Origin: aux.Origin, ApprovedAt: aux.ApprovedAt,
		SentAt: aux.SentAt, MessageID: aux.MessageID, FileMessageIDs: aux.FileMessageIDs, BotMessageID: aux.BotMessageID, Fmt: aux.Fmt,
		Files: aux.Files, SendError: aux.SendError, MaybeSent: aux.MaybeSent, Note: aux.Note, History: aux.History, SendAt: aux.SendAt, ScheduleAt: aux.ScheduleAt,
		Topic: aux.Topic, TopicTitle: aux.TopicTitle, EditOf: aux.EditOf, EditOld: aux.EditOld, EditPeer: aux.EditPeer,
		DeleteOf: aux.DeleteOf, DeleteOld: aux.DeleteOld, DeletePeer: aux.DeletePeer, PeerID: aux.PeerID,
		Scheduled: aux.Scheduled, MainScheduled: aux.MainScheduled, FileScheduled: aux.FileScheduled, Repaired: aux.Repaired, Poll: aux.Poll, Vote: aux.Vote,
		Bot: aux.Bot, Sticker: aux.Sticker, Leave: aux.Leave, CardDue: aux.CardDue, CardDueAt: aux.CardDueAt,
	}
	if d.Status == "" {
		d.Status = Pending
	}
	if d.Origin == "" {
		d.Origin = "agent"
	}
	if d.Fmt == "" {
		d.Fmt = "markdown"
	}
	// Совместимость с промежуточным форматом 8fb39b8 (scheduled_queue_ids без file_scheduled).
	if len(aux.ScheduledQueueIDs) > 0 && len(d.FileScheduled) == 0 {
		qset := make(map[int64]bool, len(aux.ScheduledQueueIDs))
		for _, qid := range aux.ScheduledQueueIDs {
			qset[qid] = true
		}
		if d.MessageID != nil && qset[*d.MessageID] {
			d.MainScheduled = true
		}
		if len(d.FileMessageIDs) > 0 {
			d.FileScheduled = make([]bool, len(d.FileMessageIDs))
			for i, fid := range d.FileMessageIDs {
				d.FileScheduled[i] = qset[fid]
			}
		}
	}
	// незнакомые поля сохраняем в исходном порядке
	dec := json.NewDecoder(bytes.NewReader(data))
	if _, err := dec.Token(); err == nil {
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			key, _ := tok.(string)
			var v json.RawMessage
			if err := dec.Decode(&v); err != nil {
				break
			}
			if !known[key] {
				if d.extra == nil {
					d.extra = omap.New()
				}
				d.extra.Set(key, v)
			}
		}
	}
	_ = raw
	return nil
}

// IsExpired — протух ли ещё не решённый черновик.
func (d *Draft) IsExpired(now time.Time) bool {
	if d.Status != Pending && d.Status != Approved && d.Status != Scheduled {
		return false
	}
	exp, err := time.Parse(time.RFC3339, d.ExpiresAt)
	if err != nil {
		return false
	}
	return now.After(exp)
}

// ScheduleLabel — время отложенной публикации для владельца: местное, вида
// «17.12.2026 22:22»; пусто — публикация сразу.
func (d *Draft) ScheduleLabel() string {
	if d.ScheduleAt == nil {
		return ""
	}
	return d.ScheduleAt.Local().Format("02.01.2006 15:04")
}

// AddHistory дописывает событие (пары ключ, значение) в историю.
func (d *Draft) AddHistory(kv ...any) {
	m := omap.New()
	for i := 0; i+1 < len(kv); i += 2 {
		k, _ := kv[i].(string)
		m.Set(k, kv[i+1])
	}
	raw, _ := omap.Marshal(m)
	d.History = append(d.History, raw)
}

// HistoryEvents — события истории как map, для проверок.
func (d *Draft) HistoryEvents() []map[string]any {
	out := make([]map[string]any, 0, len(d.History))
	for _, h := range d.History {
		var m map[string]any
		if json.Unmarshal(h, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// NewID — id вида 0924-0750-85aa1f: дата, время UTC и случайный хвост
// (3 байта: при сотнях черновиков в минуту совпадение почти исключено, а
// Create и FreshID исключают его совсем).
func NewID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("0102-1504") + "-" + hex.EncodeToString(b)
}

// CreateOpts — параметры нового черновика.
type CreateOpts struct {
	ID      string
	Chat    string
	Text    string
	ReplyTo *int64
	TTLMin  int
	Note    string
	Fmt     string
	Files   []FileSnap
	// SendAt != nil — автоотправка: черновик сразу scheduled
	SendAt *time.Time
	// ScheduleAt — время публикации нативного отложенного сообщения Telegram
	ScheduleAt *time.Time
	// Origin — кто создал: "" — местный агент, "agent:<имя>" — агент из контейнера
	Origin string
	// Topic, TopicTitle — тема форума (0 — не форум)
	Topic      int
	TopicTitle string
	// EditOf, EditOld, EditPeer — правка отправленного сообщения (id, прежний текст и peer)
	EditOf   int64
	EditOld  string
	EditPeer int64
	// DeleteOf, DeleteOld, DeletePeer — удаление отправленного сообщения (id, снимок и стабильный peer_id)
	DeleteOf   int64
	DeleteOld  string
	DeletePeer int64
	// Poll — опрос вместо текста
	Poll *PollSpec
	// Vote — голос в опросе вместо сообщения
	Vote *VoteSpec
	// Bot — действие в BotFather вместо сообщения
	Bot *BotSpec
	// Sticker — отправка стикера "<pack>/<document_id>" вместо текста и файлов
	Sticker string
	// Leave — выход из каналов и групп вместо сообщения
	Leave *LeaveSpec
}

// ApprovedBy — кем одобрен черновик (последнее событие approved).
// AgentName — имя агента из контейнера, создавшего черновик ("" — местный агент).
func (d *Draft) AgentName() string {
	name, ok := strings.CutPrefix(d.Origin, "agent:")
	if !ok {
		return ""
	}
	return name
}

func cmpOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (d *Draft) ApprovedBy() string {
	by := ""
	for _, h := range d.HistoryEvents() {
		if h["event"] == "approved" {
			by, _ = h["by"].(string)
		}
	}
	return by
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// EditText — владелец поправил текст ещё не решённого черновика.
func (o *Outbox) EditText(id, text, by string) (*Draft, error) {
	return o.Update(id, func(d *Draft) error {
		if d.Status != Pending && d.Status != Scheduled {
			return &BadState{fmt.Sprintf("Черновик %s в статусе '%s', править поздно", id, d.Status)}
		}
		d.Text = text
		d.AddHistory("event", "edited", "by", by, "at", audit.Now())
		return nil
	})
}
func (o *Outbox) Approve(id, by string) (*Draft, error) {
	return o.Update(id, func(d *Draft) error {
		// scheduled — владелец не стал ждать окна автоотправки: «Отправить сейчас».
		// Одобрение — в транзакции очереди, так что таймер его уже не подхватит.
		if d.Status != Pending && d.Status != Scheduled {
			return &BadState{fmt.Sprintf("Черновик %s в статусе '%s', подтвердить нельзя", id, d.Status)}
		}
		at := audit.Now()
		d.Status = Approved
		d.ApprovedAt = &at
		d.AddHistory("event", "approved", "by", by, "at", at)
		return nil
	})
}

// Cancel — отменить. Черновик, который сейчас отправляют (живой захват),
// не отменяется: ErrSending.
func (o *Outbox) Cancel(id, by string) (*Draft, error) {
	return o.updateIdle(id, func(d *Draft) error {
		if d.Status == Sent || d.Status == Cancelled {
			return &BadState{fmt.Sprintf("Черновик %s уже в статусе '%s'", id, d.Status)}
		}
		if d.Status == Approved && d.ApprovedBy() == "auto_send" {
			// окно отмены закрылось, отправка уже идёт — «отменено» было бы враньём
			return &BadState{fmt.Sprintf("Поздно: окно отмены закрылось, черновик %s уже отправляется.", id)}
		}
		d.Status = Cancelled
		d.dueCard(time.Now())
		d.AddHistory("event", "cancelled", "by", by, "at", audit.Now())
		return nil
	})
}

// AttachCard — номер карточки черновика. Пришёл, когда статус уже
// окончательный (карточку слали дольше окна автоотправки, черновик успел
// уйти или протухнуть), — итог ждёт показа (CardDue): тот, кто менял
// статус, карточки ещё не знал.
func (o *Outbox) AttachCard(id string, messageID int64) (*Draft, error) {
	return o.Update(id, func(d *Draft) error {
		d.BotMessageID = &messageID
		if (d.Status == Sent || d.Status == Cancelled || d.Status == Expired) && !d.CardDue {
			d.dueCard(time.Now())
		}
		return nil
	})
}

// MarkSendError — записать сбой отправки; maybeSent — эта попытка могла дойти
// целиком или частью (Draft.MaybeSent).
func (o *Outbox) MarkSendError(id, msg string, maybeSent ...bool) (*Draft, error) {
	return o.Update(id, func(d *Draft) error {
		short := truncate(msg, 500)
		d.SendError = &short
		if len(maybeSent) > 0 && maybeSent[0] {
			d.MaybeSent = true
		}
		d.AddHistory("event", "send_failed", "at", audit.Now(), "error", truncate(msg, 300))
		return nil
	})
}

// CardShownIf — показан окончательный итог черновика в статусе status, чей
// CardDue поставлен в dueAt: снять отметку, только если она всё та же (в
// той же транзакции). Статус с тех пор сменился — новый итог ещё ждёт.
func (o *Outbox) CardShownIf(id, status, dueAt string) error {
	_, err := o.Update(id, func(d *Draft) error {
		if d.CardDue && d.Status == status && d.CardDueAt == dueAt {
			d.CardDue, d.CardDueAt = false, ""
		}
		return nil
	})
	return err
}

// dueCard — статус стал окончательным: итог ждёт показа в карточке (если
// карточка есть).
func (d *Draft) dueCard(now time.Time) {
	if d.BotMessageID != nil && *d.BotMessageID != 0 {
		d.CardDue, d.CardDueAt = true, now.Format(time.RFC3339)
	}
}

// HasScheduledPending — остались ли у черновика ещё не перепривязанные id
// очереди отложенных (включая случай после отката на старую сборку, когда
// старая сборка сбросила Scheduled, но в FileScheduled остались true).
func (d *Draft) HasScheduledPending() bool {
	if d.Scheduled {
		return true
	}
	for _, p := range d.FileScheduled {
		if p {
			return true
		}
	}
	return false
}

// HasMessageID — относится ли msgID к отправленным сообщениям этого черновика
// (основное MessageID или одно из вложений FileMessageIDs).
func (d *Draft) HasMessageID(msgID int64) bool {
	if msgID <= 0 {
		return false
	}
	if d.MessageID != nil && *d.MessageID == msgID {
		return true
	}
	for _, id := range d.FileMessageIDs {
		if id == msgID {
			return true
		}
	}
	return false
}

func dedupPositiveIDs(ids []int64) []int64 {
	var out []int64
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// SentMeta — дополнительные сведения об отправке (стабильный peer, флаг
// отложенной доставки и id сообщений вложений), сохраняются вместе с MarkSent.
// FileScheduled — какие из FileMessageIDs стоят в отложенных, если не все как
// Scheduled (Telegram отложил текст, а файл впритык к сроку опубликовал сразу).
type SentMeta struct {
	PeerID         int64
	Scheduled      bool
	FileMessageIDs []int64
	FileScheduled  []bool
}

func (o *Outbox) MarkSent(id string, messageID int64, at string, meta ...SentMeta) (*Draft, error) {
	var sm SentMeta
	if len(meta) > 0 {
		sm = meta[0]
	}
	fileIDs := dedupPositiveIDs(sm.FileMessageIDs)
	return o.Update(id, func(d *Draft) error {
		d.Status = Sent
		d.SendError = nil
		d.MaybeSent = false
		d.SentAt = &at
		d.MessageID = &messageID
		d.FileMessageIDs = fileIDs
		if sm.PeerID != 0 {
			d.PeerID = sm.PeerID
		}
		d.Scheduled = sm.Scheduled
		d.MainScheduled = false
		d.FileScheduled = nil
		files := sm.FileScheduled
		if len(files) != len(fileIDs) { // не сказано отдельно — как у всего черновика
			files = slices.Repeat([]bool{sm.Scheduled}, len(fileIDs))
		}
		if sm.Scheduled && len(fileIDs) > 0 || slices.Contains(files, true) {
			d.Scheduled = true
			d.MainScheduled = sm.Scheduled && messageID > 0
			d.FileScheduled = slices.Clone(files)
		}
		d.CardDue, d.CardDueAt = false, ""
		d.dueCard(time.Now())
		d.AddHistory("event", "sent", "at", at, "message_id", messageID)
		return nil
	})
}

// SetRepairedMessageID — дописать потерянный message_id отправленному черновику.
// heuristic == true означает эвристический подбор по истории (не подтверждённый ответ Telegram).
func (o *Outbox) SetRepairedMessageID(id string, messageID int64, heuristic bool) (*Draft, error) {
	return o.Update(id, func(d *Draft) error {
		d.MessageID = &messageID
		if heuristic {
			d.Repaired = true
		}
		d.AddHistory("event", "message_id_repaired", "at", audit.Now(), "message_id", messageID)
		return nil
	})
}

// Relink — черновик, у которого id из очереди отложенных заменён на
// реальный id доставленного сообщения.
type Relink struct {
	ID             string
	Queue, Real    int64
	FilePairs      [][2]int64
	StillScheduled bool
}

func draftPendingSlots(d *Draft) (mainPending bool, filePending []bool) {
	mainPending = d.Scheduled && (d.MainScheduled || len(d.FileScheduled) == 0)
	if len(d.FileMessageIDs) == 0 {
		return mainPending, nil
	}
	filePending = make([]bool, len(d.FileMessageIDs))
	if len(d.FileScheduled) > 0 {
		copy(filePending, d.FileScheduled)
		return mainPending, filePending
	}
	if d.Scheduled {
		for i := range filePending {
			filePending[i] = true
		}
	}
	return mainPending, filePending
}

func hasAnyScheduledMatch(d *Draft, byQueue map[int64]int64) bool {
	mainPending, filePending := draftPendingSlots(d)
	if mainPending && d.MessageID != nil {
		if _, ok := byQueue[*d.MessageID]; ok {
			return true
		}
	}
	for i, fid := range d.FileMessageIDs {
		if i < len(filePending) && filePending[i] {
			if _, ok := byQueue[fid]; ok {
				return true
			}
		}
	}
	return false
}

// RelinkScheduled — отложенная отправка ушла (updateDeleteScheduledMessages):
// peerID чата и пары «id очереди → реальный id». Черновикам sent с незакрытыми
// отложенными слотами, совпавшим PeerID и id очереди в MessageID / FileMessageIDs
// ставит реальные id и сбрасывает Scheduled, когда перепривязаны все слоты черновика.
// Обычные (не отложенные) черновики и черновики других чатов не трогаются.
func (o *Outbox) RelinkScheduled(peerID int64, pairs [][2]int64) ([]Relink, error) {
	if peerID == 0 {
		return nil, nil
	}
	byQueue := map[int64]int64{}
	for _, p := range pairs {
		byQueue[p[0]] = p[1]
	}
	if len(byQueue) == 0 {
		return nil, nil
	}
	sent, err := o.List(Sent)
	if err != nil {
		return nil, err
	}
	var out []Relink
	for _, d := range sent {
		if !d.HasScheduledPending() || d.PeerID != peerID || d.MessageID == nil {
			continue
		}
		if !hasAnyScheduledMatch(d, byQueue) {
			continue
		}
		var rel Relink
		var changed bool
		if _, err := o.Update(d.ID, func(d *Draft) error {
			if !d.HasScheduledPending() || d.PeerID != peerID || d.MessageID == nil {
				return nil // уже перепривязан или сменился, пока шли — не трогаем
			}
			mainPending, filePending := draftPendingSlots(d)
			var mainQueue, mainReal int64
			if mainPending {
				if real, ok := byQueue[*d.MessageID]; ok {
					mainQueue, mainReal = *d.MessageID, real
					d.MessageID = &real
					mainPending = false
				}
			}
			var filePairs [][2]int64
			for i, fid := range d.FileMessageIDs {
				if i < len(filePending) && filePending[i] {
					if real, ok := byQueue[fid]; ok {
						d.FileMessageIDs[i] = real
						filePairs = append(filePairs, [2]int64{fid, real})
						filePending[i] = false
					}
				}
			}
			if mainReal == 0 && len(filePairs) == 0 {
				return nil
			}
			anyFilePending := false
			for _, p := range filePending {
				if p {
					anyFilePending = true
					break
				}
			}
			if !mainPending && !anyFilePending {
				d.Scheduled = false
				d.MainScheduled = false
				d.FileScheduled = nil
			} else {
				d.Scheduled = true
				d.MainScheduled = mainPending
				if len(filePending) > 0 {
					d.FileScheduled = filePending
				} else {
					d.FileScheduled = nil
				}
			}
			if mainReal != 0 {
				d.AddHistory("event", "scheduled_sent", "at", audit.Now(), "queue_id", mainQueue, "message_id", mainReal)
			} else if len(filePairs) > 0 {
				d.AddHistory("event", "scheduled_sent", "at", audit.Now(), "queue_id", filePairs[0][0], "message_id", filePairs[0][1])
			}
			rel = Relink{ID: d.ID, Queue: mainQueue, Real: mainReal, FilePairs: filePairs, StillScheduled: d.HasScheduledPending()}
			changed = true
			return nil
		}); err != nil {
			var nf *NotFound
			if errors.As(err, &nf) {
				continue // убрали, пока шли
			}
			return out, err
		}
		if changed {
			out = append(out, rel)
		}
	}
	return out, nil
}
