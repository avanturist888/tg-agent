package tgc

import (
	"context"
	"fmt"
	"math"
	"mime"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"tgagent/internal/audit"
	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/richtext"
)

// Batch — сообщения вместе с авторами из одного ответа Telegram.
type Batch struct {
	Messages []tg.MessageClass
	Users    map[int64]*tg.User
	Chats    map[int64]tg.ChatClass
	// Forum и Topics заполняет FillTopics: чат с темами и названия тем
	Forum  bool
	Topics map[int]string
}

func (c *Conn) unpack(res tg.MessagesMessagesClass) *Batch {
	b := &Batch{Users: map[int64]*tg.User{}, Chats: map[int64]tg.ChatClass{}}
	var users []tg.UserClass
	var chats []tg.ChatClass
	switch r := res.(type) {
	case *tg.MessagesMessages:
		b.Messages, users, chats = r.Messages, r.Users, r.Chats
	case *tg.MessagesMessagesSlice:
		b.Messages, users, chats = r.Messages, r.Users, r.Chats
	case *tg.MessagesChannelMessages:
		b.Messages, users, chats = r.Messages, r.Users, r.Chats
	}
	c.Peers.Remember(users, chats)
	rememberForum(chats)
	for _, u := range users {
		if user, ok := u.(*tg.User); ok {
			b.Users[user.ID] = user
		}
	}
	for _, ch := range chats {
		b.Chats[ch.GetID()] = ch
	}
	return b
}

// History — сообщения чата (новые сверху, как отдаёт Telegram).
// beforeID — только старше этого id, afterID — только новее; topic > 0 —
// только эта тема форума (General — по общей ленте с отбором).
func (c *Conn) History(ctx context.Context, t Target, limit, beforeID, afterID int, search string, topic int) (*Batch, error) {
	return c.HistorySince(ctx, t, limit, beforeID, afterID, search, topic, time.Time{})
}

// HistorySince enforces the time boundary while collecting pages, so rejected
// messages neither consume the limit nor hide subsequent matching messages.
// The IDBefore optimization alone does not enforce dates in the returned data.
func (c *Conn) HistorySince(ctx context.Context, t Target, limit, beforeID, afterID int, search string, topic int, since time.Time) (*Batch, error) {
	all := &Batch{Users: map[int64]*tg.User{}, Chats: map[int64]tg.ChatClass{}}
	offset := beforeID
	pages := 0
	for len(all.Messages) < limit {
		pages++
		if topic == GeneralTopic && pages > 30 {
			break // General отбираем из общей ленты — не листаем её бесконечно
		}
		want := min(100, limit-len(all.Messages))
		var (
			res tg.MessagesMessagesClass
			err error
		)
		if topic == GeneralTopic {
			want = 100
		}
		switch {
		case search != "":
			req := &tg.MessagesSearchRequest{
				Peer: t.Input, Q: search, Filter: &tg.InputMessagesFilterEmpty{},
				OffsetID: offset, Limit: want, MinID: afterID,
			}
			if topic > GeneralTopic {
				req.TopMsgID = topic
			}
			res, err = c.API.MessagesSearch(ctx, req)
		case topic > GeneralTopic:
			res, err = c.API.MessagesGetReplies(ctx, &tg.MessagesGetRepliesRequest{
				Peer: t.Input, MsgID: topic, OffsetID: offset, Limit: want, MinID: afterID,
			})
		default:
			res, err = c.API.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
				Peer: t.Input, OffsetID: offset, Limit: want, MinID: afterID,
			})
		}
		if err != nil {
			return nil, err
		}
		b := c.unpack(res)
		for k, v := range b.Users {
			all.Users[k] = v
		}
		for k, v := range b.Chats {
			all.Chats[k] = v
		}
		got := 0
		for _, m := range b.Messages {
			if _, empty := m.(*tg.MessageEmpty); empty {
				continue
			}
			if afterID > 0 && m.GetID() <= afterID {
				continue
			}
			got++
			offset = m.GetID()
			if topic == GeneralTopic && TopicOf(m, true) != GeneralTopic {
				continue
			}
			if !since.IsZero() {
				date := messageDate(m)
				if date <= 0 || time.Unix(int64(date), 0).Before(since) {
					continue
				}
			}
			if len(all.Messages) < limit {
				all.Messages = append(all.Messages, m)
			}
		}
		if got == 0 || len(b.Messages) < want {
			break
		}
	}
	if err := c.completeRich(ctx, t, all); err != nil {
		return nil, err
	}
	c.Peers.Save()
	return all, nil
}

