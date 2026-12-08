package core

// Тесты к замечаниям ревью TG-58 (раунд 1).

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/gotd/td/tg"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

// P1.1: служебное сообщение «добавлены пункты» со спойлером — запрос,
// карточка с <tg-spoiler> и согласие по его отпечатку.
func TestSpoilerRequestServiceTodoAppend(t *testing.T) {
	item := "Купить: часы Rolex"
	svc := &tg.MessageService{ID: 9, Date: 1700000000, PeerID: &tg.PeerChannel{ChannelID: 123}, FromID: &tg.PeerUser{UserID: 42},
		Action: &tg.MessageActionTodoAppendTasks{List: []tg.TodoItem{{ID: 1,
			Title: tg.TextWithEntities{Text: item, Entities: []tg.MessageEntityClass{spoilerEnt(item, "часы Rolex")}}}}}}
	s, cards, _ := spoilerEnv(t, svc)
	out := mustSpoiler(t, s, []int{9})
	if strings.Contains(omap.Pretty(out), "Rolex") || len(*cards) != 1 {
		t.Fatalf("запрос: %s", omap.Pretty(out))
	}
	r := (*cards)[0]
	card := spoilerCardHTML(r, "")
	if !strings.Contains(card, "<tg-spoiler>часы Rolex</tg-spoiler>") || !strings.Contains(card, "<b>#9</b> · Аня") ||
		!strings.Contains(card, ".11.2023") {
		t.Fatalf("карточка:\n%s", card)
	}
	allow := spoilerAllowFunc(s, spoilerPeer)
	if allow(svc) {
		t.Fatal("открыто до решения")
	}
	press(t, s, "a:"+r.ID+":ok", 1)
	if !allow(svc) {
		t.Fatal("согласие на служебное не записано")
	}
	c := &tgc.Conn{Peers: tgc.LoadPeers("")}
	if s := omap.Pretty(c.SerializeWithSpoilers(svc, &tgc.Batch{}, allow)); !strings.Contains(s, "Rolex") {
		t.Fatalf("открытое служебное: %s", s)
	}
}

// P1.2: находки под спойлером не вытесняют открытые — поиск добирает страницы.
func TestSearchHistoryRefills(t *testing.T) {
	msg := func(id int) tg.MessageClass {
		if id >= 99 { // свежие находки — только по спойлеру
			text := "x тайна"
			return &tgc.MessageT{ID: id, Message: text, Entities: []tg.MessageEntityClass{spoilerEnt(text, "тайна")}}
		}
		return &tgc.MessageT{ID: id, Message: fmt.Sprintf("тайна %d", id)}
	}
	var calls []string
	old := historyPage
	t.Cleanup(func() { historyPage = old })
	historyPage = func(_ context.Context, _ *tgc.Conn, _ tgc.Target, limit, before int, _ ReadOpts) (*tgc.Batch, error) {
		calls = append(calls, fmt.Sprintf("%d<%d", limit, before))
		b := &tgc.Batch{Users: map[int64]*tg.User{}, Chats: map[int64]tg.ChatClass{}}
		for id := 100; id > 80 && len(b.Messages) < limit; id-- {
			if before == 0 || id < before {
				b.Messages = append(b.Messages, msg(id))
			}
		}
		return b, nil
	}
	no := func(tg.MessageClass) bool { return false }
	b, err := searchHistory(context.Background(), nil, tgc.Target{}, ReadOpts{Search: "тайна"}, 5, no)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, m := range b.Messages {
		ids = append(ids, m.GetID())
	}
	if fmt.Sprint(ids) != "[98 97 96 95 94]" || strings.Join(calls, ",") != "5<0,2<96" {
		t.Fatalf("выдача %v, страницы %v", ids, calls)
	}
	// владелец открыл — ничего не отбрасывается и не добирается
	calls = nil
	b, _ = searchHistory(context.Background(), nil, tgc.Target{}, ReadOpts{Search: "тайна"}, 5, func(tg.MessageClass) bool { return true })
	if len(b.Messages) != 5 || len(calls) != 1 || b.Messages[0].GetID() != 100 {
		t.Fatalf("открытые: %d, %v", len(b.Messages), calls)
	}
	// без поиска — одна страница как есть
	calls = nil
	b, _ = searchHistory(context.Background(), nil, tgc.Target{}, ReadOpts{}, 5, no)
	if len(b.Messages) != 5 || len(calls) != 1 {
		t.Fatalf("история: %d, %v", len(b.Messages), calls)
	}
	// предел страниц: всё скрыто — не листаем бесконечно
	calls = nil
	historyPage = func(_ context.Context, _ *tgc.Conn, _ tgc.Target, limit, before int, _ ReadOpts) (*tgc.Batch, error) {
		calls = append(calls, "p")
		b := &tgc.Batch{}
		start := 1000000
		if before != 0 {
			start = before - 1
		}
		for i := 0; i < limit; i++ {
			text := "x тайна"
			b.Messages = append(b.Messages, &tgc.MessageT{ID: start - i, Message: text,
				Entities: []tg.MessageEntityClass{spoilerEnt(text, "тайна")}})
		}
		return b, nil
	}
	b, _ = searchHistory(context.Background(), nil, tgc.Target{}, ReadOpts{Search: "тайна"}, 5, no)
	if len(b.Messages) != 0 || len(calls) != maxSearchPages {
		t.Fatalf("предел: %d сообщений, %d страниц", len(b.Messages), len(calls))
	}
}

