package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"tgagent/internal/config"
	"tgagent/internal/maxc"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
	"tgagent/internal/wac"
)

// Всё — во временном каталоге и без сети: проверки «кто написал» подставные.

func triageEnv(t *testing.T) *config.Settings {
	t.Helper()
	s := watchEnv(t)
	s.Triage = config.TriageConfig{Enabled: true, DelaySec: 90, MaxReplies: 4, SpamAction: config.SpamArchive, RateLimitPerHour: 20}
	t.Cleanup(triageWork.wait)
	fakeCheck(t, TriageProbe{Eligible: true}, nil)
	return s
}

// fakeCheck — что ответит сеть на проверку перед разбором.
func fakeCheck(t *testing.T, p TriageProbe, err error) {
	t.Helper()
	old := triageCheck
	triageCheck = func(context.Context, *config.Settings, int64) (TriageProbe, error) { return p, err }
	t.Cleanup(func() { triageCheck = old })
}

func putTriage(t *testing.T, s *config.Settings, recs ...*TriageChat) {
	t.Helper()
	db, err := stateDB(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if err := triageTab.Put(context.Background(), db.Q(), triageKey(r.PeerID), r); err != nil {
			t.Fatal(err)
		}
	}
}

func triageRec(t *testing.T, s *config.Settings, peer int64) *TriageChat {
	t.Helper()
	db, err := stateDB(s)
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := triageTab.Get(context.Background(), db.Q(), triageKey(peer))
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func wantTriage(t *testing.T, s *config.Settings, peer int64, want TriageStatus) *TriageChat {
	t.Helper()
	rec := triageRec(t, s, peer)
	if rec == nil || rec.Status != want {
		t.Fatalf("чат %d: %+v, ждали %s", peer, rec, want)
	}
	return rec
}

func auditCount(t *testing.T, s *config.Settings, event string) int {
	t.Helper()
	raw, err := os.ReadFile(s.AuditPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), `"`+event+`"`)
}

func stranger(context.Context) (TriageProbe, error) {
	return TriageProbe{Eligible: true, Title: "Незнакомец", Username: "stranger"}, nil
}

func noProbe(t *testing.T) func(context.Context) (TriageProbe, error) {
	return func(context.Context) (TriageProbe, error) {
		t.Error("проверка в сети не нужна")
		return TriageProbe{}, nil
	}
}

func TestTriageDisabled(t *testing.T) {
	s := triageEnv(t)
	s.Triage.Enabled = false
	TriageOnIncoming(context.Background(), s, 5, 1, noProbe(t))
	triageIncoming(context.Background(), s, 5, 1, noProbe(t))
	TriageOnOutgoing(s, 5, false)
	if n := TriagePromoteDue(context.Background(), s, time.Now().Add(time.Hour)); n != 0 || triageRec(t, s, 5) != nil {
		t.Fatalf("выключенный разбор что-то сделал: %d, %+v", n, triageRec(t, s, 5))
	}
}

func TestTriageWaitingToActive(t *testing.T) {
	s := triageEnv(t)
	ctx := context.Background()
	start := time.Now()
	TriageOnIncoming(ctx, s, 5, 100, stranger)
	rec := wantTriage(t, s, 5, triageWaiting)
	if rec.Title != "Незнакомец" || rec.Username != "stranger" || rec.Alias != "triage-5" || rec.FirstMsgID != 100 {
		t.Fatalf("запись: %+v", rec)
	}
	if d := rec.ReadyAt.Sub(start); d < 90*time.Second || d > 95*time.Second {
		t.Fatalf("срок через %v", d)
	}
	TriageOnIncoming(ctx, s, 5, 102, noProbe(t))
	TriageOnIncoming(ctx, s, 5, 101, noProbe(t)) // опоздавшее событие последнее не откатывает
	if n := TriagePromoteDue(context.Background(), s, rec.ReadyAt.Add(-time.Second)); n != 0 {
		t.Fatal("диалог стал активным раньше срока")
	}
	if n := TriagePromoteDue(context.Background(), s, rec.ReadyAt); n != 1 {
		t.Fatalf("активных %d", n)
	}
	if last := wantTriage(t, s, 5, triageActive).LastMsgID; last != 102 {
		t.Fatalf("последнее сообщение: %d", last)
	}
	TriageOnIncoming(ctx, s, 5, 103, noProbe(t))
	if last := wantTriage(t, s, 5, triageActive).LastMsgID; last != 103 {
		t.Fatalf("последнее сообщение активного диалога: %d", last)
	}
	if n := TriagePromoteDue(context.Background(), s, rec.ReadyAt.Add(time.Hour)); n != 0 {
		t.Fatal("активный диалог активирован второй раз")
	}
	for _, e := range []string{"triage_queued", "triage_activated"} {
		if auditCount(t, s, e) != 1 {
			t.Errorf("%s в аудите: %d", e, auditCount(t, s, e))
		}
	}
}

