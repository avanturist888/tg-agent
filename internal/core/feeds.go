package core

// Ленты новых сообщений: таблица feed в data/state.db — id сообщений чата.
//
// Пишет служба: Telegram сам присылает ей новые сообщения (FeedOnMessage), а
// раз в минуту она сверяет верхние сообщения чатов (PollOnce) — на случай
// пропусков и собственных отправок. Читают подписки, tg watch и
// tg_list_chats (feed.last_id) — без сессии и сети.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"

	"tgagent/internal/audit"
	"tgagent/internal/config"
	"tgagent/internal/outbox"
	"tgagent/internal/store"
	"tgagent/internal/tgc"
)

// FeedLast — последний id в ленте чата (0 — ленты ещё нет).
func FeedLast(s *config.Settings, alias string) int {
	db, err := stateDB(s)
	if err != nil {
		return 0
	}
	var last sql.NullInt64
	if err := db.Q().QueryRowContext(context.Background(), "SELECT max(msg_id) FROM feed WHERE chat = ?", alias).Scan(&last); err != nil {
		return 0
	}
	return int(last.Int64)
}

// idsAfter — id из ленты новее from, по возрастанию.
func idsAfter(s *config.Settings, alias string, from int) []int {
	db, err := stateDB(s)
	if err != nil {
		return nil
	}
	rows, err := db.Q().QueryContext(context.Background(),
		"SELECT msg_id FROM feed WHERE chat = ? AND msg_id > ? ORDER BY msg_id", alias, from)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var id int
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// PollOnce — сверка: дописать во все ленты то, что пришло после последнего
// id. Возвращает, сколько добавлено.
func PollOnce(ctx context.Context, s *config.Settings) (map[string]int, error) {
	added := map[string]int{}
	var rules []config.ChatRule
	groups := groupPollDue()
	for _, r := range s.Rules() {
		// чаты групп (папка, сотни публичных каналов) сверяем реже: новое и
		// так приходит событиями, а сверка — только на случай пропусков
		if r.Read && (r.Via == "" || groups || FeedLast(s, r.Alias) == 0) {
			rules = append(rules, r)
		}
	}
	if len(rules) == 0 {
		return added, nil
	}
	err := tgc.Run(ctx, s, tgc.Opts{Wait: 30 * time.Second, Caller: "poll_once"},
		func(ctx context.Context, c *tgc.Conn) error {
			targets := map[string]tgc.Target{}
			byAlias := map[string]config.ChatRule{}
			var groupRules []config.ChatRule
			for _, r := range rules {
				byAlias[r.Alias] = r
				if _, ok := r.Peer.(int64); ok && r.Via != "" {
					groupRules = append(groupRules, r) // их верх — из списка диалогов
					continue
				}
				t, err := c.Resolve(ctx, r)
				if err != nil {
					return err
				}
				targets[r.Alias] = t
			}
			top, err := c.TopMessages(ctx, targets)
			if err != nil {
				return err
			}
			if len(groupRules) > 0 {
				tops, err := c.GroupTops(ctx, groupRules)
				if err != nil {
					return err
				}
				for alias, id := range tops {
					top[alias] = id
				}
			}
			for alias, topID := range top {
				known := FeedLast(s, alias)
				if known == 0 {
					// новая лента начинается с текущего момента — историю не льём
					if _, err := appendNewer(s, alias, []int{topID}); err != nil {
						return err
					}
					continue
				}
				if topID <= known {
					continue
				}
				t, ok := targets[alias]
				if !ok {
					if t, err = c.Resolve(ctx, byAlias[alias]); err != nil {
						return err
					}
				}
				batch, err := c.History(ctx, t, 200, 0, known, "", 0)
				if err != nil {
					return err
				}
				var ids []int
				for i := len(batch.Messages) - 1; i >= 0; i-- {
					m := batch.Messages[i]
					if id := m.GetID(); id > known {
						ids = append(ids, id)
						if o, ok := m.(interface{ GetOut() bool }); ok && o.GetOut() {
							markOutgoing(alias, id)
						}
					}
				}
				n, err := appendNewer(s, alias, ids)
				if err != nil {
					return err
				}
				if n > 0 {
					added[alias] = n
				}
			}
			return nil
		})
	return added, err
}

// groupPollEvery — как часто сверка проходит по чатам групп.
const groupPollEvery = 10 * time.Minute

var groupPoll struct {
	sync.Mutex
	last time.Time
}

func groupPollDue() bool {
	groupPoll.Lock()
	defer groupPoll.Unlock()
	if time.Since(groupPoll.last) < groupPollEvery {
		return false
	}
	groupPoll.last = time.Now()
	return true
}

// appendNewer дописывает в ленту id новее последнего в ней. Новая лента
// начинается с текущего сообщения — историю не льём. Проверка и запись —
// одной транзакцией: ленту дописывают и события, и сверка.
func appendNewer(s *config.Settings, alias string, ids []int) (int, error) {
	db, err := stateDB(s)
	if err != nil {
		return 0, err
	}
	ctx := context.Background()
	n := 0
	err = db.Write(ctx, func(tx *sql.Tx) error {
		n = 0
		var last sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT max(msg_id) FROM feed WHERE chat = ?", alias).Scan(&last); err != nil {
			return err
		}
		top := int(last.Int64)
		for _, id := range ids {
			if id <= top {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO feed(chat, msg_id) VALUES(?, ?)", alias, id); err != nil {
				return err
			}
			top = id
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if n > 0 {
		pokeSubs()
	}
	return n, nil
}

// ruleMarkedID — id чата из белого списка в формате Bot API (0 — пока неизвестен).
func ruleMarkedID(rule config.ChatRule, c *tgc.Conn) int64 {
	switch p := rule.Peer.(type) {
	case int64:
		return p
	case string:
		v := strings.TrimSpace(p)
		if strings.EqualFold(v, "me") || strings.EqualFold(v, "self") {
			return c.Peers.SelfID()
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
		return c.Peers.MarkedByUsername(v)
	}
	return 0
}

// FeedOnMessage — обработчик новых сообщений для службы: дописать id в ленту
// разрешённого чата сразу, как Telegram прислал сообщение.
func FeedOnMessage(loader func() (*config.Settings, error)) tgc.OnMessage {
	return func(ctx context.Context, c *tgc.Conn, peer tg.PeerClass, msgID int, out bool) {
		s, err := loader()
		if err != nil {
			return
		}
		marked := tgc.MarkedPeerID(peer)
		ruled := false
		for _, rule := range s.Rules() {
			if ruleMarkedID(rule, c) != marked {
				continue
			}
			ruled = true
			if !rule.Read {
				continue
			}
			if out {
				markOutgoing(rule.Alias, msgID)
			}
			if _, err := appendNewer(s, rule.Alias, []int{msgID}); err != nil {
				_ = audit.Log(s.AuditPath(), "feed_write_failed", "chat", rule.Alias, "error", err.Error())
			}
		}
		if _, dm := peer.(*tg.PeerUser); !dm || marked == c.Peers.SelfID() {
			return // разбор входящих — только лички
		}
		switch {
		case out:
			triageOutgoing(s, marked, msgID)
		case !ruled:
			triageIncoming(ctx, s, marked, msgID, func(ctx context.Context) (TriageProbe, error) {
				return tgTriageProbe(ctx, c, marked)
			})
		}
	}
}

// tgServiceUser — служебный чат Telegram: сюда приходят коды входа.
const tgServiceUser = 777000

// tgTriageProbe — незнакомый ли человек написал (не бот, не поддержка, не
// контакт) и что ему писали мы.
func tgTriageProbe(ctx context.Context, c *tgc.Conn, peerID int64) (TriageProbe, error) {
	if peerID == tgServiceUser {
		return TriageProbe{}, nil
	}
	t, err := c.Resolve(ctx, config.ChatRule{Peer: peerID})
	if err != nil {
		return TriageProbe{}, err
	}
	b, err := c.History(ctx, t, 100, 0, 0, "", 0)
	if err != nil {
		return TriageProbe{}, err
	}
	u := b.Users[peerID]
	if u == nil {
		if len(b.Messages) == 0 {
			return TriageProbe{}, errTriageEmpty
		}
		return TriageProbe{}, fmt.Errorf("Telegram не вернул сведений о собеседнике %d", peerID)
	}
	p := TriageProbe{Title: strings.TrimSpace(u.FirstName + " " + u.LastName), Username: u.Username,
		Eligible: !(u.Self || u.Bot || u.Support || u.Deleted || u.Contact || u.MutualContact)}
	for _, m := range b.Messages {
		if o, ok := m.(interface{ GetOut() bool }); ok && o.GetOut() {
			p.Outgoing = append(p.Outgoing, int64(m.GetID()))
		}
	}
	return p, nil
}

// FeedOnScheduledSent — отложенные сообщения ушли: черновикам sent с id из
// очереди отложенных ставится реальный id доставленного (правка, реакции и
// уборка проверочных файлов работают по id сообщения). Отметки sent-unsaved
// переписываются следом: иначе уборка вернула бы id очереди обратно. Пары
// остаются в базе (scheduled_links): доставка случается через минуту после
// запроса — пока шла загрузка большого файла, черновик мог быть ещё не
// помечен отправленным, и связать его должна уборка (relinkScheduledLinks).
func FeedOnScheduledSent(loader func() (*config.Settings, error)) func(ctx context.Context, c *tgc.Conn, peer tg.PeerClass, pairs [][2]int) {
	return func(ctx context.Context, _ *tgc.Conn, peer tg.PeerClass, pairs [][2]int) {
		peerID := tgc.MarkedPeerID(peer)
		if peerID == 0 {
			return
		}
		s, err := loader()
		if err != nil {
			return
		}
		var qp [][2]int64
		for _, p := range pairs {
			qp = append(qp, [2]int64{int64(p[0]), int64(p[1])})
		}
		relinkScheduled(s, peerID, qp)
		rememberScheduledLinks(s, peerID, qp)
	}
}

// scheduledLink — отложенное сообщение ушло: id очереди стал id сообщения в чате PeerID.
type scheduledLink struct {
	PeerID int64     `json:"peer_id,omitempty"`
	Queue  int64     `json:"queue"`
	Real   int64     `json:"real"`
	At     time.Time `json:"at"`
}

// scheduledLinkTTL — сколько хранить пару: минута доставки давно пройдёт, а
// черновики отправки живут примерно сутки.
const scheduledLinkTTL = 24 * time.Hour

// relinkScheduled — переписать черновикам id очереди на реальный (пары из
// события или из базы); для sent-unsaved — та же переписка в отметке.
func relinkScheduled(s *config.Settings, peerID int64, pairs [][2]int64) {
	if peerID == 0 || len(pairs) == 0 {
		return
	}
	relinked, err := outbox.New(s.DataDir()).RelinkScheduled(peerID, pairs)
	if err != nil {
		_ = audit.Log(s.AuditPath(), "scheduled_relink_failed", "error", err.Error())
		return
	}
	for _, r := range relinked {
		fields := []any{"draft_id", r.ID, "peer_id", peerID}
		if r.Queue != 0 {
			fields = append(fields, "queue_id", r.Queue, "message_id", r.Real)
		}
		if len(r.FilePairs) > 0 {
			fields = append(fields, "file_pairs", r.FilePairs)
		}
		if r.StillScheduled {
			fields = append(fields, "still_scheduled", true)
		}
		_ = audit.Log(s.AuditPath(), "scheduled_relinked", fields...)
	}
	relinkUnsaved(s, relinked)
}

// rememberScheduledLinks — дописать пары в базу (без дублей), протухшие
// выкинуть. Чтение, дописка и запись — одной транзакцией.
func rememberScheduledLinks(s *config.Settings, peerID int64, pairs [][2]int64) {
	if peerID == 0 || len(pairs) == 0 {
		return
	}
	db, err := stateDB(s)
	if err != nil {
		return
	}
	ctx := context.Background()
	_ = db.Write(ctx, func(tx *sql.Tx) error {
		var links []scheduledLink
		if ok, _ := store.GetKV(ctx, tx, store.KeyScheduledLinks, &links); ok {
			links = freshScheduledLinks(links, time.Now())
		}
		type key struct{ peer, queue int64 }
		known := map[key]bool{}
		for _, l := range links {
			known[key{l.PeerID, l.Queue}] = true
		}
		now := time.Now()
		for _, p := range pairs {
			k := key{peerID, p[0]}
			if !known[k] {
				links = append(links, scheduledLink{PeerID: peerID, Queue: p[0], Real: p[1], At: now})
			}
		}
		return store.PutKV(ctx, tx, store.KeyScheduledLinks, links)
	})
}

// relinkScheduledLinks — уборка: черновик мог быть помечен отправленным уже
// после доставки (загрузка большого файла между ответом Telegram и MarkSent)
// — до-связать его по сохранённым парам и выкинуть протухшие.
func relinkScheduledLinks(ctx context.Context, s *config.Settings) {
	db, err := stateDB(s)
	if err != nil {
		return
	}
	var links []scheduledLink
	if ok, _ := store.GetKV(ctx, db.Q(), store.KeyScheduledLinks, &links); !ok {
		return
	}
	links = freshScheduledLinks(links, time.Now())
	if len(links) == 0 {
		return
	}
	byPeer := map[int64][][2]int64{}
	for _, l := range links {
		if l.PeerID == 0 {
			continue
		}
		byPeer[l.PeerID] = append(byPeer[l.PeerID], [2]int64{l.Queue, l.Real})
	}
	for peerID, pairs := range byPeer {
		relinkScheduled(s, peerID, pairs)
	}
}

func freshScheduledLinks(links []scheduledLink, now time.Time) []scheduledLink {
	out := links[:0]
	for _, l := range links {
		if now.Sub(l.At) < scheduledLinkTTL {
			out = append(out, l)
		}
	}
	return out
}

// relinkUnsaved — в файле sent-unsaved отметка с id очереди: черновик уже
// перезаписан, не дать уборке вернуть id очереди обратно (writeUnsaved
// перезаписывает файл тем же форматом).
func relinkUnsaved(s *config.Settings, relinked []outbox.Relink) {
	for _, r := range relinked {
		raw, err := os.ReadFile(unsavedPath(s, r.ID))
		if err != nil {
			continue
		}
		var v unsavedMark
		if json.Unmarshal(raw, &v) != nil {
			continue
		}
		changed := false
		if r.Queue != 0 && v.MessageID == r.Queue {
			v.MessageID = r.Real
			changed = true
		}
		if len(r.FilePairs) > 0 && len(v.FileMessageIDs) > 0 {
			byQueue := make(map[int64]int64, len(r.FilePairs))
			for _, p := range r.FilePairs {
				byQueue[p[0]] = p[1]
			}
			for i, fid := range v.FileMessageIDs {
				if real, ok := byQueue[fid]; ok {
					v.FileMessageIDs[i] = real
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		if err := writeUnsaved(s, r.ID, v.MessageID, v.At, outbox.SentMeta{
			PeerID:         v.PeerID,
			Scheduled:      r.StillScheduled,
			FileMessageIDs: v.FileMessageIDs,
		}); err != nil {
			_ = audit.Log(s.AuditPath(), "scheduled_relink_failed", "what", "sent-unsaved", "draft_id", r.ID, "error", err.Error())
		}
	}
}

// Watch печатает «alias id» на каждое новое сообщение — для Monitor в Claude
// Code (там, где tg_subscribe недоступен). Читает только ленты в базе, к
// Telegram не ходит. after > 0 — сразу выдать и то, что пришло после
// этого id (подписку перезапустили, а сообщения за перерыв терять нельзя).
func Watch(ctx context.Context, s *config.Settings, aliases []string, after int, out io.Writer) error {
	var rules []config.ChatRule
	if len(aliases) > 0 {
		for _, a := range aliases {
			r, err := s.Resolve(a)
			if err != nil {
				return err
			}
			rules = append(rules, r)
		}
	} else {
		for _, r := range s.Rules() {
			if r.Read {
				rules = append(rules, r)
			}
		}
	}
	seen := map[string]int{}
	var names []string
	for _, r := range rules {
		seen[r.Alias] = FeedLast(s, r.Alias)
		if after > 0 {
			seen[r.Alias] = min(seen[r.Alias], after)
		}
		names = append(names, r.Alias)
	}
	fmt.Fprintf(out, "слежу за: %s (Ctrl+C — выход)\n", strings.Join(names, ", "))
	for ctx.Err() == nil {
		for _, alias := range names {
			for _, id := range idsAfter(s, alias, seen[alias]) {
				if _, err := fmt.Fprintf(out, "%s %d\n", alias, id); err != nil {
					// читателя нет (сессия агента закрылась) — не висеть сиротой
					return nil
				}
				seen[alias] = max(seen[alias], id)
			}
		}
		sleepCtx(ctx, 250*time.Millisecond)
	}
	return nil
}