// HistoryAround — сообщения чата около date (unix-время): limit до неё и
// несколько после, новые сверху. Сверху запас нужен и сам по себе: с одним
// offset_date Telegram не отдаёт самое новое сообщение чата.
func (c *Conn) HistoryAround(ctx context.Context, t Target, date, limit int) (*Batch, error) {
	const after = 10
	res, err := c.API.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer: t.Input, OffsetDate: date, AddOffset: -after, Limit: limit + after,
	})
	if err != nil {
		return nil, err
	}
	b := c.unpack(res)
	if err := c.completeRich(ctx, t, b); err != nil {
		return nil, err
	}
	c.Peers.Save()
	return b, nil
}

// Message — одно сообщение по id (nil — нет такого).
func (c *Conn) Message(ctx context.Context, t Target, id int) (tg.MessageClass, *Batch, error) {
	b, err := c.Messages(ctx, t, []int{id})
	if err != nil {
		return nil, nil, err
	}
	if len(b.Messages) == 0 {
		return nil, b, nil
	}
	return b.Messages[0], b, nil
}

// MaxByID — сколько сообщений Telegram отдаёт по id за один запрос.
const MaxByID = 100

// Messages — сообщения чата по id (удалённые и чужие пропускаются), в
// порядке запроса.
func (c *Conn) Messages(ctx context.Context, t Target, ids []int) (*Batch, error) {
	all := &Batch{Users: map[int64]*tg.User{}, Chats: map[int64]tg.ChatClass{}}
	for start := 0; start < len(ids); start += MaxByID {
		part := ids[start:min(start+MaxByID, len(ids))]
		input := make([]tg.InputMessageClass, len(part))
		for i, id := range part {
			input[i] = &tg.InputMessageID{ID: id}
		}
		var (
			res tg.MessagesMessagesClass
			err error
		)
		if ch, ok := t.Input.(*tg.InputPeerChannel); ok {
			res, err = c.API.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash}, ID: input,
			})
		} else {
			res, err = c.API.MessagesGetMessages(ctx, input)
		}
		if err != nil {
			return nil, err
		}
		b := c.unpack(res)
		for k, v := range b.Users {
			all.Users[k] = v
		}
		for k, v := range b.Chats {
			all.Chats[k] = v
		}
		byID := map[int]tg.MessageClass{}
		for _, m := range b.Messages {
			if _, empty := m.(*tg.MessageEmpty); empty {
				continue
			}
			// messages.getMessages ищет по всем личкам и группам сразу —
			// чужое сообщение с тем же номером отдавать нельзя
			if !belongs(m, t) {
				continue
			}
			byID[m.GetID()] = m
		}
		for _, id := range part {
			if m, ok := byID[id]; ok {
				all.Messages = append(all.Messages, m)
			}
		}
	}
	if err := c.completeRich(ctx, t, all); err != nil {
		return nil, err
	}
	c.Peers.Save()
	return all, nil
}

// belongs — сообщение из этого чата.
func belongs(m tg.MessageClass, t Target) bool {
	var peer tg.PeerClass
	switch v := m.(type) {
	case *tg.Message:
		peer = v.PeerID
	case *tg.MessageService:
		peer = v.PeerID
	default:
		return false
	}
	if t.Kind == "self" {
		p, ok := peer.(*tg.PeerUser)
		return ok && p.UserID == t.ID
	}
	return peerKey(peer) == peerKey(PeerOfTarget(t))
}

// ── разбор медиа ──────────────────────────────────────────────────────────

func webpageOf(m *tg.Message) *tg.WebPage {
	if media, ok := m.Media.(*tg.MessageMediaWebPage); ok {
		if wp, ok := media.Webpage.(*tg.WebPage); ok {
			return wp
		}
	}
	return nil
}

// PhotoOf — фото сообщения (и у превью ссылки тоже).
func PhotoOf(m *tg.Message) *tg.Photo {
	if media, ok := m.Media.(*tg.MessageMediaPhoto); ok {
		if p, ok := media.Photo.(*tg.Photo); ok {
			return p
		}
		return nil
	}
	if wp := webpageOf(m); wp != nil {
		if p, ok := wp.Photo.(*tg.Photo); ok {
			return p
		}
	}
	return nil
}