func TestTriageOwnerTakesOver(t *testing.T) {
	for _, active := range []bool{false, true} {
		s := triageEnv(t)
		ctx := context.Background()
		TriageOnIncoming(ctx, s, 5, 100, stranger)
		if active {
			TriagePromoteDue(context.Background(), s, time.Now().Add(time.Hour))
			wantTriage(t, s, 5, triageActive)
		}
		TriageOnOutgoing(s, 5, true) // ответ агента разбор не останавливает
		if !triageRec(t, s, 5).Status.live() {
			t.Fatal("ответ агента принят за ответ владельца")
		}
		TriageOnOutgoing(s, 5, false)
		wantTriage(t, s, 5, triageOwnerTookOver)
		TriageOnIncoming(ctx, s, 5, 101, noProbe(t))
		if n := TriagePromoteDue(context.Background(), s, time.Now().Add(2*time.Hour)); n != 0 {
			t.Fatal("диалог владельца вернулся в разбор")
		}
		if last := wantTriage(t, s, 5, triageOwnerTookOver).LastMsgID; last != 100 || auditCount(t, s, "triage_owner_took_over") != 1 {
			t.Fatalf("active=%v: законченный разбор тронут, последнее %d", active, last)
		}
	}
}

// Владелец ответил, пока шла проверка: записи ещё нет, но разбора не будет.
func TestTriageOwnerRepliesDuringProbe(t *testing.T) {
	s := triageEnv(t)
	TriageOnIncoming(context.Background(), s, 5, 100, func(ctx context.Context) (TriageProbe, error) {
		TriageOnOutgoing(s, 5, false)
		return stranger(ctx)
	})
	wantTriage(t, s, 5, triageIgnored)
	if n := TriagePromoteDue(context.Background(), s, time.Now().Add(time.Hour)); n != 0 {
		t.Fatal("диалог, где владелец ответил сам, ушёл в разбор")
	}
}

// Переписку начал владелец — ответ собеседника разбирать не нужно.
func TestTriageOwnerWroteFirst(t *testing.T) {
	s := triageEnv(t)
	TriageOnOutgoing(s, 5, false)
	TriageOnIncoming(context.Background(), s, 5, 100, noProbe(t))
	wantTriage(t, s, 5, triageIgnored)
}

func TestTriageKnownContactCached(t *testing.T) {
	s := triageEnv(t)
	calls := 0
	for id := 100; id < 103; id++ {
		TriageOnIncoming(context.Background(), s, 5, id, func(context.Context) (TriageProbe, error) {
			calls++
			return TriageProbe{Title: "Мама"}, nil
		})
	}
	if rec := wantTriage(t, s, 5, triageIgnored); calls != 1 || rec.Title != "" {
		t.Fatalf("проверок %d, запись %+v", calls, rec)
	}
}

func TestTriageProbeErrorRetried(t *testing.T) {
	s := triageEnv(t)
	TriageOnIncoming(context.Background(), s, 5, 100, func(context.Context) (TriageProbe, error) {
		return TriageProbe{Eligible: true}, errors.New("FLOOD_WAIT")
	})
	if triageRec(t, s, 5) != nil || auditCount(t, s, "triage_probe_failed") != 1 {
		t.Fatalf("сбой проверки запомнен: %+v", triageRec(t, s, 5))
	}
	TriageOnIncoming(context.Background(), s, 5, 101, stranger)
	wantTriage(t, s, 5, triageWaiting)
}

