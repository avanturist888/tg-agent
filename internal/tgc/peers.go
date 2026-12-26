package tgc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"

	"tgagent/internal/config"
	"tgagent/internal/store"
)

// PeerCache — access_hash пользователей и каналов (таблицы peer_* в
// data/state.db).
//
// Без access_hash Telegram не даёт обратиться к пользователю или каналу по
// id. Кэш читается целиком при подключении, а Save пишет только то, что
// поменялось с прошлого раза (pending), — поверх записанного другими
// процессами, ничего у них не затирая.
type PeerCache struct {
	dir     string
	mu      sync.Mutex
	data    peerData
	pending peerData // изменения с прошлого Save
}

type peerData struct {
	Self      int64
	Users     map[int64]int64
	Channels  map[int64]int64
	Usernames map[string]string // username (lower) → "user:ID" / "channel:ID"
}

func newPeerData() peerData {
	return peerData{Users: map[int64]int64{}, Channels: map[int64]int64{}, Usernames: map[string]string{}}
}

// LoadPeers — кэш из базы профиля в dir ("" — только в памяти).
func LoadPeers(dir string) *PeerCache {
	c := &PeerCache{dir: dir, data: newPeerData(), pending: newPeerData()}
	if dir == "" {
		return c
	}
	db, err := store.Open(dir)
	if err != nil {
		return c
	}
	ctx := context.Background()
	q := db.Q()
	for table, m := range map[string]map[int64]int64{"peer_users": c.data.Users, "peer_channels": c.data.Channels} {
		rows, err := q.QueryContext(ctx, "SELECT id, access_hash FROM "+table)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id, h int64
			if rows.Scan(&id, &h) == nil {
				m[id] = h
			}
		}
		rows.Close()
	}
	if rows, err := q.QueryContext(ctx, "SELECT name, ref FROM peer_usernames"); err == nil {
		for rows.Next() {
			var name, ref string
			if rows.Scan(&name, &ref) == nil {
				c.data.Usernames[name] = ref
			}
		}
		rows.Close()
	}
	_, _ = store.GetKV(ctx, q, store.KeyPeersSelf, &c.data.Self)
	return c
}

// Save пишет в базу то, что поменялось с прошлого раза.
func (c *PeerCache) Save() {
	c.mu.Lock()
	p := c.pending
	if c.dir == "" || (p.Self == 0 && len(p.Users) == 0 && len(p.Channels) == 0 && len(p.Usernames) == 0) {
		c.mu.Unlock()
		return
	}
	c.pending = newPeerData()
	c.mu.Unlock()
	db, err := store.Open(c.dir)
	if err == nil {
		ctx := context.Background()
		err = db.Write(ctx, func(tx *sql.Tx) error {
			for table, m := range map[string]map[int64]int64{"peer_users": p.Users, "peer_channels": p.Channels} {
				for id, h := range m {
					if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+`(id, access_hash) VALUES(?, ?)
						ON CONFLICT(id) DO UPDATE SET access_hash = excluded.access_hash`, id, h); err != nil {
						return err
					}
				}
			}
			for name, ref := range p.Usernames {
				if _, err := tx.ExecContext(ctx, `INSERT INTO peer_usernames(name, ref) VALUES(?, ?)
					ON CONFLICT(name) DO UPDATE SET ref = excluded.ref`, name, ref); err != nil {
					return err
				}
			}
			if p.Self != 0 {
				return store.PutKV(ctx, tx, store.KeyPeersSelf, p.Self)
			}
			return nil
		})
	}
	if err != nil {
		// не записалось — вернуть в очередь, запишется со следующим Save
		c.mu.Lock()
		for id, h := range p.Users {
			if _, newer := c.pending.Users[id]; !newer {
				c.pending.Users[id] = h
			}
		}
		for id, h := range p.Channels {
			if _, newer := c.pending.Channels[id]; !newer {
				c.pending.Channels[id] = h
			}
		}
		for n, ref := range p.Usernames {
			if _, newer := c.pending.Usernames[n]; !newer {
				c.pending.Usernames[n] = ref
			}
		}
		if c.pending.Self == 0 {
			c.pending.Self = p.Self
		}
		c.mu.Unlock()
	}
}

