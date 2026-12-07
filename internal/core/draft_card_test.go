package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
)

// cardFake — подставной Bot API для карточек черновика: что показано и
// закреплено (пишут фоновые досылки — под мьютексом).
type cardFake struct {
	mu        sync.Mutex
	shown     []string // итоги в карточке
	pinned    []int64  // закреплённые карточки
	scheduled int      // вызовы scheduleLocal
}

func (f *cardFake) get() (shown []string, pinned []int64, scheduled int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.shown...), append([]int64(nil), f.pinned...), f.scheduled
}

// cardEnv — профиль во временном каталоге с ботом подтверждений, у которого
// карточку отдаёт send. Досылки в стороне дожидаются до возврата config.Root
// (release — отпустить висящий бот перед этим, если тест упал раньше).
func cardEnv(t *testing.T, send func(ctx context.Context, d *outbox.Draft) (int64, error), release func()) (*config.Settings, *cardFake) {
	t.Helper()
	s := watchEnv(t)
	s.BotToken, s.ApprovalChatID, s.AutoSendDelaySec = "test-token", 42, 10
	f := &cardFake{}
	oldSend, oldRefresh, oldSched, oldSpawn, oldWait, oldPin, oldFinish, oldSvc, oldRetry, oldPoll :=
		sendDraftCard, refreshDraftCard, scheduleLocal, spawnSendCardFn, draftCardWait, pinBot, finishCard, inService, attachCardRetry, cardPollInterval
	inService = func() bool { return true }
	attachCardRetry = time.Millisecond
	cardPollInterval = 10 * time.Millisecond
	sendDraftCard = func(ctx context.Context, _ *config.Settings, d *outbox.Draft, _, _ string) (int64, error) {
		return send(ctx, d)
	}
	scheduleLocal = func(*config.Settings, *outbox.Draft) {
		f.mu.Lock()
		f.scheduled++
		f.mu.Unlock()
	}
	draftCardWait = 200 * time.Millisecond
	pinBot = func(_ context.Context, _ *config.Settings, method string, payload any, _ any) error {
		if method == "pinChatMessage" {
			f.mu.Lock()
			f.pinned = append(f.pinned, payload.(map[string]any)["message_id"].(int64))
			f.mu.Unlock()
		}
		return nil
	}
	finishCard = func(_ context.Context, _ *config.Settings, _ int64, _ *outbox.Draft, _, status, _ string) bool {
		f.mu.Lock()
		f.shown = append(f.shown, status)
		f.mu.Unlock()
		return true
	}
	t.Cleanup(func() {
		if release != nil {
			release()
		}
		lateCards.Wait() // фоновые досылки — до того, как watchEnv вернёт config.Root
		sendDraftCard, refreshDraftCard, scheduleLocal, spawnSendCardFn, draftCardWait, pinBot, finishCard, inService, attachCardRetry, cardPollInterval =
			oldSend, oldRefresh, oldSched, oldSpawn, oldWait, oldPin, oldFinish, oldSvc, oldRetry, oldPoll
	})
	return s, f
}

// hangingBot — Bot API, который не отвечает, пока не отпустят release;
// before — что случится, пока он молчит.
func hangingBot(id int64, before func(d *outbox.Draft)) (send func(context.Context, *outbox.Draft) (int64, error), release func()) {
	ch := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(ch) }) }
	return func(_ context.Context, d *outbox.Draft) (int64, error) {
		if before != nil {
			before(d)
		}
		<-ch
		return id, nil
	}, release
}