func TestTriageRateLimit(t *testing.T) {
	s := triageEnv(t)
	s.Triage.RateLimitPerHour = 2
	ctx := context.Background()
	known := func(context.Context) (TriageProbe, error) { return TriageProbe{}, nil }
	TriageOnIncoming(ctx, s, 1, 1, known) // знакомые предел не тратят
	TriageOnIncoming(ctx, s, 2, 1, stranger)
	TriageOnIncoming(ctx, s, 3, 1, stranger)
	TriageOnOutgoing(s, 3, false) // законченный разбор в пределе остаётся
	TriageOnIncoming(ctx, s, 4, 1, stranger)
	if triageRec(t, s, 4) != nil || auditCount(t, s, "triage_rate_limited") != 1 {
		t.Fatalf("сверх предела: %+v", triageRec(t, s, 4))
	}
	// час прошёл — предел снова свободен
	db, _ := stateDB(s)
	if err := triageTab.Edit(ctx, db, func(m map[string]*TriageChat) bool {
		m["2"].CreatedAt = m["2"].CreatedAt.Add(-61 * time.Minute)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	TriageOnIncoming(ctx, s, 4, 2, stranger)
	wantTriage(t, s, 4, triageWaiting)
}

// Проверка ходит в сеть — держать в это время транзакцию записи нельзя.
func TestTriageProbeOutsideTransaction(t *testing.T) {
	s := triageEnv(t)
	TriageOnIncoming(context.Background(), s, 5, 100, func(ctx context.Context) (TriageProbe, error) {
		db, err := stateDB(s)
		if err != nil {
			return TriageProbe{}, err
		}
		done := make(chan error, 1)
		go func() { done <- db.Write(context.Background(), func(*sql.Tx) error { return nil }) }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("запись во время проверки: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("во время проверки база занята транзакцией")
		}
		return stranger(ctx)
	})
	wantTriage(t, s, 5, triageWaiting)
}

func TestTriageSkipsWhitelisted(t *testing.T) {
	s := triageEnv(t)
	s.Chats["client"] = config.ChatRule{Alias: "client", Peer: int64(7)}
	s.Chats["named"] = config.ChatRule{Alias: "named", Peer: "@Stranger", Read: true}
	s.ChatOrder = append(s.ChatOrder, "client", "named")
	TriageOnIncoming(context.Background(), s, 7, 1, noProbe(t))
	TriageOnOutgoing(s, 7, false)
	TriageOnIncoming(context.Background(), s, 8, 1, stranger) // @stranger — в белом списке
	if triageRec(t, s, 7) != nil || triageRec(t, s, 8) != nil {
		t.Fatal("чат белого списка попал в разбор")
	}

	// открыли агентам, пока диалог ждал, — разбирать уже не нужно
	s = triageEnv(t)
	TriageOnIncoming(context.Background(), s, 9, 1, stranger)
	s.Chats["late"] = config.ChatRule{Alias: "late", Peer: int64(9), Read: true}
	s.ChatOrder = append(s.ChatOrder, "late")
	if n := TriagePromoteDue(context.Background(), s, time.Now().Add(time.Hour)); n != 0 {
		t.Fatal("чат белого списка стал активным")
	}
	wantTriage(t, s, 9, triageIgnored)
}

func TestTriageAlias(t *testing.T) {
	if triageAlias(5) != "triage-5" || triageAlias(-5) != "triage-n5" {
		t.Fatal(triageAlias(5), triageAlias(-5))
	}
}

// Своё сообщение — агента, только если id и чат точно совпали с отправленным
// черновиком: в другом чате может быть сообщение с тем же id.
func TestTriageSentByAgent(t *testing.T) {
	s := triageEnv(t)
	box := outbox.New(s.DataDir())
	send := func(chat string, id int64, meta outbox.SentMeta) {
		t.Helper()
		d, err := box.Create(outbox.CreateOpts{Chat: chat, Text: "ответ", TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := box.MarkSent(d.ID, id, time.Now().UTC().Format(time.RFC3339), meta); err != nil {
			t.Fatal(err)
		}
	}
	send("triage-5", 100, outbox.SentMeta{PeerID: 5, FileMessageIDs: []int64{101}})
	send("triage-5", 102, outbox.SentMeta{}) // сеть без PeerID (MAX, WhatsApp)
	send("test", 103, outbox.SentMeta{})
	send("test", 104, outbox.SentMeta{PeerID: -100123})
	send("triage-5", 105, outbox.SentMeta{PeerID: 5, Scheduled: true})
	for id, want := range map[int64]bool{100: true, 101: true, 102: true, 103: false, 104: false, 105: false, 106: false} {
		if got := triageSentByAgent(s, 5, id); got != want {
			t.Errorf("сообщение %d: агент=%v, ждали %v", id, got, want)
		}
	}
}

// ── события сетей ────────────────────────────────────────────────────────

// triageTG — соединение Telegram, которое на историю лички отвечает msgs.
func triageTG(user *tg.User, calls *atomic.Int32, msgs ...tg.MessageClass) *tgc.Conn {
	c := &tgc.Conn{Peers: tgc.LoadPeers("")}
	user.SetAccessHash(77)
	c.Peers.Remember([]tg.UserClass{&tg.User{ID: 1, Self: true}, user}, nil)
	c.API = tg.NewClient(cleanupInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		if _, ok := in.(*tg.MessagesGetHistoryRequest); !ok {
			return errors.New("неожиданный запрос")
		}
		calls.Add(1)
		out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: msgs, Users: []tg.UserClass{user}}
		return nil
	}))
	return c
}

func TestTriageTelegramEvents(t *testing.T) {
	in := &tg.Message{ID: 100, PeerID: &tg.PeerUser{UserID: 5}}
	mine := &tg.Message{ID: 50, PeerID: in.PeerID}
	mine.SetOut(true)
	for name, c := range map[string]struct {
		user *tg.User
		msgs []tg.MessageClass
		want TriageStatus
	}{
		"незнакомец":         {&tg.User{ID: 5, FirstName: "Иван", LastName: "Петров"}, []tg.MessageClass{in}, triageWaiting},
		"контакт":            {&tg.User{ID: 5, Contact: true}, []tg.MessageClass{in}, triageIgnored},
		"бот":                {&tg.User{ID: 5, Bot: true}, []tg.MessageClass{in}, triageIgnored},
		"поддержка":          {&tg.User{ID: 5, Support: true}, []tg.MessageClass{in}, triageIgnored},
		"владелец уже писал": {&tg.User{ID: 5}, []tg.MessageClass{in, mine}, triageIgnored},
	} {
		t.Run(name, func(t *testing.T) {
			s := triageEnv(t)
			var calls atomic.Int32
			conn := triageTG(c.user, &calls, c.msgs...)
			onMessage := FeedOnMessage(func() (*config.Settings, error) { return s, nil })
			onMessage(context.Background(), conn, in.PeerID, 100, false)
			triageWork.wait()
			rec := wantTriage(t, s, 5, c.want)
			if c.want != triageWaiting {
				return
			}
			if rec.Title != "Иван Петров" {
				t.Fatalf("имя: %q", rec.Title)
			}
			onMessage(context.Background(), conn, in.PeerID, 101, true) // владелец с телефона
			triageWork.wait()
			wantTriage(t, s, 5, triageOwnerTookOver)
			if calls.Load() != 1 {
				t.Fatalf("запросов истории: %d", calls.Load())
			}
		})
	}
}

func TestTriageTelegramOnlyStrangers(t *testing.T) {
	s := triageEnv(t)
	var calls atomic.Int32
	conn := triageTG(&tg.User{ID: 5}, &calls)
	onMessage := FeedOnMessage(func() (*config.Settings, error) { return s, nil })
	for _, peer := range []tg.PeerClass{&tg.PeerChannel{ChannelID: 9}, &tg.PeerChat{ChatID: 9}, &tg.PeerUser{UserID: 1}, &tg.PeerUser{UserID: tgServiceUser}} {
		onMessage(context.Background(), conn, peer, 1, false)
	}
	triageWork.wait()
	if calls.Load() != 0 {
		t.Fatal("группа, канал, Избранное или коды входа ушли на проверку")
	}
	wantTriage(t, s, tgServiceUser, triageIgnored)
	if triageRec(t, s, 1) != nil || triageRec(t, s, -9) != nil {
		t.Fatal("запись не о личке")
	}
}

func TestTriageMaxEvents(t *testing.T) {
	s, loader := maxEnv(t)
	s.Triage = config.TriageConfig{Enabled: true, DelaySec: 90, RateLimitPerHour: 20}
	t.Cleanup(triageWork.wait)
	var calls atomic.Int32
	old := maxTriageProbe
	maxTriageProbe = func(ctx context.Context, chatID, sender int64) (TriageProbe, error) {
		calls.Add(1)
		return stranger(ctx)
	}
	t.Cleanup(func() { maxTriageProbe = old })
	event := func(chat int64, m maxc.Message) {
		maxOnEvent(context.Background(), loader, maxc.Event{Kind: maxc.EventNew, ChatID: chat, Message: &m})
		triageWork.wait()
	}
	event(0, maxc.Message{ID: 1, Sender: 5})                                                    // Избранное
	event(-9, maxc.Message{ID: 2, Sender: 5})                                                   // белый список
	event(60, maxc.Message{ID: 3})                                                              // канал: автора нет
	event(60, maxc.Message{ID: 4, Sender: 5, Attaches: []map[string]any{{"_type": "CONTROL"}}}) // служебное
	if calls.Load() != 0 {
		t.Fatalf("лишних проверок: %d", calls.Load())
	}
	event(60, maxc.Message{ID: 5, Sender: 5})
	wantTriage(t, s, 60, triageWaiting)
	event(60, maxc.Message{ID: 6, Sender: 100}) // владелец с телефона
	wantTriage(t, s, 60, triageOwnerTookOver)
}

func TestMaxProbeHistory(t *testing.T) {
	const self = 100
	theirs := maxc.Message{ID: 1, Sender: 5}
	for name, c := range map[string]struct {
		hist     []maxc.Message
		contacts map[int64]bool
		eligible bool
		out      int
	}{
		"пишет только он": {[]maxc.Message{theirs}, nil, true, 0},
		"владелец писал":  {[]maxc.Message{{ID: 2, Sender: self}, theirs}, nil, true, 1},
		"стал контактом":  {[]maxc.Message{theirs}, map[int64]bool{5: true}, false, 0},
		"бот с кнопками":  {[]maxc.Message{{ID: 2, Sender: 5, Attaches: []map[string]any{{"_type": "INLINE_KEYBOARD"}}}}, nil, false, 0},
	} {
		p, sender, err := maxProbeHistory(c.hist, self, 0, c.contacts)
		if err != nil || sender != 5 || p.Eligible != c.eligible || len(p.Outgoing) != c.out {
			t.Errorf("%s: %+v, %d, %v", name, p, sender, err)
		}
	}
	if _, _, err := maxProbeHistory(nil, self, 0, nil); !errors.Is(err, errTriageEmpty) {
		t.Errorf("пустая переписка: %v", err)
	}
}

// Известное без сети решается без неё: контакт и группа — не наш случай, а
// пока контакты не загружены, решать рано.
func TestMaxTriageProbeOffline(t *testing.T) {
	maxEnv(t)
	set := func(contacts map[int64]bool) {
		maxRT.Lock()
		maxRT.contacts = contacts
		maxRT.Unlock()
	}
	set(nil) // соседний тест мог «войти» в MAX
	t.Cleanup(func() { set(nil) })
	if _, err := maxTriageProbe(context.Background(), 60, 5); !errors.Is(err, errTriageOffline) {
		t.Fatalf("контакты не загружены: %v", err)
	}
	set(map[int64]bool{5: true})
	if p, err := maxTriageProbe(context.Background(), 60, 5); err != nil || p.Eligible {
		t.Fatalf("контакт: %+v, %v", p, err)
	}
	if _, err := maxTriageProbe(context.Background(), 60, 6); !errors.Is(err, ErrNoMax) {
		t.Fatalf("без связи: %v", err)
	}
	for _, n := range []network{maxNet{}, waNet{}} {
		if _, err := n.triageProbe(context.Background(), 60); !errors.Is(err, errTriageOffline) {
			t.Fatalf("%s без связи: %v", n.name(), err)
		}
	}
}

// triageWA — профиль WhatsApp со своим хранилищем и чатами одной лички:
// заведённой под номером и под LID.
func triageWA(t *testing.T) (s *config.Settings, st *wac.Store, byPhone, byLID int64, merge func()) {
	t.Helper()
	s = triageEnv(t)
	s.Network = config.NetWA
	s.Chats, s.ChatOrder = map[string]config.ChatRule{}, nil
	st, err := wac.OpenStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	waRT.Lock()
	old := waRT.store
	waRT.store = st
	waRT.Unlock()
	t.Cleanup(func() {
		triageWork.wait()
		waRT.Lock()
		waRT.store = old
		waRT.Unlock()
		_ = st.Close()
	})
	ctx := context.Background()
	byPhone, _ = st.ChatID(ctx, "79990000000@s.whatsapp.net", "user")
	byLID, _ = st.ChatID(ctx, "555@lid", "user")
	return s, st, byPhone, byLID, func() {
		t.Helper()
		if id, err := st.ChatID(ctx, "79990000000@s.whatsapp.net", "user", "555@lid"); err != nil || id != byPhone {
			t.Fatalf("слились в %d, %v", id, err)
		}
	}
}

func TestTriageWhatsAppEvents(t *testing.T) {
	s, st, byPhone, byLID, merge := triageWA(t)
	oldProbe := waTriageProbe
	var calls atomic.Int32
	waTriageProbe = func(ctx context.Context, _ *wac.Client, _ wac.Chat) (TriageProbe, error) {
		calls.Add(1)
		return stranger(ctx)
	}
	t.Cleanup(func() { waTriageProbe = oldProbe })
	ctx := context.Background()
	cl := &wac.Client{Store: st}
	event := func(chat, msg int64, fromMe bool) {
		t.Helper()
		ch, err := st.Chat(ctx, chat)
		if err != nil {
			t.Fatal(err)
		}
		waOnEvent(ctx, func() (*config.Settings, error) { return s, nil }, cl, wac.Event{Kind: wac.EventNew, Chat: ch, IDs: []int64{msg}, FromMe: fromMe})
		triageWork.wait()
	}
	group, _ := st.ChatID(ctx, "1@g.us", "group")
	event(group, 1, false)
	if calls.Load() != 0 {
		t.Fatal("группа ушла на проверку")
	}
	event(byLID, 2, false)
	wantTriage(t, s, byLID, triageWaiting)
	merge() // выяснилось, что это один человек: разбор идёт дальше под рабочим номером
	event(byPhone, 3, false)
	if rec := wantTriage(t, s, byPhone, triageWaiting); rec.LastMsgID != 3 || rec.FirstMsgID != 2 || rec.PeerID != byPhone || rec.Alias != triageAlias(byPhone) {
		t.Fatalf("запись после слияния: %+v", rec)
	}
	if triageRec(t, s, byLID) != nil || calls.Load() != 1 {
		t.Fatal("слитый чат завёл второй разбор")
	}
	event(byPhone, 4, true) // владелец с телефона
	wantTriage(t, s, byPhone, triageOwnerTookOver)
}

// Записи под номером и под LID после слияния — один диалог: второй раз не
// активируется, и законченный разбор не обходится.
func TestTriageWhatsAppMerge(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		phone, lid, want TriageStatus
		activated        int
	}{
		{triageWaiting, triageWaiting, triageActive, 1},
		{triageActive, triageWaiting, triageActive, 0},
		{triageOwnerTookOver, triageWaiting, triageOwnerTookOver, 0},
		{triageWaiting, triageOwnerTookOver, triageOwnerTookOver, 0},
		{triageWaiting, triageIgnored, triageIgnored, 0},
		{triageWaiting, triageSpam, triageSpam, 0},
		{triageParked, triageWaiting, triageParked, 0},
		{triageWaiting, triageClient, triageClient, 0},
		// слились с историей, новых сообщений не было
		{triageActive, triageActive, triageActive, 0},
		{triageActive, triageOwnerTookOver, triageOwnerTookOver, 0},
		{triageOwnerTookOver, triageActive, triageOwnerTookOver, 0},
		{triageActive, triageIgnored, triageIgnored, 0},
		{triageSpam, triageActive, triageSpam, 0},
		{triageActive, triageParked, triageParked, 0},
		{triageClient, triageActive, triageClient, 0},
	} {
		t.Run(string(c.phone)+"+"+string(c.lid), func(t *testing.T) {
			s, _, byPhone, byLID, merge := triageWA(t)
			putTriage(t, s,
				&TriageChat{PeerID: byPhone, Status: c.phone, ReadyAt: now, CreatedAt: now},
				&TriageChat{PeerID: byLID, Status: c.lid, ReadyAt: now, CreatedAt: now})
			merge()
			if n := TriagePromoteDue(context.Background(), s, now); n != c.activated {
				t.Fatalf("активировано %d, ждали %d", n, c.activated)
			}
			wantTriage(t, s, byPhone, c.want)
			if triageRec(t, s, byLID) != nil {
				t.Fatal("вторая запись осталась")
			}
			if n := TriagePromoteDue(context.Background(), s, now.Add(time.Hour)); n != 0 {
				t.Fatal("диалог активирован второй раз")
			}
		})
	}
}