// DocumentOf — документ сообщения (и у превью ссылки тоже).
func DocumentOf(m *tg.Message) *tg.Document {
	if media, ok := m.Media.(*tg.MessageMediaDocument); ok {
		if d, ok := media.Document.(*tg.Document); ok {
			return d
		}
		return nil
	}
	if wp := webpageOf(m); wp != nil {
		if d, ok := wp.Document.(*tg.Document); ok {
			return d
		}
	}
	return nil
}

func audioAttr(d *tg.Document) *tg.DocumentAttributeAudio {
	for _, a := range d.Attributes {
		if v, ok := a.(*tg.DocumentAttributeAudio); ok {
			return v
		}
	}
	return nil
}

func videoAttr(d *tg.Document) *tg.DocumentAttributeVideo {
	for _, a := range d.Attributes {
		if v, ok := a.(*tg.DocumentAttributeVideo); ok {
			return v
		}
	}
	return nil
}

func hasAttr[T any](d *tg.Document) bool {
	for _, a := range d.Attributes {
		if _, ok := a.(T); ok {
			return true
		}
	}
	return false
}

func fileName(d *tg.Document) string {
	for _, a := range d.Attributes {
		if v, ok := a.(*tg.DocumentAttributeFilename); ok {
			return v.FileName
		}
	}
	return ""
}

func IsVoice(m *tg.Message) bool {
	d := DocumentOf(m)
	if d == nil {
		return false
	}
	a := audioAttr(d)
	return a != nil && a.Voice
}

func IsVideoNote(m *tg.Message) bool {
	d := DocumentOf(m)
	if d == nil {
		return false
	}
	v := videoAttr(d)
	return v != nil && v.RoundMessage
}

func isVideo(d *tg.Document) bool   { return d != nil && videoAttr(d) != nil }
func isSticker(d *tg.Document) bool { return d != nil && hasAttr[*tg.DocumentAttributeSticker](d) }
func isGIF(d *tg.Document) bool     { return d != nil && hasAttr[*tg.DocumentAttributeAnimated](d) }
func isAudio(d *tg.Document) bool {
	if d == nil {
		return false
	}
	a := audioAttr(d)
	return a != nil && !a.Voice
}

// MediaLabel — короткая пометка о вложении для агента.
func MediaLabel(m *tg.Message) string {
	doc := DocumentOf(m)
	switch {
	case PhotoOf(m) != nil:
		return "photo"
	case IsVoice(m):
		return "voice"
	case IsVideoNote(m):
		return "video_note"
	case isVideo(doc):
		return "video"
	case isAudio(doc):
		return "audio"
	case isSticker(doc):
		return "sticker"
	}
	if _, ok := m.Media.(*tg.MessageMediaPoll); ok {
		return "poll"
	}
	if WidgetOf(m) != nil {
		return "widget"
	}
	if _, ok := m.Media.(*tg.MessageMediaToDo); ok {
		return "todo"
	}
	if _, ok := m.Media.(*tg.MessageMediaContact); ok {
		return "contact"
	}
	if doc != nil {
		if name := fileName(doc); name != "" {
			return "file:" + name
		}
		return "document"
	}
	if _, ok := m.Media.(*tg.MessageMediaWebPage); ok {
		return "link_preview"
	}
	if m.Media != nil {
		if _, empty := m.Media.(*tg.MessageMediaEmpty); !empty {
			return typeName(m.Media)
		}
	}
	return ""
}

func typeName(v any) string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Name()
}

// FileInfo — файл сообщения: фото или документ.
type FileInfo struct {
	Name     string // "" — нет имени
	Size     int64
	MIME     string
	Ext      string
	Duration *float64
}

var extByMIME = map[string]string{
	"audio/ogg": ".oga", "video/mp4": ".mp4", "image/jpeg": ".jpg", "image/png": ".png",
	"image/webp": ".webp", "audio/mpeg": ".mp3", "application/pdf": ".pdf", "image/gif": ".gif",
	"video/quicktime": ".mov", "audio/mp4": ".m4a", "application/x-tgsticker": ".tgs", "video/webm": ".webm",
}

func extFor(name, mimeType string) string {
	if ext := filepath.Ext(name); ext != "" {
		return ext
	}
	if ext, ok := extByMIME[mimeType]; ok {
		return ext
	}
	if exts, _ := mime.ExtensionsByType(mimeType); len(exts) > 0 {
		return exts[0]
	}
	return ""
}

