package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gotd/td/tg"

	"tgagent/internal/bot"
	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/tgc"
)

const spoilerPeer = int64(-100123)

func spoilerEnt(text, sub string) *tg.MessageEntitySpoiler {
	i := strings.Index(text, sub)
	return &tg.MessageEntitySpoiler{Offset: len(utf16.Encode([]rune(text[:i]))), Length: len(utf16.Encode([]rune(sub)))}
}

func secretMsg() *tgc.MessageT {
	text := "Убийца — <дворецкий> 😀"
	return &tgc.MessageT{ID: 7, Date: 1700000000, PeerID: &tg.PeerChannel{ChannelID: 123}, FromID: &tg.PeerUser{UserID: 42},
		Message: text, Entities: []tg.MessageEntityClass{spoilerEnt(text, "<дворецкий> 😀")}}
}

// spoilerEnv — окружение с подменёнными Telegram и Bot API: сообщения
// чата «test» и записанные карточки.
func spoilerEnv(t *testing.T, msgs ...tg.MessageClass) (*config.Settings, *[]*accessRequest, *[]*accessRequest) {
	t.Helper()
	s := watchEnv(t)
	s.BotToken, s.ApprovalChatID, s.ApprovalTimeoutSec = "1:x", 1, 5
	oldFetch, oldSend, oldFinish, oldTell, oldPin := fetchSpoilerMessages, sendAccessCard, finishAccessCard, tellAgentAccess, pinBot
	pinBot = func(context.Context, *config.Settings, string, any, any) error { return nil }
	t.Cleanup(func() {
		accessTells.Wait()
		fetchSpoilerMessages, sendAccessCard, finishAccessCard, tellAgentAccess, pinBot = oldFetch, oldSend, oldFinish, oldTell, oldPin
	})
	fetchSpoilerMessages = func(_ context.Context, _ *config.Settings, rule config.ChatRule, _ bool, ids []int) (int64, *tgc.Batch, error) {
		if rule.Alias != "test" {
			t.Fatalf("чат %q", rule.Alias)
		}
		b := &tgc.Batch{Users: map[int64]*tg.User{42: {ID: 42, FirstName: "Аня"}}, Chats: map[int64]tg.ChatClass{}}
		for _, id := range ids {
			for _, m := range msgs {
				if m.GetID() == id {
					b.Messages = append(b.Messages, m)
				}
			}
		}
		return spoilerPeer, b, nil
	}
	var cards, told []*accessRequest
	sendAccessCard = func(_ context.Context, _ *config.Settings, r *accessRequest, _ *config.ChatRule) (int64, error) {
		cp := *r
		cards = append(cards, &cp)
		return 77, nil
	}
	finishAccessCard = func(context.Context, *config.Settings, *accessRequest, string) bool { return true }
	tellAgentAccess = func(_ context.Context, r *accessRequest) bool {
		cp := *r
		told = append(told, &cp)
		return true
	}
	return s, &cards, &told
}

func press(t *testing.T, s *config.Settings, data string, from int64) {
	t.Helper()
	token := s.BotToken
	s.BotToken = "" // ответы на нажатие — мимо настоящего Bot API
	defer func() { s.BotToken = token }()
	q := &bot.CallbackQuery{ID: "q", Data: data}
	q.From.ID = from
	if err := HandleCallback(context.Background(), s, q); err != nil {
		t.Fatal(err)
	}
	accessTells.Wait()
}