// Remember — запомнить пользователей и чаты из любого ответа Telegram.
func (c *PeerCache) Remember(users []tg.UserClass, chats []tg.ChatClass) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, u := range users {
		user, ok := u.(*tg.User)
		if !ok {
			continue
		}
		if hash, ok := user.GetAccessHash(); ok && !user.Min {
			if c.data.Users[user.ID] != hash {
				c.data.Users[user.ID], c.pending.Users[user.ID] = hash, hash
			}
		}
		if user.Self && c.data.Self != user.ID {
			c.data.Self, c.pending.Self = user.ID, user.ID
		}
		if name, ok := user.GetUsername(); ok && name != "" {
			c.setUsername(name, "user:"+strconv.FormatInt(user.ID, 10))
		}
	}
	for _, ch := range chats {
		channel, ok := ch.(*tg.Channel)
		if !ok {
			continue
		}
		if hash, ok := channel.GetAccessHash(); ok && !channel.Min {
			if c.data.Channels[channel.ID] != hash {
				c.data.Channels[channel.ID], c.pending.Channels[channel.ID] = hash, hash
			}
		}
		if name, ok := channel.GetUsername(); ok && name != "" {
			c.setUsername(name, "channel:"+strconv.FormatInt(channel.ID, 10))
		}
	}
}

func (c *PeerCache) setUsername(name, ref string) {
	key := strings.ToLower(name)
	if c.data.Usernames[key] != ref {
		c.data.Usernames[key], c.pending.Usernames[key] = ref, ref
	}
}

// RememberEntities — то же для сущностей из апдейта.
func (c *PeerCache) RememberEntities(e tg.Entities) {
	users := make([]tg.UserClass, 0, len(e.Users))
	for _, u := range e.Users {
		users = append(users, u)
	}
	chats := make([]tg.ChatClass, 0, len(e.Channels))
	for _, ch := range e.Channels {
		chats = append(chats, ch)
	}
	c.Remember(users, chats)
}

// MarkedByUsername — id чата по @username из кэша (0 — не знаем).
func (c *PeerCache) MarkedByUsername(name string) int64 {
	kind, idStr, ok := strings.Cut(c.byUsername(strings.TrimPrefix(name, "@")), ":")
	if !ok {
		return 0
	}
	id, _ := strconv.ParseInt(idStr, 10, 64)
	if kind == "channel" {
		return -(channelShift + id)
	}
	return id
}

func (c *PeerCache) user(id int64) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.data.Users[id]
	return h, ok
}

func (c *PeerCache) channel(id int64) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.data.Channels[id]
	return h, ok
}

func (c *PeerCache) byUsername(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.Usernames[strings.ToLower(name)]
}

// SelfID — id владельца (из кэша).
func (c *PeerCache) SelfID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.Self
}

const channelShift = 1000000000000

// Target — разрешённый чат: как к нему обращаться и как он выглядит в ответах.
type Target struct {
	Input tg.InputPeerClass
	// Kind: "self", "user", "chat", "channel"
	Kind string
	// ID — «сырой» id (без -100); у self — id владельца
	ID int64
	// Topic — тема форума, куда отправлять (0 — не форум или General)
	Topic int
	// ScheduleIn — отправить отложенно через это время (0 — сразу). Ставит
	// schedule_date MTProto: сообщение уйдёт сам Telegram в этот момент.
	ScheduleIn time.Duration
	// ScheduleAt — точное время публикации отложенного сообщения (schedule_at);
	// важнее ScheduleIn.
	ScheduleAt time.Time
	// NoRich — не использовать InputRichMessage (rich = false в chats.toml):
	// markdown уходит классическим Message + MessageEntity.
	NoRich bool
}

// ScheduleLead — за сколько до ScheduleAt прекращаются любые попытки отправки:
// ближе 10 с Telegram не откладывает сообщение, а публикует сразу; остальное —
// запас на дорогу запроса.
const ScheduleLead = 15 * time.Second

// scheduleUnix — schedule_date запроса; false — отправить сразу.
func (t Target) scheduleUnix() (int, bool) {
	switch {
	case !t.ScheduleAt.IsZero():
		return int(t.ScheduleAt.Unix()), true
	case t.ScheduleIn > 0:
		return int(ServerNow().Add(t.ScheduleIn).Unix()), true
	}
	return 0, false
}

// schedule ставит schedule_date в готовый запрос, прямо перед отправкой.
// Назначенное время прошло, пока ждали связь или грузили файл, — отказ:
// Telegram опубликовал бы такое сообщение сразу.
func (t Target) schedule(req interface{ SetScheduleDate(int) }) error {
	at, ok := t.scheduleUnix()
	if !ok {
		return nil
	}
	if !t.ScheduleAt.IsZero() && t.ScheduleAt.Sub(ServerNow()) < ScheduleLead {
		return &PreSend{Err: &Bad{"Время отложенной публикации (" + t.ScheduleAt.Format(time.RFC3339) +
			") прошло или вот-вот наступит, а Telegram ещё не получил сообщение — не отправляю, чтобы оно не вышло сразу."}}
	}
	req.SetScheduleDate(at)
	return nil
}