func photoSize(p *tg.Photo) int64 {
	var best int64
	for _, s := range p.Sizes {
		switch v := s.(type) {
		case *tg.PhotoSize:
			best = max(best, int64(v.Size))
		case *tg.PhotoSizeProgressive:
			for _, n := range v.Sizes {
				best = max(best, int64(n))
			}
		case *tg.PhotoCachedSize:
			best = max(best, int64(len(v.Bytes)))
		}
	}
	return best
}

// File — описание файла сообщения; nil — файла нет.
func File(m *tg.Message) *FileInfo {
	if p := PhotoOf(m); p != nil {
		return &FileInfo{Size: photoSize(p), MIME: "image/jpeg", Ext: ".jpg"}
	}
	d := DocumentOf(m)
	if d == nil {
		return nil
	}
	f := &FileInfo{Name: fileName(d), Size: d.Size, MIME: d.MimeType}
	f.Ext = extFor(f.Name, f.MIME)
	if a := audioAttr(d); a != nil {
		v := float64(a.Duration)
		f.Duration = &v
	} else if v := videoAttr(d); v != nil {
		dur := v.Duration
		f.Duration = &dur
	}
	return f
}

// ── сообщение → JSON для агента ─────────────────────────────────────────

func isoTime(unix int) string {
	return audit.FormatTime(time.Unix(int64(unix), 0))
}

func person(id int64, b *Batch, kind string) *omap.Map {
	switch kind {
	case "user":
		if u, ok := b.Users[id]; ok {
			name := strings.TrimSpace(strings.Join(nonEmpty(u.FirstName, u.LastName), " "))
			if name == "" {
				name = "?"
			}
			var username any
			if u.Username != "" {
				username = u.Username
			}
			return omap.New().Set("id", u.ID).Set("name", name).Set("username", username).Set("bot", u.Bot)
		}
	case "chat", "channel":
		if ch, ok := b.Chats[id]; ok {
			title, username := chatTitle(ch)
			var un any
			if username != "" {
				un = username
			}
			if title == "" {
				title = "?"
			}
			return omap.New().Set("id", id).Set("name", title).Set("username", un).Set("bot", false)
		}
	}
	return nil
}