func newCardDraft(t *testing.T, s *config.Settings, auto bool) *outbox.Draft {
	t.Helper()
	opts := outbox.CreateOpts{Chat: "test", Text: "привет", TTLMin: 60}
	if auto {
		at := time.Now().Add(time.Duration(s.AutoSendDelaySec) * time.Second)
		opts.SendAt = &at
	}
	d, err := outbox.New(s.DataDir()).Create(opts)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func runFinish(t *testing.T, s *config.Settings, d *outbox.Draft, auto bool) *omap.Map {
	t.Helper()
	start := time.Now()
	out, err := finishDraft(context.Background(), s, config.ChatRule{Alias: "test", Title: "Тест"}, d,
		omap.New().Set("draft_id", d.ID), "", auto)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("finishDraft ждал Bot API %v (бюджет %v)", took, draftCardWait)
	}
	if id, _ := out.Get("draft_id"); id != d.ID {
		t.Fatalf("draft_id: %v", id)
	}
	return out
}

func outVal(out *omap.Map, k string) any { v, _ := out.Get(k); return v }

func waitLate(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() { lateCards.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("досылка карточки не завершилась")
	}
}

func onlyDraft(t *testing.T, s *config.Settings) *outbox.Draft {
	t.Helper()
	all, err := outbox.New(s.DataDir()).List("")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("черновиков %d, ждали ровно один (без повтора)", len(all))
	}
	return all[0]
}