// Полный путь: запрос → HTML-карточка со спойлером под <tg-spoiler> →
// кнопка владельца → согласие в базе → tg_wait_access → перечитанное
// сообщение открыто; правка сообщения согласие снимает.
func TestSpoilerRequestCycle(t *testing.T) {
	m := secretMsg()
	plain := &tgc.MessageT{ID: 8, PeerID: &tg.PeerChannel{ChannelID: 123}, Message: "без спойлеров"}
	s, cards, told := spoilerEnv(t, m, plain)
	ctx := context.Background()

	out, err := RequestSpoiler(ctx, s, "test", []int{8, 7}, "проверить версию следствия")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := out.Get("request_id")
	if st, _ := out.Get("status"); st != accessPending || id == nil {
		t.Fatalf("запрос: %s", omap.Pretty(out))
	}
	if ids, _ := out.Get("message_ids"); len(ids.([]int)) != 1 || ids.([]int)[0] != 7 {
		t.Fatalf("message_ids: %v", ids)
	}
	if sk, _ := out.Get("skipped"); len(sk.([]int)) != 1 || sk.([]int)[0] != 8 {
		t.Fatalf("skipped: %v", sk)
	}
	if strings.Contains(omap.Pretty(out), "дворецкий") {
		t.Fatal("ответ агенту выдал спойлер")
	}
	if len(*cards) != 1 {
		t.Fatalf("карточек: %d", len(*cards))
	}
	r := (*cards)[0]
	card := spoilerCardHTML(r, "")
	for _, want := range []string{"🙈 <b>Запрос на просмотр спойлера</b>", "<tg-spoiler>&lt;дворецкий&gt; 😀</tg-spoiler>",
		"проверить версию следствия", "<b>#7</b> · Аня"} {
		if !strings.Contains(card, want) {
			t.Fatalf("в карточке нет %q:\n%s", want, card)
		}
	}
	kb := accessKeyboard(s, r)["inline_keyboard"].([][]map[string]string)
	if len(kb) != 2 || kb[0][0]["callback_data"] != "a:"+r.ID+":ok" || kb[1][0]["callback_data"] != "a:"+r.ID+":no" ||
		kb[0][0]["text"] != "👁 Открыть спойлер" {
		t.Fatalf("кнопки: %v", kb)
	}
	if done := spoilerCardHTML(r, "✅ **Спойлеры открыты**"); !strings.HasSuffix(done, "✅ <b>Спойлеры открыты</b>") {
		t.Fatalf("итог карточки: %s", done)
	}

	// повтор — тот же запрос, без второй карточки
	again, err := RequestSpoiler(ctx, s, "test", []int{7}, "ещё раз")
	if err != nil {
		t.Fatal(err)
	}
	if id2, _ := again.Get("request_id"); id2 != id || len(*cards) != 1 {
		t.Fatalf("дубль: %v, карточек %d", id2, len(*cards))
	}
	allow := spoilerAllowFunc(s, spoilerPeer)
	if allow(m) {
		t.Fatal("открыто до решения")
	}

	press(t, s, "a:"+r.ID+":ok", 2) // чужое нажатие — мимо
	if allow(m) || loadAccess(s)[r.ID].Status != accessPending {
		t.Fatal("чужое нажатие открыло спойлер")
	}
	press(t, s, "a:"+r.ID+":ok", 1)
	if got := loadAccess(s)[r.ID]; got.Status != accessGranted || !strings.Contains(got.Result, "Спойлеры открыты") {
		t.Fatalf("решение: %+v", got)
	}
	if !allow(m) {
		t.Fatal("согласие не записано")
	}
	if len(*told) != 1 || !strings.Contains(spoilerDecisionText(s, (*told)[0]), "ids=[7]") {
		t.Fatalf("агенту: %d", len(*told))
	}

	res, err := WaitAccess(ctx, s, r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := res.Get("status"); st != accessGranted {
		t.Fatalf("wait: %s", omap.Pretty(res))
	}
	if sc, _ := res.Get("scope"); sc != scopeSpoiler {
		t.Fatalf("scope: %v", sc)
	}

	// перечитанное — открыто
	c := &tgc.Conn{Peers: tgc.LoadPeers("")}
	read := c.SerializeWithSpoilers(m, &tgc.Batch{}, allow)
	if text, _ := read.Get("text"); text != m.Message {
		t.Fatalf("перечитанное: %v", text)
	}
	if v, _ := read.Get("spoiler_revealed"); v != true {
		t.Fatal("нет spoiler_revealed")
	}
	// уже открыто — без новой карточки
	if st, _ := mustSpoiler(t, s, []int{7}).Get("status"); st != "already_granted" || len(*cards) != 1 {
		t.Fatalf("already_granted: %v", st)
	}

	// агенту из контейнера — никогда
	remote := *s
	remote.Agent = &config.Agent{}
	if spoilerAllowFunc(&remote, spoilerPeer)(m) {
		t.Fatal("контейнер видит спойлер")
	}
	// правка сообщения — согласие больше не действует
	edited := secretMsg()
	edited.SetEditDate(1700000100)
	if allow(edited) {
		t.Fatal("правка не сняла согласие")
	}
	if v, _ := c.SerializeWithSpoilers(edited, &tgc.Batch{}, allow).Get("spoiler_hidden"); v != true {
		t.Fatal("правленое сообщение открыто")
	}
	// другой чат с тем же номером сообщения — не открыт
	if spoilerAllowFunc(s, -100999)(m) {
		t.Fatal("согласие перешло на другой чат")
	}
}

func mustSpoiler(t *testing.T, s *config.Settings, ids []int) *omap.Map {
	t.Helper()
	out, err := RequestSpoiler(context.Background(), s, "test", ids, "нужно")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSpoilerRequestDenied(t *testing.T) {
	m := secretMsg()
	s, cards, _ := spoilerEnv(t, m)
	mustSpoiler(t, s, []int{7})
	r := (*cards)[0]
	press(t, s, "a:"+r.ID+":no", 1)
	if got := loadAccess(s)[r.ID]; got.Status != accessDenied {
		t.Fatalf("отказ: %+v", got)
	}
	if spoilerAllowFunc(s, spoilerPeer)(m) {
		t.Fatal("отказ открыл спойлер")
	}
	db, err := stateDB(s)
	if err != nil {
		t.Fatal(err)
	}
	if all, err := spoilerTab.All(context.Background(), db.Q()); err != nil || len(all) != 0 {
		t.Fatalf("согласия после отказа: %v %v", all, err)
	}
	res, err := WaitAccess(context.Background(), s, r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := res.Get("status"); st != accessDenied {
		t.Fatalf("wait: %v", st)
	}
	if w := spoilerWaitResult(s, &accessRequest{ID: "w", Status: accessPending, Alias: "test"}); func() bool { st, _ := w.Get("status"); return st != "waiting" }() {
		t.Fatal("ждущий — не waiting")
	}
}

func TestSpoilerRequestValidation(t *testing.T) {
	m := secretMsg()
	plain := &tgc.MessageT{ID: 8, PeerID: &tg.PeerChannel{ChannelID: 123}, Message: "без спойлеров"}
	s, cards, _ := spoilerEnv(t, m, plain)
	ctx := context.Background()
	bad := func(ids []int, reason string) {
		t.Helper()
		var b *Bad
		if _, err := RequestSpoiler(ctx, s, "test", ids, reason); !errors.As(err, &b) {
			t.Fatalf("%v %q: ждали Bad, получили %v", ids, reason, err)
		}
	}
	bad([]int{7}, " ")
	bad(nil, "r")
	bad([]int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, "r")
	bad([]int{7, 7}, "r")
	bad([]int{0}, "r")
	bad([]int{-7}, "r")
	bad([]int{8}, "r") // спойлеров нет — владельца не беспокоим
	if len(*cards) != 0 {
		t.Fatal("карточка без спойлеров")
	}
	var nf *Denied
	if _, err := RequestSpoiler(ctx, s, "нет-такого", []int{7}, "r"); err == nil {
		t.Fatal("чат вне списка")
	}
	remote := *s
	remote.Agent = &config.Agent{}
	if _, err := RequestSpoiler(ctx, &remote, "test", []int{7}, "r"); !errors.As(err, &nf) {
		t.Fatalf("контейнер: %v", err)
	}
	s.BotToken = ""
	bad([]int{7}, "r")
}

func TestSearchHitInSpoiler(t *testing.T) {
	text := "пароль: 12345"
	m := &tgc.MessageT{ID: 1, Message: text, Entities: []tg.MessageEntityClass{spoilerEnt(text, "12345")}}
	no := func(tg.MessageClass) bool { return false }
	if !searchHitInSpoiler(m, "12345", no) || searchHitInSpoiler(m, "Пароль", no) {
		t.Fatal("оракул поиска")
	}
	if searchHitInSpoiler(m, "12345", func(tg.MessageClass) bool { return true }) {
		t.Fatal("открытое скрыто из поиска")
	}
	if searchHitInSpoiler(&tgc.MessageT{ID: 2, Message: "12345"}, "12345", no) {
		t.Fatal("обычное скрыто из поиска")
	}
}

func TestSpoilerDeniedHint(t *testing.T) {
	s := watchEnv(t)
	rule := s.Chats["test"]
	var d *Denied
	err := spoilerDenied(&tgc.SpoilerDenied{ID: 5}, s, rule, 5)
	if !errors.As(err, &d) || !strings.Contains(d.Msg, `tg_request_spoiler(chat="test", message_ids=[5]`) {
		t.Fatalf("подсказка: %v", err)
	}
	remote := *s
	remote.Agent = &config.Agent{}
	if err := spoilerDenied(&tgc.SpoilerDenied{ID: 5}, &remote, rule, 5); !errors.As(err, &d) || strings.Contains(d.Msg, "tg_request_spoiler") {
		t.Fatalf("контейнер: %v", err)
	}
	other := errors.New("x")
	if spoilerDenied(other, s, rule, 5) != other {
		t.Fatal("чужая ошибка подменена")
	}
}

// Карточка — меньше 4000 символов и с целыми тегами при 10 длинных сообщениях.
func TestSpoilerCardLimit(t *testing.T) {
	long := strings.Repeat("<&>", 2000)
	r := &accessRequest{ID: "x", Title: strings.Repeat("Ч", 500), Reason: strings.Repeat("&", 3000)}
	for i := 1; i <= maxSpoilerIDs; i++ {
		m := &tgc.MessageT{ID: i, Message: long, Entities: []tg.MessageEntityClass{&tg.MessageEntitySpoiler{Offset: 10, Length: 5000}}}
		r.Spoilers = append(r.Spoilers, spoilerItem{MsgID: i, Author: strings.Repeat("А", 300), Date: "01.01.2026 10:00",
			PreviewHTML: tgc.SpoilerPreviewHTML(m, max(40, (3000-210*maxSpoilerIDs)/maxSpoilerIDs)), MediaSpoiler: true,
			MediaLabel: "file:" + strings.Repeat("ф", 300)})
	}
	card := spoilerCardHTML(r, "✅ **Спойлеры открыты** — агент увидит эти сообщения целиком, пока их не поправят.")
	if n := utf8.RuneCountInString(card); n >= 4000 {
		t.Fatalf("карточка %d символов", n)
	}
	if strings.Count(card, "<tg-spoiler>") != strings.Count(card, "</tg-spoiler>") {
		t.Fatal("разорван tg-spoiler")
	}
}

type spoilerReader struct{ m *tgc.MessageT }

func (r spoilerReader) Message(context.Context, tgc.Target, int) (tg.MessageClass, *tgc.Batch, error) {
	return r.m, &tgc.Batch{}, nil
}

// Снимок для черновика удаления (агенту и в карточку) не выдаёт спойлер.
func TestDeleteSnapshotMasksSpoiler(t *testing.T) {
	m := secretMsg()
	m.Out = true
	target := tgc.Target{Kind: "channel", ID: 123}
	got, err := inspectDeleteTarget(context.Background(), spoilerReader{m}, target, 7, nil)
	if err != nil || strings.Contains(got, "дворецкий") || !strings.Contains(got, tgc.SpoilerMask) {
		t.Fatalf("снимок: %q %v", got, err)
	}
	got, err = inspectDeleteTarget(context.Background(), spoilerReader{m}, target, 7, func(tg.MessageClass) bool { return true })
	if err != nil || got != m.Message {
		t.Fatalf("открытый снимок: %q %v", got, err)
	}
}