func chatTitle(ch tg.ChatClass) (title, username string) {
	switch v := ch.(type) {
	case *tg.Chat:
		return v.Title, ""
	case *tg.Channel:
		if v.Username == "" {
			// у канала могут быть только коллекционные имена (Fragment)
			for _, u := range v.Usernames {
				if u.Active {
					return v.Title, u.Username
				}
			}
		}
		return v.Title, v.Username
	case *tg.ChatForbidden:
		return v.Title, ""
	case *tg.ChannelForbidden:
		return v.Title, ""
	}
	return "", ""
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func senderOf(m tg.MessageClass, peerID tg.PeerClass, fromID tg.PeerClass, out bool, selfID int64) (int64, string) {
	p := fromID
	if p == nil {
		if out && selfID != 0 {
			return selfID, "user"
		}
		p = peerID
	}
	switch v := p.(type) {
	case *tg.PeerUser:
		return v.UserID, "user"
	case *tg.PeerChat:
		return v.ChatID, "chat"
	case *tg.PeerChannel:
		return v.ChannelID, "channel"
	}
	return 0, ""
}

func reactionLabel(r tg.ReactionClass) string {
	switch v := r.(type) {
	case *tg.ReactionEmoji:
		return v.Emoticon
	case *tg.ReactionCustomEmoji:
		return "custom:" + strconv.FormatInt(v.DocumentID, 10)
	case *tg.ReactionPaid:
		return "⭐"
	}
	return typeName(r)
}

// Reactions — реакции сообщения для агента (nil — нет).
func Reactions(m *tg.Message) []*omap.Map {
	rs, ok := m.GetReactions()
	if !ok || len(rs.Results) == 0 {
		return nil
	}
	out := make([]*omap.Map, 0, len(rs.Results))
	for _, r := range rs.Results {
		_, mine := r.GetChosenOrder()
		out = append(out, omap.New().Set("emoji", reactionLabel(r.Reaction)).Set("count", r.Count).Set("mine", mine))
	}
	return out
}

// Serialize — сообщение в том виде, как его видит агент; спойлеры скрыты.
func (c *Conn) Serialize(m tg.MessageClass, b *Batch) *omap.Map {
	return c.SerializeWithSpoilers(m, b, nil)
}

// SerializeWithSpoilers — Serialize; спойлеры открыты у сообщений, для
// которых allow вернула true (владелец открыл их кнопкой), у остальных —
// маска, а медиа под спойлером только помечено (spoiler_hidden,
// media_spoiler). allow == nil — скрыто всё.
func (c *Conn) SerializeWithSpoilers(m tg.MessageClass, b *Batch, allow SpoilerAllow) *omap.Map {
	if !HasSpoilers(m) {
		return c.serialize(m, b, false)
	}
	v := asMessage(m)
	media := MediaHiddenBySpoiler(v)
	if allow != nil && allow(m) {
		out := c.serialize(m, b, false)
		if media {
			out.Set("media_spoiler", true)
		}
		return out.Set("spoiler_revealed", true)
	}
	if sv, ok := m.(*tg.MessageService); ok {
		// пункты, добавленные в чеклист, — с масками (и текст, и сущности)
		return c.serialize(hideService(sv), b, true).Set("spoiler_hidden", true)
	}
	if v == nil {
		return c.serialize(m, b, false)
	}
	out := c.serialize(hideSpoilers(v), b, true)
	if masked, ranges, kept := maskSpoilers(v.Message, v.Entities, SpoilerMask); len(ranges) > 0 {
		out.Set("text", applyTextURLs(masked, kept))
	}
	if media {
		out.Set("media_spoiler", true)
		if f, ok := out.Get("file"); ok {
			if fm, ok := f.(*omap.Map); ok {
				fm.Set("name", nil)
			}
		}
		if label, _ := out.Get("media"); label != nil && strings.HasPrefix(fmt.Sprint(label), "file:") {
			out.Set("media", "document") // имя файла — тоже под спойлером
		}
		out.Delete("sticker")
	}
	return out.Set("spoiler_hidden", true)
}

func (c *Conn) serialize(m tg.MessageClass, b *Batch, hide bool) *omap.Map {
	self := c.Peers.SelfID()
	switch v := m.(type) {
	case *tg.MessageService:
		sid, kind := senderOf(m, v.PeerID, v.FromID, v.Out, self)
		out := omap.New().Set("id", v.ID).Set("date", isoTime(v.Date)).Set("from", c.personOrStub(sid, kind, v.FromID, v.PeerID, b)).Set("text", "")
		if id := ReplyID(v); id != 0 {
			out.Set("reply_to", id)
		}
		out.Set("service_action", typeName(v.Action))
		if a, ok := v.Action.(*tg.MessageActionTopicCreate); ok {
			out.Set("text", a.Title)
		}
		setTodo(out, v)
		setTopic(out, m, b)
		return out
	case *tg.Message:
		sid, kind := senderOf(m, v.PeerID, v.FromID, v.Out, self)
		out := omap.New().Set("id", v.ID).Set("date", isoTime(v.Date)).Set("from", c.personOrStub(sid, kind, v.FromID, v.PeerID, b)).Set("text", applyTextURLs(v.Message, v.Entities))
		if rich, ok := v.GetRichMessage(); ok && v.Message == "" {
			// у rich-сообщения message пустой — текст собираем из блоков
			if hide {
				text, _ := richtext.ToMarkdownMasked(rich, SpoilerMask)
				out.Set("text", text)
			} else {
				out.Set("text", richtext.ToMarkdown(rich))
			}
			out.Set("rich", true)
			if rich.Part {
				out.Set("rich_partial", true)
			}
		}
		if v.Mentioned {
			out.Set("mentioned", true) // упомянули владельца аккаунта
		}
		if ms := mentionsOf(v, b, hide); ms != nil {
			out.Set("mentions", ms) // кого упомянули, в том числе людей без username
		}
		if ce := customEmojisOf(v, hide); ce != nil {
			out.Set("custom_emojis", ce)
		}
		if fwd := forwardedFrom(v, b); fwd != nil {
			out.Set("forwarded_from", fwd) // from — тот, кто переслал
		}
		if id := ReplyID(v); id != 0 {
			out.Set("reply_to", id)
		}
		setTopic(out, m, b)
		label := MediaLabel(v)
		if label != "" {
			out.Set("media", label)
		}
		if p := PollInfo(v); p != nil {
			out.Set("poll", p) // вопрос, варианты с голосами; кто голосовал — tg_poll_votes
		}
		if w := WidgetOf(v); w != nil {
			out.Set("widget", WidgetInfo(w)) // HTML-сообщение бота; сам HTML — tg_view_media
		}
		if mc, ok := v.Media.(*tg.MessageMediaContact); ok {
			out.Set("contact", contactInfo(mc, b))
		}
		setTodo(out, v)
		if f := File(v); f != nil && PhotoOf(v) == nil && !isSticker(DocumentOf(v)) {
			var name any
			if f.Name != "" {
				name = f.Name
			}
			out.Set("file", omap.New().Set("name", name).Set("size", f.Size).Set("mime_type", f.MIME))
		} else if doc := DocumentOf(v); doc != nil && isSticker(doc) {
			alt, _ := stickerAlt(doc)
			st := omap.New().Set("id", strconv.FormatInt(doc.ID, 10)).Set("emoji", alt).Set("format", stickerFormat(doc))
			out.Set("sticker", st)
		}
		if f := File(v); f != nil && f.Duration != nil && *f.Duration != 0 {
			switch label {
			case "voice", "video_note", "video", "audio":
				out.Set("duration", math.Round(*f.Duration*10)/10) // секунды
			}
		}
		if g, ok := v.GetGroupedID(); ok {
			out.Set("grouped_id", g) // одинаковый у всех фото одного альбома
		}
		if r := Reactions(v); r != nil {
			out.Set("reactions", r)
		}
		if e, ok := v.GetEditDate(); ok && e != 0 {
			out.Set("edited", isoTime(e))
		}
		return out
	}
	return omap.New().Set("id", m.GetID())
}

const maxVcardRunes = 2048

// contactInfo — поля присланного контакта Telegram (MessageMediaContact).
func contactInfo(c *tg.MessageMediaContact, b *Batch) *omap.Map {
	m := omap.New()
	if c.UserID != 0 {
		m.Set("user_id", c.UserID)
	}
	first, last := strings.TrimSpace(c.FirstName), strings.TrimSpace(c.LastName)
	if name := strings.Join(nonEmpty(first, last), " "); name != "" {
		m.Set("name", name)
	}
	if first != "" {
		m.Set("first_name", first)
	}
	if last != "" {
		m.Set("last_name", last)
	}
	if c.UserID != 0 && b != nil {
		if u, ok := b.Users[c.UserID]; ok && u.Username != "" {
			m.Set("username", "@"+u.Username)
		}
	}
	if phone := strings.TrimSpace(c.PhoneNumber); phone != "" {
		m.Set("phone_number", phone)
	}
	if vcard := strings.TrimSpace(c.Vcard); vcard != "" {
		if r := []rune(vcard); len(r) > maxVcardRunes {
			vcard = string(r[:maxVcardRunes]) + "…"
		}
		m.Set("vcard", vcard)
	}
	return m
}

// setTopic — у сообщения форума: в какой оно теме.
func setTopic(out *omap.Map, m tg.MessageClass, b *Batch) {
	if b == nil || !b.Forum {
		return
	}
	id := TopicOf(m, true)
	var title any
	if t, ok := b.Topics[id]; ok {
		title = t
	}
	out.Set("topic", omap.New().Set("id", id).Set("title", title))
}

func (c *Conn) personOrStub(id int64, kind string, fromID, peerID tg.PeerClass, b *Batch) *omap.Map {
	if p := person(id, b, kind); p != nil {
		return p
	}
	// удалённый аккаунт или канал без автора
	marked := id
	if fromID != nil {
		marked = MarkedPeerID(fromID)
	} else if peerID != nil && kind != "user" {
		marked = MarkedPeerID(peerID)
	}
	return omap.New().Set("id", marked).Set("name", "?").Set("username", nil).Set("bot", false)
}

// ── состояние чатов и список диалогов ────────────────────────────────────

// ChatStatus — непрочитанные и последнее сообщение по чатам белого списка.
func (c *Conn) ChatStatus(ctx context.Context, rules []config.ChatRule) (map[string]*omap.Map, error) {
	type item struct {
		alias string
		peer  tg.PeerClass
	}
	var wanted []item
	var peers []tg.InputDialogPeerClass
	var groups []config.ChatRule
	for _, r := range rules {
		if _, ok := r.Peer.(int64); ok && r.Via != "" {
			groups = append(groups, r) // сотни чатов: getPeerDialogs на них упирается в FLOOD_WAIT
			continue
		}
		t, err := c.Resolve(ctx, r)
		if err != nil {
			return nil, err
		}
		input := t.Input
		if t.Kind == "self" {
			input = &tg.InputPeerSelf{}
		}
		wanted = append(wanted, item{r.Alias, PeerOfTarget(t)})
		peers = append(peers, &tg.InputDialogPeer{Peer: input})
	}
	status := map[string]*omap.Map{}
	if len(groups) > 0 {
		page, err := c.dialogsFresh(ctx, 0)
		if err != nil {
			return nil, err
		}
		byID := dialogsByID(page)
		for _, r := range groups {
			d, ok := byID[r.Peer.(int64)]
			if !ok {
				continue
			}
			var at any
			preview := ""
			if m, ok := page.Messages[peerKey(d.Peer)+":"+strconv.Itoa(d.Top)]; ok {
				at = isoTime(messageDate(m))
				if msg, ok := m.(*tg.Message); ok {
					preview = chatPreview(msg)
				}
			}
			status[r.Alias] = omap.New().Set("unread", d.Unread).Set("read_inbox_max_id", d.ReadInboxMaxID).
				Set("unread_mentions", d.Mentions).Set("last_message_at", at).Set("last_message_preview", preview)
		}
	}
	if len(peers) == 0 {
		return status, nil
	}
	res, err := c.peerDialogs(ctx, peers)
	if err != nil {
		return nil, err
	}
	msgs := map[string]tg.MessageClass{}
	for _, m := range res.Messages {
		msgs[msgKey(m)] = m
	}
	for _, d := range res.Dialogs {
		dlg, ok := d.(*tg.Dialog)
		if !ok {
			continue
		}
		for _, w := range wanted {
			if peerKey(w.peer) != peerKey(dlg.Peer) {
				continue
			}
			var at any
			preview := ""
			if m, ok := msgs[peerKey(dlg.Peer)+":"+strconv.Itoa(dlg.TopMessage)]; ok {
				at = isoTime(messageDate(m))
				if msg, ok := m.(*tg.Message); ok {
					preview = chatPreview(msg)
				}
			}
			status[w.alias] = omap.New().Set("unread", dlg.UnreadCount).Set("read_inbox_max_id", dlg.ReadInboxMaxID).
				Set("unread_mentions", dlg.UnreadMentionsCount).Set("last_message_at", at).Set("last_message_preview", preview)
		}
	}
	c.Peers.Save()
	return status, nil
}

func dialogsByID(page *DialogPage) map[int64]Dialog {
	out := make(map[int64]Dialog, len(page.Dialogs))
	for _, d := range page.Dialogs {
		out[MarkedPeerID(d.Peer)] = d
	}
	return out
}

// GroupTops — id последнего сообщения чатов групп белого списка (по alias)
// из списка диалогов: getPeerDialogs на сотни каналов Telegram не даёт.
func (c *Conn) GroupTops(ctx context.Context, rules []config.ChatRule) (map[string]int, error) {
	page, err := c.dialogsFresh(ctx, 0)
	if err != nil {
		return nil, err
	}
	byID := dialogsByID(page)
	out := map[string]int{}
	for _, r := range rules {
		if id, ok := r.Peer.(int64); ok {
			if d, ok := byID[id]; ok {
				out[r.Alias] = d.Top
			}
		}
	}
	return out, nil
}

// peerDialogs — messages.getPeerDialogs частями: чатов из групп (папка,
// каналы) бывает больше, чем Telegram принимает за раз.
func (c *Conn) peerDialogs(ctx context.Context, peers []tg.InputDialogPeerClass) (*tg.MessagesPeerDialogs, error) {
	const chunk = 100
	all := &tg.MessagesPeerDialogs{}
	for start := 0; start < len(peers); start += chunk {
		var res *tg.MessagesPeerDialogs
		for attempt := 0; ; attempt++ {
			var err error
			res, err = c.API.MessagesGetPeerDialogs(ctx, peers[start:min(start+chunk, len(peers))])
			if err == nil {
				break
			}
			// сотни каналов — несколько запросов подряд: короткий FLOOD_WAIT пережидаем
			wait, flood := tgerr.AsFloodWait(err)
			if !flood || wait > 40*time.Second || attempt == 2 {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait + time.Second):
			}
		}
		c.Peers.Remember(res.Users, res.Chats)
		all.Dialogs = append(all.Dialogs, res.Dialogs...)
		all.Messages = append(all.Messages, res.Messages...)
		all.Users = append(all.Users, res.Users...)
		all.Chats = append(all.Chats, res.Chats...)
	}
	return all, nil
}