// P1.4: снимок для удаления и карточка не называют файл под спойлером.
func TestSpoilerMediaNameHidden(t *testing.T) {
	m := &tgc.MessageT{ID: 7, Out: true, PeerID: &tg.PeerChannel{ChannelID: 123},
		Media: &tg.MessageMediaDocument{Spoiler: true, Document: &tg.Document{ID: 5, Size: 10, MimeType: "application/pdf",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "секретный-план.pdf"}}}}}
	target := tgc.Target{Kind: "channel", ID: 123}
	got, err := inspectDeleteTarget(context.Background(), spoilerReader{m}, target, 7, nil)
	if err != nil || got != "[медиа под спойлером]" {
		t.Fatalf("снимок: %q %v", got, err)
	}
	got, _ = inspectDeleteTarget(context.Background(), spoilerReader{m}, target, 7, func(tg.MessageClass) bool { return true })
	if !strings.Contains(got, "секретный-план.pdf") {
		t.Fatalf("открытый снимок: %q", got)
	}
	s, cards, _ := spoilerEnv(t, m)
	mustSpoiler(t, s, []int{7})
	card := spoilerCardHTML((*cards)[0], "")
	if !strings.Contains(card, "<tg-spoiler>file:секретный-план.pdf</tg-spoiler>") {
		t.Fatalf("имя файла в карточке открыто:\n%s", card)
	}
}

// P1.7: черновик голосования до TG-58 не отдаёт агенту вопрос и варианты.
func TestListDraftsHidesUnmaskedVote(t *testing.T) {
	s := watchEnv(t)
	box := outbox.New(s.DataDir())
	for _, v := range []*outbox.VoteSpec{
		{MessageID: 1, Options: []int{0}, Question: "Кто убийца? Дворецкий", Labels: []string{"Дворецкий"}},
		{MessageID: 2, Options: []int{1}, Question: "Вопрос " + tgc.SpoilerMask, Labels: []string{"Да"}, SpoilersMasked: true},
	} {
		if _, err := box.Create(outbox.CreateOpts{Chat: "test", TTLMin: 10, Vote: v}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := ListDrafts(s, "")
	if err != nil {
		t.Fatal(err)
	}
	got := omap.Pretty(list)
	if strings.Contains(got, "Дворецкий") || !strings.Contains(got, `"message_id": 1`) {
		t.Fatalf("старый черновик:\n%s", got)
	}
	if !strings.Contains(got, "Вопрос "+tgc.SpoilerMask) || !strings.Contains(got, `"Да"`) {
		t.Fatalf("новый черновик:\n%s", got)
	}
}

type spoilerBotFather struct{ fakeBotFather }

func (f *spoilerBotFather) BotDialog(_ context.Context, _ tgc.Target, steps []string, _ func(string) bool) (int, []tgc.BotReply, error) {
	return 1, []tgc.BotReply{{Step: steps[0], ID: 100, Text: "Sorry, пароль 12345 неверен",
		Shown: "Sorry, пароль " + tgc.SpoilerMask + " неверен"}}, nil
}

// P1.7: ответы BotFather агенту — со спойлерами под маской.
func TestBotFatherRepliesMasked(t *testing.T) {
	s := botTestEnv(t)
	d := &outbox.Draft{ID: "d1", Bot: &outbox.BotSpec{Action: "setname", Bot: "@fresh_bot", Value: "x"}}
	_, err := runBotOp(context.Background(), s, &spoilerBotFather{}, tgc.Target{}, d)
	if err == nil || strings.Contains(err.Error(), "12345") || !strings.Contains(err.Error(), tgc.SpoilerMask) {
		t.Fatalf("ошибка агенту: %v", err)
	}
	if r := botOpResult(s, "d1"); strings.Contains(string(r), "12345") {
		t.Fatalf("botfather_replies: %s", r)
	}
	if (tgc.BotReply{Text: "a"}).Visible() != "a" || (tgc.BotReply{Text: "a", Shown: "b"}).Visible() != "b" {
		t.Fatal("Visible")
	}
}

// P2.2: одновременные одинаковые запросы — одна карточка.
func TestSpoilerRequestConcurrentDedup(t *testing.T) {
	m := secretMsg()
	s, _, _ := spoilerEnv(t, m)
	var (
		mu    sync.Mutex
		cards int
	)
	sendAccessCard = func(context.Context, *config.Settings, *accessRequest, *config.ChatRule) (int64, error) {
		mu.Lock()
		cards++
		mu.Unlock()
		return 77, nil
	}
	var wg sync.WaitGroup
	ids := make([]any, 6)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := RequestSpoiler(context.Background(), s, "test", []int{7}, "нужно")
			if err != nil {
				t.Error(err)
				return
			}
			ids[i], _ = out.Get("request_id")
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] || id == nil {
			t.Fatalf("разные запросы: %v", ids)
		}
	}
	if cards != 1 {
		t.Fatalf("карточек: %d", cards)
	}
	n := 0
	for _, r := range loadAccess(s) {
		if r.Scope == scopeSpoiler {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("запросов в базе: %d", n)
	}
}