// Чаты слились, пока шла проверка: законченный разбор под другим номером
// новую запись завести не даёт.
func TestTriageWhatsAppMergeDuringProbe(t *testing.T) {
	s, _, byPhone, byLID, merge := triageWA(t)
	putTriage(t, s, &TriageChat{PeerID: byPhone, Status: triageOwnerTookOver, CreatedAt: time.Now()})
	TriageOnIncoming(context.Background(), s, byLID, 7, func(ctx context.Context) (TriageProbe, error) {
		merge()
		return stranger(ctx)
	})
	wantTriage(t, s, byPhone, triageOwnerTookOver)
	if triageRec(t, s, byLID) != nil {
		t.Fatal("разбор начат заново под слитым номером")
	}
}

// Единственное сообщение удалили у всех — разбирать нечего; осталось другое —
// диалог ждёт дальше.
func TestTriageWhatsAppRevoked(t *testing.T) {
	check := triageCheck // настоящая: triageEnv её подменит
	s, st, byPhone, byLID, _ := triageWA(t)
	triageCheck = check // вернёт fakeCheck из triageEnv
	waRT.Lock()
	oldClient := waRT.client
	waRT.client = &wac.Client{Store: st}
	waRT.Unlock()
	oldCaughtUp, oldProbe := waCaughtUp, waTriageProbe
	waCaughtUp = func(*wac.Client) bool { return true }
	waTriageProbe = func(ctx context.Context, _ *wac.Client, _ wac.Chat) (TriageProbe, error) { return stranger(ctx) }
	t.Cleanup(func() {
		waCaughtUp, waTriageProbe = oldCaughtUp, oldProbe
		waRT.Lock()
		waRT.client = oldClient
		waRT.Unlock()
	})
	ctx, now := context.Background(), time.Now()
	for _, m := range []wac.Message{{Chat: byPhone, WAID: "A1"}, {Chat: byLID, WAID: "B1"}, {Chat: byLID, WAID: "B2"}} {
		m.Time, m.Text, m.Live = now, "привет", true
		if _, _, err := st.Put(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	st.Delete(ctx, byPhone, "A1", now)
	st.Delete(ctx, byLID, "B1", now)
	putTriage(t, s,
		&TriageChat{PeerID: byPhone, Status: triageWaiting, ReadyAt: now, CreatedAt: now},
		&TriageChat{PeerID: byLID, Status: triageWaiting, ReadyAt: now, CreatedAt: now})
	if n := TriagePromoteDue(ctx, s, now); n != 1 {
		t.Fatalf("активировано %d, ждали 1", n)
	}
	if rec := triageRec(t, s, byPhone); rec != nil {
		t.Fatalf("запись об удалённой переписке: %+v", rec)
	}
	wantTriage(t, s, byLID, triageActive)
}

// ── проверка перед разбором ──────────────────────────────────────────────

func TestTriageRecheck(t *testing.T) {
	for name, c := range map[string]struct {
		probe TriageProbe
		err   error
		want  TriageStatus // пусто — записи не осталось
	}{
		"незнакомец":         {TriageProbe{Eligible: true}, nil, triageActive},
		"владелец ответил":   {TriageProbe{Eligible: true, Outgoing: []int64{200}}, nil, triageOwnerTookOver},
		"ответил и записал":  {TriageProbe{Outgoing: []int64{200}}, nil, triageOwnerTookOver},
		"писал только агент": {TriageProbe{Eligible: true, Outgoing: []int64{100}}, nil, triageActive},
		"стал контактом":     {TriageProbe{}, nil, triageIgnored},
		"новое имя в списке": {TriageProbe{Eligible: true, Username: "Friend"}, nil, triageIgnored},
		"связи ещё нет":      {TriageProbe{}, errTriageOffline, triageWaiting},
		"проверка не вышла":  {TriageProbe{}, errors.New("FLOOD_WAIT"), triageWaiting},
		"переписку удалили":  {TriageProbe{}, errTriageEmpty, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := triageEnv(t)
			s.Chats["friend"] = config.ChatRule{Alias: "friend", Peer: "@friend", Read: true}
			s.ChatOrder = append(s.ChatOrder, "friend")
			box := outbox.New(s.DataDir())
			d, err := box.Create(outbox.CreateOpts{Chat: "triage-5", Text: "ответ", TTLMin: 60})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := box.MarkSent(d.ID, 100, time.Now().UTC().Format(time.RFC3339), outbox.SentMeta{PeerID: 5}); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			putTriage(t, s, &TriageChat{PeerID: 5, Status: triageWaiting, ReadyAt: now, CreatedAt: now})
			fakeCheck(t, c.probe, c.err)
			n := TriagePromoteDue(context.Background(), s, now)
			if (n == 1) != (c.want == triageActive) {
				t.Fatalf("активировано %d", n)
			}
			if c.want == "" {
				if rec := triageRec(t, s, 5); rec != nil {
					t.Fatalf("запись об удалённой переписке: %+v", rec)
				}
				return
			}
			wantTriage(t, s, 5, c.want)
			if c.err == nil {
				return
			}
			// связь появилась — диалог дождался
			fakeCheck(t, TriageProbe{Eligible: true}, nil)
			if n := TriagePromoteDue(context.Background(), s, now.Add(triageRetry)); n != 1 {
				t.Fatal("после сбоя диалог так и не активирован")
			}
		})
	}
}

// Владелец ответил, пока шла проверка перед разбором.
func TestTriageOwnerRepliesDuringRecheck(t *testing.T) {
	s := triageEnv(t)
	now := time.Now()
	putTriage(t, s, &TriageChat{PeerID: 5, Status: triageWaiting, ReadyAt: now, CreatedAt: now})
	triageCheck = func(context.Context, *config.Settings, int64) (TriageProbe, error) { // вернёт fakeCheck из triageEnv
		TriageOnOutgoing(s, 5, false)
		return TriageProbe{Eligible: true}, nil
	}
	if n := TriagePromoteDue(context.Background(), s, now); n != 0 {
		t.Fatal("разбор начат поверх ответа владельца")
	}
	wantTriage(t, s, 5, triageOwnerTookOver)
}

// blockEvents — очередь событий стоит до вызова release.
func blockEvents(t *testing.T) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	triageWork.push(true, func() { <-gate })
	return release
}