// IDBefore — id последнего сообщения чата раньше date (Unix); 0 — таких нет.
// По нему чтение «с такого-то времени» становится чтением после id.
func (c *Conn) IDBefore(ctx context.Context, t Target, date int) (int, error) {
	res, err := c.API.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: t.Input, OffsetDate: date, Limit: 1})
	if err != nil {
		return 0, err
	}
	b := c.unpack(res)
	for _, m := range b.Messages {
		if messageDate(m) < date {
			return m.GetID(), nil
		}
	}
	return 0, nil
}

// TopMessages — id последнего сообщения в каждом из чатов (для лент).
func (c *Conn) TopMessages(ctx context.Context, targets map[string]Target) (map[string]int, error) {
	var peers []tg.InputDialogPeerClass
	keys := map[string]string{}
	for alias, t := range targets {
		peers = append(peers, &tg.InputDialogPeer{Peer: t.Input})
		keys[peerKey(PeerOfTarget(t))] = alias
	}
	if len(peers) == 0 {
		return map[string]int{}, nil
	}
	res, err := c.peerDialogs(ctx, peers)
	if err != nil {
		return nil, err
	}
	top := map[string]int{}
	for _, d := range res.Dialogs {
		if dlg, ok := d.(*tg.Dialog); ok {
			if alias, ok := keys[peerKey(dlg.Peer)]; ok {
				top[alias] = dlg.TopMessage
			}
		}
	}
	return top, nil
}