// scheduleRPCContext — контекст отправляющего запроса: gotd без ответа
// повторяет его каждые 5 с, и повтор впритык к ScheduleAt Telegram опубликовал
// бы сразу. Учитывает поправку серверного времени Telegram. Без ScheduleAt — ctx как есть.
func scheduleRPCContext(ctx context.Context, t Target) (context.Context, context.CancelFunc) {
	if t.ScheduleAt.IsZero() {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, t.ScheduleAt.Add(-ScheduleLead-cachedClockOffset()))
}

// MarkedID — id в формате Bot API: -100… для каналов, -… для групп.
func (t Target) MarkedID() int64 {
	if t.ID != 0 {
		switch t.Kind {
		case "chat":
			return -t.ID
		case "channel":
			return -(channelShift + t.ID)
		}
		return t.ID
	}
	switch v := t.Input.(type) {
	case *tg.InputPeerUser:
		return v.UserID
	case *tg.InputPeerChat:
		return -v.ChatID
	case *tg.InputPeerChannel:
		if v.ChannelID != 0 {
			return -(channelShift + v.ChannelID)
		}
	}
	return 0
}

// Self — id владельца (запрашивает у Telegram, если в кэше нет).
func (c *Conn) Self(ctx context.Context) (*tg.User, error) {
	users, err := c.API.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUserSelf{}})
	if err != nil {
		return nil, err
	}
	c.Peers.Remember(users, nil)
	for _, u := range users {
		if user, ok := u.(*tg.User); ok {
			return user, nil
		}
	}
	return nil, errors.New("Telegram не вернул текущего пользователя")
}

// Usernames — все действующие @username человека: с сервера, не из кэша.
func (c *Conn) Usernames(ctx context.Context, id int64) ([]string, error) {
	t, err := c.resolveID(ctx, id)
	if err != nil {
		return nil, err
	}
	in, ok := t.Input.(*tg.InputPeerUser)
	if !ok {
		return nil, fmt.Errorf("%d — не человек", id)
	}
	users, err := c.API.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUser{UserID: in.UserID, AccessHash: in.AccessHash}})
	if err != nil {
		return nil, err
	}
	c.Peers.Remember(users, nil)
	for _, u := range users {
		user, ok := u.(*tg.User)
		if !ok || user.ID != id {
			continue
		}
		var names []string
		if user.Username != "" {
			names = append(names, user.Username)
		}
		for _, n := range user.Usernames { // несколько имён — Username пуст
			if n.Active {
				names = append(names, n.Username)
			}
		}
		return names, nil
	}
	return nil, fmt.Errorf("Telegram не вернул сведений о человеке %d", id)
}

// Resolve — чат из белого списка → InputPeer.
func (c *Conn) Resolve(ctx context.Context, rule config.ChatRule) (Target, error) {
	switch p := rule.Peer.(type) {
	case int64:
		return c.resolveID(ctx, p)
	case string:
		s := strings.TrimSpace(p)
		if strings.EqualFold(s, "me") || strings.EqualFold(s, "self") {
			id := c.Peers.SelfID()
			if id == 0 {
				me, err := c.Self(ctx)
				if err != nil {
					return Target{}, err
				}
				id = me.ID
			}
			return Target{Input: &tg.InputPeerSelf{}, Kind: "self", ID: id}, nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return c.resolveID(ctx, n)
		}
		return c.resolveUsername(ctx, strings.TrimPrefix(s, "@"))
	}
	return Target{}, fmt.Errorf("непонятный id чата: %v", rule.Peer)
}

func (c *Conn) resolveUsername(ctx context.Context, name string) (Target, error) {
	if t, ok := c.fromRef(c.Peers.byUsername(name)); ok {
		return t, nil
	}
	res, err := c.API.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: name})
	if err != nil {
		return Target{}, err
	}
	c.Peers.Remember(res.Users, res.Chats)
	defer c.Peers.Save()
	switch p := res.Peer.(type) {
	case *tg.PeerUser:
		return c.resolveID(ctx, p.UserID)
	case *tg.PeerChannel:
		return c.resolveID(ctx, -(channelShift + p.ChannelID))
	case *tg.PeerChat:
		return c.resolveID(ctx, -p.ChatID)
	}
	return Target{}, fmt.Errorf("@%s: не удалось определить чат", name)
}