// Ответ владельца пришёл во время проверки, но ещё стоит в очереди на запись.
func TestTriageOwnerReplyQueuedDuringRecheck(t *testing.T) {
	// promote — проверка перед разбором, во время которой в чат peer ушло
	// сообщение 900; release — пустить очередь дальше
	promote := func(t *testing.T, s *config.Settings, peer int64) (n int, release func()) {
		t.Helper()
		release = blockEvents(t)
		triageCheck = func(context.Context, *config.Settings, int64) (TriageProbe, error) { // вернёт fakeCheck из triageEnv
			triageOutgoing(s, peer, 900)
			return TriageProbe{Eligible: true}, nil
		}
		return TriagePromoteDue(context.Background(), s, time.Now()), release
	}
	waiting := func(peer int64) *TriageChat {
		now := time.Now()
		return &TriageChat{PeerID: peer, Status: triageWaiting, ReadyAt: now, CreatedAt: now}
	}
	took := func(t *testing.T, s *config.Settings, peer int64, n int, release func()) {
		t.Helper()
		if n != 0 {
			t.Fatalf("активировано %d поверх ответа владельца", n)
		}
		wantTriage(t, s, peer, triageOwnerTookOver)
		release()
		triageWork.wait()
		wantTriage(t, s, peer, triageOwnerTookOver)
		if a, o := auditCount(t, s, "triage_activated"), auditCount(t, s, "triage_owner_took_over"); a != 0 || o != 1 {
			t.Fatalf("в аудите triage_activated %d, triage_owner_took_over %d", a, o)
		}
		if len(triageWork.pendingOwner) != 0 {
			t.Fatalf("остались незаписанные: %v", triageWork.pendingOwner)
		}
	}
	t.Run("владелец", func(t *testing.T) {
		s := triageEnv(t)
		putTriage(t, s, waiting(5))
		n, release := promote(t, s, 5)
		took(t, s, 5, n, release)
	})
	t.Run("под слитым номером", func(t *testing.T) {
		s, _, byPhone, byLID, merge := triageWA(t)
		putTriage(t, s, waiting(byPhone))
		merge()
		n, release := promote(t, s, byLID)
		took(t, s, byPhone, n, release)
	})
	t.Run("агент", func(t *testing.T) {
		s := triageEnv(t)
		box := outbox.New(s.DataDir())
		d, err := box.Create(outbox.CreateOpts{Chat: "triage-5", Text: "ответ", TTLMin: 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := box.MarkSent(d.ID, 900, time.Now().UTC().Format(time.RFC3339), outbox.SentMeta{PeerID: 5}); err != nil {
			t.Fatal(err)
		}
		putTriage(t, s, waiting(5))
		if n, _ := promote(t, s, 5); n != 1 {
			t.Fatal("ответ агента принят за ответ владельца")
		}
	})
}

func TestTriageTelegramProbe(t *testing.T) {
	var calls atomic.Int32
	mine := &tg.Message{ID: 50, PeerID: &tg.PeerUser{UserID: 5}}
	mine.SetOut(true)
	p, err := tgTriageProbe(context.Background(), triageTG(&tg.User{ID: 5, Contact: true}, &calls, mine), 5)
	if err != nil || p.Eligible || len(p.Outgoing) != 1 || p.Outgoing[0] != 50 {
		t.Fatalf("%+v, %v", p, err)
	}
}

// Имя диалога может быть занято чатом белого списка: незнакомец с таким id не
// должен попасть в его ленту.
func TestTriageNeverWritesFeed(t *testing.T) {
	s := triageEnv(t)
	s.Chats["triage-5"] = config.ChatRule{Alias: "triage-5", Peer: int64(77), Read: true}
	s.ChatOrder = append(s.ChatOrder, "triage-5")
	ctx := context.Background()
	TriageOnIncoming(ctx, s, 5, 100, stranger)
	if n := TriagePromoteDue(ctx, s, time.Now().Add(time.Hour)); n != 1 {
		t.Fatalf("активировано %d", n)
	}
	TriageOnIncoming(ctx, s, 5, 101, noProbe(t))
	if last := FeedLast(s, "triage-5"); last != 0 {
		t.Fatalf("в чужую ленту попало %d", last)
	}
}

// Чат открыли по @username, пока диалог ждал.
func TestTriageRuledByNameWhileWaiting(t *testing.T) {
	s := triageEnv(t)
	TriageOnIncoming(context.Background(), s, 5, 1, stranger)
	s.Chats["late"] = config.ChatRule{Alias: "late", Peer: "@Stranger", Read: true}
	s.ChatOrder = append(s.ChatOrder, "late")
	triageCheck = func(context.Context, *config.Settings, int64) (TriageProbe, error) {
		t.Error("проверка в сети не нужна")
		return TriageProbe{Eligible: true}, nil
	}
	if n := TriagePromoteDue(context.Background(), s, time.Now().Add(time.Hour)); n != 0 {
		t.Fatal("чат белого списка стал активным")
	}
	wantTriage(t, s, 5, triageIgnored)
}

// ── очередь ──────────────────────────────────────────────────────────────

// Пачка сообщений одного человека — одна проверка, и последнее не теряется.
func TestTriageQueueCoalesces(t *testing.T) {
	s := triageEnv(t)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	check := func(ctx context.Context) (TriageProbe, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return stranger(ctx)
	}
	ctx := context.Background()
	triageIncoming(ctx, s, 5, 100, check)
	<-started
	for id := 101; id <= 120; id++ {
		triageIncoming(ctx, s, 5, id, check)
	}
	waitEvents(t)
	close(release)
	triageWork.wait()
	if rec := wantTriage(t, s, 5, triageWaiting); calls.Load() != 1 || rec.FirstMsgID != 100 || rec.LastMsgID != 120 {
		t.Fatalf("проверок %d, запись %+v", calls.Load(), rec)
	}
}

// waitEvents — события разобраны (проверки ещё могут идти).
func waitEvents(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	triageWork.push(true, func() { close(done) })
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("очередь стоит")
	}
}

// Проверок не больше предела, остановка службы их обрывает.
func TestTriageQueueBoundedAndCancelled(t *testing.T) {
	s := triageEnv(t)
	s.Triage.RateLimitPerHour = 200
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var running, peak atomic.Int32
	check := func(ctx context.Context) (TriageProbe, error) {
		peak.Store(max(peak.Load(), running.Add(1)))
		defer running.Add(-1)
		<-ctx.Done()
		return TriageProbe{}, ctx.Err()
	}
	const extra = 5
	for peer := int64(1); peer <= triageMaxProbes+extra; peer++ {
		triageIncoming(ctx, s, peer, 1, check)
	}
	waitEvents(t)
	if n := auditCount(t, s, "triage_dropped"); n != extra {
		t.Errorf("сверх предела отброшено %d, ждали %d", n, extra)
	}
	cancel()
	triageWork.wait()
	if n := peak.Load(); n > int32(cap(triageProbeSlots)) {
		t.Errorf("одновременно шло %d проверок", n)
	}
}

// Занятая база не задерживает обработчик событий сети, а ответ владельца не
// теряется и при полной очереди.
func TestTriageEventsDoNotWaitForDB(t *testing.T) {
	s := triageEnv(t)
	now := time.Now()
	putTriage(t, s, &TriageChat{PeerID: 5, Status: triageActive, CreatedAt: now})
	db, err := stateDB(s)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Write(context.Background(), func(*sql.Tx) error {
		done := make(chan struct{})
		go func() {
			for id := range triageMaxEvents + 10 {
				triageIncoming(context.Background(), s, 5, 100+id, noProbe(t))
			}
			triageOutgoing(s, 5, 900)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("обработчик событий ждёт базу")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	triageWork.wait()
	wantTriage(t, s, 5, triageOwnerTookOver)
}

// Проверка перед разбором ждёт места наравне с проверками входящих.
func TestTriageRecheckSharesLimit(t *testing.T) {
	s := triageEnv(t)
	now := time.Now()
	putTriage(t, s, &TriageChat{PeerID: 5, Status: triageWaiting, ReadyAt: now, CreatedAt: now})
	for range cap(triageProbeSlots) {
		triageProbeSlots <- struct{}{}
	}
	var held atomic.Bool
	held.Store(true)
	triageCheck = func(context.Context, *config.Settings, int64) (TriageProbe, error) { // вернёт fakeCheck из triageEnv
		if held.Load() {
			t.Error("проверка началась сверх предела")
		}
		return TriageProbe{Eligible: true}, nil
	}
	done := make(chan int, 1)
	go func() { done <- TriagePromoteDue(context.Background(), s, now) }()
	select {
	case <-done:
		t.Error("проверка не дождалась места")
	case <-time.After(200 * time.Millisecond):
	}
	held.Store(false)
	for range cap(triageProbeSlots) {
		<-triageProbeSlots
	}
	if !t.Failed() {
		if n := <-done; n != 1 {
			t.Fatalf("активировано %d", n)
		}
	}
}

// Срок проверки идёт с прихода события, а не с начала самой проверки.
func TestTriageProbeDeadlineFromEnqueue(t *testing.T) {
	s := triageEnv(t)
	release := blockEvents(t)
	var deadline time.Time
	triageIncoming(context.Background(), s, 5, 100, func(ctx context.Context) (TriageProbe, error) {
		deadline, _ = ctx.Deadline()
		return stranger(ctx)
	})
	limit := time.Now().Add(triageProbeTimeout)
	time.Sleep(50 * time.Millisecond)
	release()
	triageWork.wait()
	if deadline.IsZero() || deadline.After(limit) {
		t.Fatalf("срок %v, ждали не позже %v", deadline, limit)
	}
}

func TestTriageArchiveUnsupportedInMax(t *testing.T) {
	s := triageEnv(t)
	s.Network = config.NetMAX
	var bad *Bad
	if err := TriageArchiveChat(context.Background(), s, 60); !errors.As(err, &bad) {
		t.Fatalf("архив MAX: %v", err)
	}
}