// DialogRow — строка `tg dialogs`.
type DialogRow struct {
	ID             int64
	Title          string
	Username       string
	Kind           string
	Unread         int
	ReadInboxMaxID int
	Archived       bool
}

// ListDialogs — все диалоги аккаунта; только для человека, агенту не отдаётся.
func (c *Conn) ListDialogs(ctx context.Context, limit int) ([]DialogRow, error) {
	page, err := c.IterDialogs(ctx, limit)
	if err != nil {
		return nil, err
	}
	rows := make([]DialogRow, 0, len(page.Dialogs))
	for _, d := range page.Dialogs {
		rows = append(rows, dialogRow(d, page))
	}
	return rows, nil
}

// dialogRow — строка диалога: название, тип (user / bot / group / channel).
func dialogRow(d Dialog, page *DialogPage) DialogRow {
	row := DialogRow{ID: MarkedPeerID(d.Peer), Unread: d.Unread, ReadInboxMaxID: d.ReadInboxMaxID, Archived: d.FolderID != 0}
	switch p := d.Peer.(type) {
	case *tg.PeerUser:
		row.Kind = "user"
		if u, ok := page.Users[p.UserID]; ok {
			row.Title = strings.TrimSpace(strings.Join(nonEmpty(u.FirstName, u.LastName), " "))
			row.Username = u.Username
			if u.Bot {
				row.Kind = "bot"
			}
		}
	case *tg.PeerChat:
		row.Kind = "group"
		if ch, ok := page.Chats[p.ChatID]; ok {
			row.Title, _ = chatTitle(ch)
		}
	case *tg.PeerChannel:
		row.Kind = "group"
		if ch, ok := page.Chats[p.ChannelID]; ok {
			row.Title, row.Username = chatTitle(ch)
			if channel, ok := ch.(*tg.Channel); ok && channel.Broadcast {
				row.Kind = "channel"
			}
		}
	}
	return row
}

// chatPreview — начало последнего сообщения чата; спойлеры скрыты (открыть
// их можно только по согласию владельца — в tg_read_chat).
func chatPreview(m *tg.Message) string {
	text, _, _ := MaskTextSpoilers(m.Message, m.Entities)
	return truncateRunes(text, 160)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// RPCMessage — код ошибки Telegram (REACTION_INVALID и т.п.) или "".
func RPCMessage(err error) string {
	if e, ok := tgerr.As(err); ok {
		return e.Type
	}
	return ""
}

// MessageT — обычное сообщение (для проверок типа снаружи пакета).
type MessageT = tg.Message