func (c *Conn) fromRef(ref string) (Target, bool) {
	kind, idStr, ok := strings.Cut(ref, ":")
	if !ok {
		return Target{}, false
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return Target{}, false
	}
	switch kind {
	case "user":
		if h, ok := c.Peers.user(id); ok {
			return Target{Input: &tg.InputPeerUser{UserID: id, AccessHash: h}, Kind: "user", ID: id}, true
		}
	case "channel":
		if h, ok := c.Peers.channel(id); ok {
			return Target{Input: &tg.InputPeerChannel{ChannelID: id, AccessHash: h}, Kind: "channel", ID: id}, true
		}
	}
	return Target{}, false
}

func (c *Conn) resolveID(ctx context.Context, marked int64) (Target, error) {
	lookup := func() (Target, bool) {
		switch {
		case marked > 0:
			if marked == c.Peers.SelfID() {
				return Target{Input: &tg.InputPeerSelf{}, Kind: "self", ID: marked}, true
			}
			return c.fromRef("user:" + strconv.FormatInt(marked, 10))
		case marked <= -channelShift:
			return c.fromRef("channel:" + strconv.FormatInt(-marked-channelShift, 10))
		default:
			return Target{Input: &tg.InputPeerChat{ChatID: -marked}, Kind: "chat", ID: -marked}, true
		}
	}
	if t, ok := lookup(); ok {
		return t, nil
	}
	// id есть, но его нет в локальном кэше — прогреваем диалогами
	if err := c.WarmDialogs(ctx, 0); err != nil {
		return Target{}, err
	}
	if t, ok := lookup(); ok {
		return t, nil
	}
	return Target{}, missing(marked, "не найден среди диалогов аккаунта")
}

// Dialog — строка списка диалогов.
type Dialog struct {
	Peer           tg.PeerClass
	Unread         int
	ReadInboxMaxID int // id последнего прочитанного входящего сообщения
	Top            int
	FolderID       int
	Mentions       int  // непрочитанные упоминания
	Muted          bool // уведомления выключены (для правил папок)
	UnreadMark     bool // помечен непрочитанным вручную
}

// DialogPage — диалоги вместе с сущностями и последними сообщениями.
type DialogPage struct {
	Dialogs  []Dialog
	Users    map[int64]*tg.User
	Chats    map[int64]tg.ChatClass
	Messages map[string]tg.MessageClass // ключ — peerKey + ":" + id
}

// IterDialogs — все диалоги аккаунта (вместе с архивом), страницами по 100.
// limit <= 0 — без ограничения (включает отдельный проход по архиву folder_id=1).
func (c *Conn) IterDialogs(ctx context.Context, limit int) (*DialogPage, error) {
	page := &DialogPage{Users: map[int64]*tg.User{}, Chats: map[int64]tg.ChatClass{}, Messages: map[string]tg.MessageClass{}}
	seen := map[string]bool{}
	iterFolder := func(folderID *int) error {
		var (
			offsetDate int
			offsetID   int
			offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}
			fetched    int
		)
		for {
			want := 100
			if limit > 0 && limit-len(page.Dialogs) < want {
				want = limit - len(page.Dialogs)
			}
			if want <= 0 {
				break
			}
			req := &tg.MessagesGetDialogsRequest{
				OffsetDate: offsetDate, OffsetID: offsetID, OffsetPeer: offsetPeer, Limit: want,
			}
			if folderID != nil {
				req.SetFolderID(*folderID)
			}
			res, err := c.API.MessagesGetDialogs(ctx, req)
			if err != nil {
				return err
			}
			var (
				dialogs  []tg.DialogClass
				messages []tg.MessageClass
				users    []tg.UserClass
				chats    []tg.ChatClass
				total    = -1
				complete bool
			)
			switch r := res.(type) {
			case *tg.MessagesDialogs:
				dialogs, messages, users, chats, complete = r.Dialogs, r.Messages, r.Users, r.Chats, true
			case *tg.MessagesDialogsSlice:
				dialogs, messages, users, chats, total = r.Dialogs, r.Messages, r.Users, r.Chats, r.Count
			case *tg.MessagesDialogsNotModified:
				return nil
			}
			c.Peers.Remember(users, chats)
			for _, u := range users {
				if user, ok := u.(*tg.User); ok {
					page.Users[user.ID] = user
				}
			}
			for _, ch := range chats {
				page.Chats[ch.GetID()] = ch
			}
			for _, m := range messages {
				page.Messages[msgKey(m)] = m
			}
			added := 0
			var last *tg.Dialog
			for _, d := range dialogs {
				dlg, ok := d.(*tg.Dialog)
				if !ok {
					continue
				}
				last = dlg
				fetched++
				key := peerKey(dlg.Peer)
				if seen[key] {
					continue
				}
				seen[key] = true
				folder, _ := dlg.GetFolderID()
				if folder == 0 && folderID != nil {
					folder = *folderID
				}
				muteUntil, _ := dlg.NotifySettings.GetMuteUntil()
				page.Dialogs = append(page.Dialogs, Dialog{Peer: dlg.Peer, Unread: dlg.UnreadCount,
					ReadInboxMaxID: dlg.ReadInboxMaxID, Top: dlg.TopMessage,
					FolderID: folder, Muted: muteUntil > int(time.Now().Unix()), UnreadMark: dlg.UnreadMark,
					Mentions: dlg.UnreadMentionsCount})
				added++
			}
			if complete || len(dialogs) == 0 || last == nil || added == 0 || (total >= 0 && fetched >= total) {
				break
			}
			offsetID = last.TopMessage
			if m, ok := page.Messages[peerKey(last.Peer)+":"+strconv.Itoa(last.TopMessage)]; ok {
				offsetDate = messageDate(m)
			}
			offsetPeer = c.inputPeerOf(last.Peer)
		}
		return nil
	}
	if err := iterFolder(nil); err != nil {
		return nil, err
	}
	if limit <= 0 {
		archive := 1
		if err := iterFolder(&archive); err != nil {
			return nil, err
		}
	}
	c.Peers.Save()
	return page, nil
}