// Автоотправка, Bot API висит: ответ агенту — сразу, с draft_id и свежим
// статусом; автоотправка поставлена, не дожидаясь карточки; запоздалая
// карточка прикрепляется, итога и закрепления у ждущего черновика нет.
func TestDraftCardAutoSlowBot(t *testing.T) {
	send, release := hangingBot(77, nil)
	s, f := cardEnv(t, send, release)
	d := newCardDraft(t, s, true)
	out := runFinish(t, s, d, true)
	if outVal(out, "status") != outbox.Scheduled || outVal(out, "card_sent") != false || outVal(out, "card_pending") != true {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	if !strings.Contains(outVal(out, "next_step").(string), "tg_cancel_draft") {
		t.Fatalf("next_step: %v", outVal(out, "next_step"))
	}
	if _, _, n := f.get(); n != 1 {
		t.Fatalf("scheduleLocal вызван %d раз, пока карточка висит", n)
	}
	release()
	waitLate(t)
	got := onlyDraft(t, s)
	if got.BotMessageID == nil || *got.BotMessageID != 77 || got.Status != outbox.Scheduled {
		t.Fatalf("после запоздалой карточки: card=%v status=%s", got.BotMessageID, got.Status)
	}
	if shown, pinned, _ := f.get(); len(shown) != 0 || len(pinned) != 0 {
		t.Fatalf("лишнее: итоги %q, закрепления %v", shown, pinned)
	}
}

// Автоотправка ушла раньше, чем Bot API ответил: запоздалая карточка
// прикрепляется и сразу получает итог «Отправлено» (без кнопки «Отменить»).
func TestDraftCardAutoSentBeforeCard(t *testing.T) {
	send, release := hangingBot(77, nil)
	s, f := cardEnv(t, send, release)
	d := newCardDraft(t, s, true)
	out := runFinish(t, s, d, true)
	if outVal(out, "card_pending") != true {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	box := outbox.New(s.DataDir())
	if _, err := box.Approve(d.ID, "auto_send"); err != nil {
		t.Fatal(err)
	}
	if _, err := box.MarkSent(d.ID, 5, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	release()
	waitLate(t)
	got := onlyDraft(t, s)
	if got.BotMessageID == nil || *got.BotMessageID != 77 || got.CardDue {
		t.Fatalf("карточка: id=%v CardDue=%v", got.BotMessageID, got.CardDue)
	}
	if shown, _, _ := f.get(); len(shown) != 1 || !strings.HasPrefix(shown[0], "✅") {
		t.Fatalf("итог в карточке: %q", shown)
	}
}

// Черновик отменили, пока карточку слали: агент видит свежий статус
// (cancelled), а не «scheduled», карточка получает «Отменено».
func TestDraftCardAutoCancelledMeanwhile(t *testing.T) {
	var s *config.Settings
	send, release := hangingBot(77, func(d *outbox.Draft) {
		if _, err := outbox.New(s.DataDir()).Cancel(d.ID, "test"); err != nil {
			t.Error(err)
		}
	})
	s, f := cardEnv(t, send, release)
	d := newCardDraft(t, s, true)
	out := runFinish(t, s, d, true)
	if outVal(out, "status") != outbox.Cancelled || outVal(out, "card_pending") != true {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	if next := outVal(out, "next_step").(string); !strings.Contains(next, "cancelled") || strings.Contains(next, "tg_cancel_draft") {
		t.Fatalf("next_step: %s", next)
	}
	release()
	waitLate(t)
	if shown, _, _ := f.get(); len(shown) != 1 || !strings.HasPrefix(shown[0], "✋") {
		t.Fatalf("итог в карточке: %q", shown)
	}
}

// Ручное подтверждение, Bot API висит: draft_id и pending сразу, честный
// next_step без согласия; запоздалая карточка прикрепляется и закрепляется,
// черновик ждёт владельца, отмена работает.
func TestDraftCardApprovalLate(t *testing.T) {
	send, release := hangingBot(77, nil)
	s, f := cardEnv(t, send, release)
	s.SendPolicy = "bot_approval"
	d := newCardDraft(t, s, false)
	out := runFinish(t, s, d, false)
	if outVal(out, "status") != outbox.Pending || outVal(out, "card_sent") != false || outVal(out, "card_pending") != true {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	next := outVal(out, "next_step").(string)
	if !strings.Contains(next, "tg_wait_approval") || !strings.Contains(next, "approve "+d.ID+" --send") {
		t.Fatalf("next_step: %s", next)
	}
	release()
	waitLate(t)
	got := onlyDraft(t, s)
	if got.Status != outbox.Pending || got.ApprovedAt != nil || got.BotMessageID == nil || *got.BotMessageID != 77 {
		t.Fatalf("после запоздалой карточки: status=%s approved=%v card=%v", got.Status, got.ApprovedAt, got.BotMessageID)
	}
	if shown, pinned, _ := f.get(); len(pinned) != 1 || pinned[0] != 77 || len(shown) != 0 {
		t.Fatalf("закреплено %v, итоги %q", pinned, shown)
	}
	if c, err := outbox.New(s.DataDir()).Cancel(d.ID, "test"); err != nil || c.Status != outbox.Cancelled {
		t.Fatalf("отмена: %v", err)
	}
}

// Ручное подтверждение: отменили, пока Bot API не отвечал, — запоздалая
// карточка не закрепляется, а сразу получает «Отменено».
func TestDraftCardApprovalLateCancelled(t *testing.T) {
	send, release := hangingBot(77, nil)
	s, f := cardEnv(t, send, release)
	s.SendPolicy = "bot_approval"
	d := newCardDraft(t, s, false)
	runFinish(t, s, d, false)
	if _, err := outbox.New(s.DataDir()).Cancel(d.ID, "test"); err != nil {
		t.Fatal(err)
	}
	release()
	waitLate(t)
	if shown, pinned, _ := f.get(); len(pinned) != 0 || len(shown) != 1 || !strings.HasPrefix(shown[0], "✋") {
		t.Fatalf("закреплено %v, итоги %q", pinned, shown)
	}
	if got := onlyDraft(t, s); got.CardDue {
		t.Fatal("CardDue не снят после показа итога")
	}
}

// Ручное подтверждение, Bot API отказал сразу: не таймаут — card_pending нет,
// агенту предложено подтверждение командой владельца, черновик не одобрен.
func TestDraftCardApprovalError(t *testing.T) {
	s, f := cardEnv(t, func(context.Context, *outbox.Draft) (int64, error) {
		return 0, errors.New("Bad Request: chat not found")
	}, nil)
	s.SendPolicy = "bot_approval"
	d := newCardDraft(t, s, false)
	out := runFinish(t, s, d, false)
	if outVal(out, "card_sent") != false || outVal(out, "status") != outbox.Pending {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	if _, ok := out.Get("card_pending"); ok {
		t.Fatalf("отказ — не неизвестный исход: %s", omap.Pretty(out))
	}
	if next := outVal(out, "next_step").(string); !strings.Contains(next, "недоступен") || !strings.Contains(next, "approve "+d.ID+" --send") {
		t.Fatalf("next_step: %s", next)
	}
	waitLate(t)
	if got := onlyDraft(t, s); got.Status != outbox.Pending || got.ApprovedAt != nil || got.BotMessageID != nil {
		t.Fatalf("после отказа: %+v", got)
	}
	if _, pinned, _ := f.get(); len(pinned) != 0 {
		t.Fatalf("закреплено без карточки: %v", pinned)
	}
}

// Ручное подтверждение, Bot API ответил вовремя: карточка прикреплена и
// закреплена до ответа агенту.
func TestDraftCardApprovalFast(t *testing.T) {
	s, f := cardEnv(t, func(context.Context, *outbox.Draft) (int64, error) { return 77, nil }, nil)
	s.SendPolicy = "bot_approval"
	d := newCardDraft(t, s, false)
	out := runFinish(t, s, d, false)
	if outVal(out, "card_sent") != true || outVal(out, "status") != outbox.Pending {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	if _, ok := out.Get("card_pending"); ok {
		t.Fatalf("card_pending у показанной карточки: %s", omap.Pretty(out))
	}
	if d.BotMessageID == nil || *d.BotMessageID != 77 {
		t.Fatalf("d.BotMessageID: %v", d.BotMessageID)
	}
	if _, pinned, _ := f.get(); len(pinned) != 1 || pinned[0] != 77 {
		t.Fatalf("закреплено до ответа: %v", pinned)
	}
}

// P1 #1: вне службы (tg tool-call) карточка запускается в отдельном процессе
// (SendDraftCardNow), переживающем выход вызывающего finishDraft.
func TestFinishDraftDetachedSendCardOutlivesCaller(t *testing.T) {
	send, release := hangingBot(88, nil)
	s, f := cardEnv(t, send, release)
	s.SendPolicy = "bot_approval"
	inService = func() bool { return false }

	var detachedDone sync.WaitGroup
	var spawnedPin bool
	spawnSendCardFn = func(draftID string, pin bool) (<-chan struct{}, error) {
		spawnedPin = pin
		done := make(chan struct{})
		detachedDone.Add(1)
		go func() {
			defer detachedDone.Done()
			defer close(done)
			_ = SendDraftCardNow(context.Background(), func() (*config.Settings, error) { return s, nil }, draftID, pin)
		}()
		return done, nil
	}

	d := newCardDraft(t, s, false)
	// Вызывающий контекст отменяется сразу после возврата finishDraft (имитация выхода процесса).
	callCtx, callCancel := context.WithCancel(context.Background())
	out, err := finishDraft(callCtx, s, config.ChatRule{Alias: "test", Title: "Тест"}, d,
		omap.New().Set("draft_id", d.ID), "", false)
	callCancel()
	if err != nil {
		t.Fatal(err)
	}
	if !spawnedPin || outVal(out, "card_sent") != false || outVal(out, "card_pending") != true {
		t.Fatalf("detached late answer: pin=%v out=%s", spawnedPin, omap.Pretty(out))
	}

	// Отпускаем Bot API уже после «выхода» вызывающего: отдельный процесс прикрепляет и закрепляет карточку.
	release()
	detachedDone.Wait()
	got := onlyDraft(t, s)
	if got.BotMessageID == nil || *got.BotMessageID != 88 {
		t.Fatalf("отдельный процесс не прикрепил карточку: %+v", got)
	}
	if _, pinned, _ := f.get(); len(pinned) != 1 || pinned[0] != 88 {
		t.Fatalf("отдельный процесс не закрепил карточку: %v", pinned)
	}
}

// P1 #2: при автоотправке с 10-секундным окном и draftCardWait=10s
// autoCardWait оставляет запас времени на tg_cancel_draft до send_at.
func TestAutoCardWaitLeavesCancelWindow(t *testing.T) {
	send, release := hangingBot(91, nil)
	s, _ := cardEnv(t, send, release)
	draftCardWait = 10 * time.Second
	s.AutoSendDelaySec = 10

	// 1. Проверяем расчёт бюджета: 10с окно → бюджет ~3.3с (меньше 4с, запас ≥6с).
	sendAt := time.Now().Add(10 * time.Second)
	if w := autoCardWait(sendAt); w <= 0 || w > 4*time.Second {
		t.Fatalf("autoCardWait(10s) = %v, ждали (0, 4s]", w)
	}

	// 2. Короткое окно 600ms при draftCardWait=10s: finishDraft возвращает draft_id
	// примерно через 200ms (с запасом до send_at), а не ждёт 10 секунд.
	at := time.Now().Add(600 * time.Millisecond)
	d, err := outbox.New(s.DataDir()).Create(outbox.CreateOpts{Chat: "test", Text: "авто", TTLMin: 60, SendAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := finishDraft(context.Background(), s, config.ChatRule{Alias: "test", Title: "Тест"}, d,
		omap.New().Set("draft_id", d.ID), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= 500*time.Millisecond {
		t.Fatalf("finishDraft в auto_send ждал %v и съел окно отмены 600ms", took)
	}
	if outVal(out, "card_pending") != true || outVal(out, "status") != outbox.Scheduled {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	if next := outVal(out, "next_step").(string); strings.Contains(next, "через 10 с") {
		t.Fatalf("next_step не обновил оставшееся время: %s", next)
	}
}

// P1 #3: владелец поправил текст черновика в GUI пока карточка летела —
// afterCard перерисовывает карточку новым текстом, чтобы владелец видел B, а не A.
func TestLateCardRefreshesAfterGUIEdit(t *testing.T) {
	send, release := hangingBot(92, nil)
	s, f := cardEnv(t, send, release)
	s.SendPolicy = "bot_approval"

	var refreshedText string
	var mu sync.Mutex
	refreshDraftCard = func(_ context.Context, _ *config.Settings, msgID int64, d *outbox.Draft, _, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if msgID == 92 {
			refreshedText = d.Text
		}
		return nil
	}

	d := newCardDraft(t, s, false) // текст A = "привет"
	runFinish(t, s, d, false)
	if _, err := outbox.New(s.DataDir()).EditText(d.ID, "исправленный текст B", "gui"); err != nil {
		t.Fatal(err)
	}
	release()
	waitLate(t)

	mu.Lock()
	gotText := refreshedText
	mu.Unlock()
	if gotText != "исправленный текст B" {
		t.Fatalf("поздняя карточка не обновила текст после правки в GUI: got=%q", gotText)
	}
	if _, pinned, _ := f.get(); len(pinned) != 1 || pinned[0] != 92 {
		t.Fatalf("карточка не закреплена: %v", pinned)
	}
}

// P2 #1: если AttachCard не сохранился (черновик не найден), Notify снимает кнопки
// с показанной карточки и возвращает 0, не оставляя бесхозных кнопок.
func TestNotifyAttachCardFailureClearsButtons(t *testing.T) {
	s, _ := cardEnv(t, func(context.Context, *outbox.Draft) (int64, error) { return 93, nil }, nil)
	oldBotCall := botCall
	t.Cleanup(func() { botCall = oldBotCall })

	var clearedID int64
	botCall = func(_ context.Context, _ *config.Settings, method string, payload any, _ any) error {
		if method == "editMessageReplyMarkup" {
			clearedID = payload.(map[string]any)["message_id"].(int64)
		}
		return nil
	}

	ghost := &outbox.Draft{ID: "nonexistent-draft", Chat: "test", Text: "призрак"}
	if id := Notify(context.Background(), s, ghost, "Тест", ""); id != 0 {
		t.Fatalf("Notify при сбое AttachCard должен вернуть 0, получили %d", id)
	}
	if clearedID != 93 {
		t.Fatalf("кнопки у бесхозной карточки 93 не сняты: clearedID=%d", clearedID)
	}
}

// P2 #2: если автоотправка упала с SendError до прихода запоздалой карточки,
// afterCard показывает сохранённую ошибку вместо обещания автоотправки.
func TestLateCardShowsSavedSendError(t *testing.T) {
	send, release := hangingBot(94, nil)
	s, f := cardEnv(t, send, release)
	d := newCardDraft(t, s, true)
	runFinish(t, s, d, true)

	box := outbox.New(s.DataDir())
	if _, err := box.Approve(d.ID, "auto_send"); err != nil {
		t.Fatal(err)
	}
	if _, err := box.MarkSendError(d.ID, "peer flood"); err != nil {
		t.Fatal(err)
	}
	release()
	waitLate(t)

	if shown, _, _ := f.get(); len(shown) != 1 || !strings.Contains(shown[0], "Не отправлено") || !strings.Contains(shown[0], "peer flood") {
		t.Fatalf("ожидали показ SendError в поздней карточке, получили: %q", shown)
	}
}

// P2 #3: в bot_approval отмена до возврата finishDraft даёт согласованные status и next_step;
// в human_approval и agent_confirm поле status присутствует.
func TestFinishDraftStatusConsistentAcrossModes(t *testing.T) {
	var box *outbox.Outbox
	s, _ := cardEnv(t, func(_ context.Context, d *outbox.Draft) (int64, error) {
		_, _ = box.Cancel(d.ID, "owner")
		return 95, nil
	}, nil)
	box = outbox.New(s.DataDir())
	s.SendPolicy = "bot_approval"
	d := newCardDraft(t, s, false)
	out := runFinish(t, s, d, false)
	if outVal(out, "status") != outbox.Cancelled {
		t.Fatalf("ждали status=cancelled, получили: %s", omap.Pretty(out))
	}
	if next := outVal(out, "next_step").(string); !strings.Contains(next, "уже в статусе 'cancelled'") || strings.Contains(next, "approve") {
		t.Fatalf("next_step противоречит status=cancelled: %s", next)
	}

	for _, policy := range []string{"human_approval", "agent_confirm"} {
		s.SendPolicy = policy
		d2 := newCardDraft(t, s, false)
		out2 := runFinish(t, s, d2, false)
		if outVal(out2, "status") != outbox.Pending {
			t.Fatalf("policy=%s: отсутствует status=pending: %s", policy, omap.Pretty(out2))
		}
	}
}

// R2 P1: вне службы (inService=false) немедленный отказ Bot API в дочернем
// send-card сразу возвращает card_sent=false без card_pending и без ожидания
// всего draftCardWait.
func TestFinishDraftDetachedBotErrorReturnsImmediately(t *testing.T) {
	s, _ := cardEnv(t, func(context.Context, *outbox.Draft) (int64, error) {
		return 0, errors.New("Bad Request: chat not found")
	}, nil)
	s.SendPolicy = "bot_approval"
	inService = func() bool { return false }
	draftCardWait = 5 * time.Second

	spawnSendCardFn = func(draftID string, pin bool) (<-chan struct{}, error) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = SendDraftCardNow(context.Background(), func() (*config.Settings, error) { return s, nil }, draftID, pin)
		}()
		return done, nil
	}

	d := newCardDraft(t, s, false)
	start := time.Now()
	out, err := finishDraft(context.Background(), s, config.ChatRule{Alias: "test", Title: "Тест"}, d,
		omap.New().Set("draft_id", d.ID), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("при немедленном отказе бота detached-путь ждал %v вместо быстрого возврата", took)
	}
	if outVal(out, "card_sent") != false || outVal(out, "status") != outbox.Pending {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	if _, ok := out.Get("card_pending"); ok {
		t.Fatalf("при окончательном отказе бота не должно быть card_pending: %s", omap.Pretty(out))
	}
	if next := outVal(out, "next_step").(string); !strings.Contains(next, "недоступен") || !strings.Contains(next, "approve "+d.ID+" --send") {
		t.Fatalf("next_step: %s", next)
	}
}