// WarmDialogs — пройти диалоги, чтобы запомнить access_hash (limit 0 — все).
func (c *Conn) WarmDialogs(ctx context.Context, limit int) error {
	_, err := c.IterDialogs(ctx, limit)
	return err
}

func (c *Conn) inputPeerOf(p tg.PeerClass) tg.InputPeerClass {
	switch v := p.(type) {
	case *tg.PeerUser:
		if h, ok := c.Peers.user(v.UserID); ok {
			return &tg.InputPeerUser{UserID: v.UserID, AccessHash: h}
		}
	case *tg.PeerChat:
		return &tg.InputPeerChat{ChatID: v.ChatID}
	case *tg.PeerChannel:
		if h, ok := c.Peers.channel(v.ChannelID); ok {
			return &tg.InputPeerChannel{ChannelID: v.ChannelID, AccessHash: h}
		}
	}
	return &tg.InputPeerEmpty{}
}

func peerKey(p tg.PeerClass) string {
	switch v := p.(type) {
	case *tg.PeerUser:
		return "u" + strconv.FormatInt(v.UserID, 10)
	case *tg.PeerChat:
		return "c" + strconv.FormatInt(v.ChatID, 10)
	case *tg.PeerChannel:
		return "h" + strconv.FormatInt(v.ChannelID, 10)
	}
	return "?"
}

func msgKey(m tg.MessageClass) string {
	switch v := m.(type) {
	case *tg.Message:
		return peerKey(v.PeerID) + ":" + strconv.Itoa(v.ID)
	case *tg.MessageService:
		return peerKey(v.PeerID) + ":" + strconv.Itoa(v.ID)
	}
	return "?:" + strconv.Itoa(m.GetID())
}

func messageDate(m tg.MessageClass) int {
	switch v := m.(type) {
	case *tg.Message:
		return v.Date
	case *tg.MessageService:
		return v.Date
	}
	return 0
}

// MarkedPeerID — id пира в формате Bot API (-100… для каналов).
func MarkedPeerID(p tg.PeerClass) int64 {
	switch v := p.(type) {
	case *tg.PeerUser:
		return v.UserID
	case *tg.PeerChat:
		return -v.ChatID
	case *tg.PeerChannel:
		return -(channelShift + v.ChannelID)
	}
	return 0
}

// PeerOfTarget — tg.PeerClass для разрешённого чата.
func PeerOfTarget(t Target) tg.PeerClass {
	switch t.Kind {
	case "chat":
		return &tg.PeerChat{ChatID: t.ID}
	case "channel":
		return &tg.PeerChannel{ChannelID: t.ID}
	}
	return &tg.PeerUser{UserID: t.ID}
}
