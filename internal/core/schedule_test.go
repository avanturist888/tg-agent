package core

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"tgagent/internal/bot"
	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

func scheduleEnv(t *testing.T, card func(d *outbox.Draft)) *config.Settings {
	t.Helper()
	s, _ := cardEnv(t, func(_ context.Context, d *outbox.Draft) (int64, error) {
		if card != nil {
			card(d)
		}
		return 7, nil
	}, nil)
	s.SendPolicy, s.DraftTTLMin = "bot_approval", 60
	s.Chats = map[string]config.ChatRule{
		"team": {Alias: "team", Peer: int64(100), Title: "Team", Read: true, Send: true},
		"auto": {Alias: "auto", Peer: int64(101), Title: "Auto", Read: true, Send: true, Auto: true},
	}
	s.ChatOrder = []string{"team", "auto"}
	return s
}

func draftAt(s *config.Settings, chat, at string) (*omap.Map, error) {
	return DraftMessage(context.Background(), s, chat, "пост", nil, "", "plain", nil, false, 0, at)
}

func TestDraftScheduleAtValidation(t *testing.T) {
	s := scheduleEnv(t, nil)
	now := time.Now()
	for name, at := range map[string]string{
		"не время":          "завтра",
		"без пояса":         now.Add(time.Hour).Format("2006-01-02T15:04:05"),
		"в прошлом":         now.Add(-time.Hour).Format(time.RFC3339),
		"ближе 30 секунд":   now.Add(20 * time.Second).Format(time.RFC3339),
		"дальше 365 дней":   now.Add(366 * 24 * time.Hour).Format(time.RFC3339),
		"только дата":       now.Add(48 * time.Hour).Format("2006-01-02"),
		"пробел вместо «T»": now.Add(48 * time.Hour).Format("2006-01-02 15:04:05-07:00"),
	} {
		var bad *Bad
		if _, err := draftAt(s, "team", at); !errors.As(err, &bad) || !strings.Contains(bad.Msg, "schedule_at") {
			t.Errorf("%s (%s): %v", name, at, err)
		}
		if _, err := DraftSticker(context.Background(), s, "team", "CatsPack/5", nil, "", 0, at); !errors.As(err, &bad) {
			t.Errorf("стикер, %s (%s): %v", name, at, err)
		}
	}
	// окно автоотправки длиннее запаса: к назначенному времени черновик не успеет уйти
	s.AutoSendDelaySec = 120
	var bad *Bad
	soon := now.Add(90 * time.Second).Format(time.RFC3339)
	if _, err := draftAt(s, "auto", soon); !errors.As(err, &bad) {
		t.Errorf("раньше конца окна автоотправки: %v", err)
	}
	if list, err := outbox.New(s.DataDir()).List(""); err != nil || len(list) != 0 {
		t.Fatalf("отказ оставил черновики: %d, %v", len(list), err)
	}
	for _, network := range []string{config.NetMAX, config.NetWA} {
		s.Network = network
		if _, err := draftAt(s, "team", now.Add(time.Hour).Format(time.RFC3339)); !errors.As(err, &bad) ||
			!strings.Contains(bad.Msg, "В "+NetName(network)+" нет нативных отложенных сообщений") {
			t.Errorf("%s: %v", network, err)
		}
	}
}

// Время публикации видно владельцу в карточке и агенту в ответах, а политика
// отправки прежняя: ручной чат ждёт кнопки, автоотправка — своего окна.
func TestDraftScheduleAtShown(t *testing.T) {
	var cards []string
	s := scheduleEnv(t, func(d *outbox.Draft) { cards = append(cards, bot.CardMarkdown(d, "Team", "", "")) })
	at := time.Now().Add(48 * time.Hour).Truncate(time.Second).In(time.FixedZone("", 3*3600))
	raw := at.Format(time.RFC3339)
	for chat, status := range map[string]string{"team": outbox.Pending, "auto": outbox.Scheduled} {
		cards = nil
		out, err := draftAt(s, chat, " "+raw+" ")
		if err != nil {
			t.Fatal(err)
		}
		if outVal(out, "schedule_at") != raw || outVal(out, "status") != status {
			t.Fatalf("%s: %s", chat, omap.Pretty(out))
		}
		d, err := outbox.New(s.DataDir()).Get(outVal(out, "draft_id").(string))
		if err != nil || d.ScheduleAt == nil || !d.ScheduleAt.Equal(at) || (d.SendAt != nil) != (chat == "auto") {
			t.Fatalf("%s: черновик %+v, %v", chat, d, err)
		}
		if len(cards) != 1 || !strings.Contains(cards[0], "⏰ Отложено на: "+at.Local().Format("02.01.2006 15:04")) {
			t.Fatalf("%s: карточка %q", chat, cards)
		}
	}
	list, err := ListDrafts(s, "")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(omap.Pretty(list), `"schedule_at": "`+raw+`"`); n != 2 {
		t.Fatalf("schedule_at в списке %d раз:\n%s", n, omap.Pretty(list))
	}
	if out, err := draftAt(s, "team", ""); err != nil || strings.Contains(omap.Pretty(out), "schedule_at") {
		t.Fatalf("обычный черновик: %v, %v", out, err)
	}
}

// fakeDelivery — отправка одобренного черновика в подставной Telegram.
func fakeDelivery(t *testing.T) *fakeSender {
	t.Helper()
	f := &fakeSender{}
	old := deliverDraft
	t.Cleanup(func() { deliverDraft = old })
	deliverDraft = func(ctx context.Context, _ *config.Settings, _ config.ChatRule, d *outbox.Draft) (*omap.Map, error) {
		out, err := sendDraft(ctx, f, tgc.Target{Kind: "user", ID: 100}, d)
		return out, classifySend(err)
	}
	return f
}

func approvedAt(t *testing.T, box *outbox.Outbox, at time.Time) *outbox.Draft {
	t.Helper()
	d, err := box.Create(outbox.CreateOpts{Chat: "team", Text: "пост", TTLMin: 60, ScheduleAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	if d, err = box.Approve(d.ID, "test"); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeliverScheduleAt(t *testing.T) {
	s := scheduleEnv(t, nil)
	f := fakeDelivery(t)
	box := outbox.New(s.DataDir())
	at := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	d := approvedAt(t, box, at)
	out, err := DeliverApproved(context.Background(), s, d.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !f.lastTarget.ScheduleAt.Equal(at) || f.lastTarget.ScheduleIn != 0 {
		t.Fatalf("цель отправки: %+v", f.lastTarget)
	}
	if outVal(out, "schedule_at") != at.Format(time.RFC3339) || outVal(out, "scheduled") != true {
		t.Fatalf("ответ: %s", omap.Pretty(out))
	}
	got, err := box.Get(d.ID)
	if err != nil || got.Status != outbox.Sent || !got.Scheduled {
		t.Fatalf("черновик: %+v, %v", got, err)
	}
	if sum := finalSummary(s, got); !strings.Contains(sum, "Отложено на "+at.Local().Format("02.01.2006 15:04")) {
		t.Fatalf("итог в карточке: %s", sum)
	}
	// Telegram опубликовал — в черновике настоящий id
	relinkScheduled(s, 100, [][2]int64{{3606036, 4000}})
	if got, _ = box.Get(d.ID); got.Scheduled || got.MessageID == nil || *got.MessageID != 4000 {
		t.Fatalf("после публикации: %+v", got)
	}
}

// Пока ждали одобрения, назначенное время прошло: ничего не уходит, сбой
// виден агенту, а повторов, которые уже не успеют, нет.
func TestDeliverScheduleAtMissed(t *testing.T) {
	s := scheduleEnv(t, nil)
	f := fakeDelivery(t)
	waitStatusService(t)
	box := outbox.New(s.DataDir())
	ctx := context.Background()
	for _, left := range []time.Duration{-time.Hour, 5 * time.Second} {
		d := approvedAt(t, box, time.Now().Add(left))
		var (
			ns  *NotSent
			bad *Bad
		)
		if _, err := DeliverApproved(ctx, s, d.ID, "test"); !errors.As(err, &ns) || !errors.As(err, &bad) {
			t.Fatalf("осталось %v: %v", left, err)
		}
		out, err := WaitApproval(ctx, s, d.ID, 1)
		if err != nil || outVal(out, "status") != "send_failed" || !strings.Contains(omap.Pretty(out), "новый черновик") {
			t.Fatalf("ответ агенту: %v, %v", out, err)
		}
	}
	d := approvedAt(t, box, time.Now().Add(-time.Minute))
	if got := deliver(ctx, s, d.ID, "test"); !strings.Contains(got, "Не отправлено") {
		t.Fatalf("итог: %s", got)
	}
	raw, err := os.ReadFile(s.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), `"send_failed"`); n != 1 {
		t.Fatalf("попыток после срока %d, ждали 1", n)
	}
	if f.sent != 0 {
		t.Fatalf("ушло сообщений: %d", f.sent)
	}
}

// Telegram не отложил, а опубликовал сразу: id настоящий, перепривязки не
// ждём, владельцу и агенту — правда, а не «отложено».
func TestDeliverScheduleAtPublishedNow(t *testing.T) {
	s := scheduleEnv(t, nil)
	f := fakeDelivery(t)
	f.publishNow = true
	waitStatusService(t)
	box := outbox.New(s.DataDir())
	d := approvedAt(t, box, time.Now().Add(time.Hour))
	out, err := DeliverApproved(context.Background(), s, d.ID, "test")
	if err != nil || outVal(out, "scheduled") != nil {
		t.Fatalf("ответ: %v, %v", out, err)
	}
	got, err := box.Get(d.ID)
	if err != nil || got.Status != outbox.Sent || got.HasScheduledPending() {
		t.Fatalf("черновик: %+v, %v", got, err)
	}
	if sum := finalSummary(s, got); !strings.Contains(sum, "Отправлено") || strings.Contains(sum, "Отложено") {
		t.Fatalf("итог в карточке: %s", sum)
	}
	out, err = WaitApproval(context.Background(), s, d.ID, 1)
	if err != nil || !strings.Contains(omap.Pretty(out), "опубликовал сразу") {
		t.Fatalf("ответ агенту: %v, %v", out, err)
	}
}

// Текст Telegram отложил, а файл опубликовал сразу: id очереди ждёт
// перепривязки только у текста.
func TestDeliverScheduleAtMixed(t *testing.T) {
	s := scheduleEnv(t, nil)
	waitStatusService(t)
	f := &fakeSender{filesNow: true}
	box := outbox.New(s.DataDir())
	d := approvedAt(t, box, time.Now().Add(time.Hour))
	d.Files = []outbox.FileSnap{{Path: "a.txt", Name: "a.txt"}}
	res, err := sendDraft(context.Background(), f, tgc.Target{Kind: "user", ID: 100}, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := finishDelivery(s, s.Chats["team"], d, d.ID, "test", res); err != nil {
		t.Fatal(err)
	}
	got, err := box.Get(d.ID)
	if err != nil || !got.MainScheduled || len(got.FileScheduled) != 1 || got.FileScheduled[0] {
		t.Fatalf("слоты: %+v, %v", got, err)
	}
	if sum := finalSummary(s, got); !strings.Contains(sum, "Часть отложена") || !strings.Contains(sum, "вышла сразу") || !outcomeFits(s, sum, got) {
		t.Fatalf("итог в карточке должен отражать смешанную доставку и проходить outcomeFits: %s", sum)
	}
	out, err := WaitApproval(context.Background(), s, d.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	hint, _ := outVal(out, "hint").(string)
	if !strings.Contains(hint, "отложенных") || !strings.Contains(hint, "опубликовал сразу") {
		t.Fatalf("tg_wait_approval должен сообщить и про очередь, и про раннюю публикацию: %s", hint)
	}
	relinkScheduled(s, 100, [][2]int64{{3606036, 4000}})
	if got, _ = box.Get(d.ID); got.HasScheduledPending() || *got.MessageID != 4000 || got.FileMessageIDs[0] != 500 {
		t.Fatalf("после публикации: %+v", got)
	}
}

// Подсказка агенту после сбоя: «создай новый черновик» — только если точно
// ничего не ушло; ушла часть или исход неизвестен — сначала проверить.
func TestScheduleAtFailHint(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		left  time.Duration
		fake  fakeSender
		files bool
		check bool // ждём «проверь», а не «создай новый»
	}{
		{"срок прошёл, ничего не ушло", -time.Minute, fakeSender{}, false, false},
		{"ушёл текст, файл нет", time.Hour, fakeSender{filesErr: errors.New("upload failed")}, true, true},
		{"обрыв без ответа", time.Hour, fakeSender{msgSendErr: context.DeadlineExceeded}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := scheduleEnv(t, nil)
			f := fakeDelivery(t)
			*f = tc.fake
			waitStatusService(t)
			box := outbox.New(s.DataDir())
			at := time.Now().Add(tc.left)
			opts := outbox.CreateOpts{Chat: "team", Text: "пост", TTLMin: 60, ScheduleAt: &at}
			if tc.files {
				opts.Files = []outbox.FileSnap{{Path: "a.txt", Name: "a.txt"}}
			}
			d, err := box.Create(opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := box.Approve(d.ID, "test"); err != nil {
				t.Fatal(err)
			}
			verify := func(what, text string) {
				t.Helper()
				if strings.Contains(text, scheduleCheck) != tc.check || strings.Contains(text, "Нужно ещё — новый черновик") == tc.check {
					t.Fatalf("%s: %s", what, text)
				}
			}
			_, err = DeliverApproved(ctx, s, d.ID, "test")
			if err == nil || maybeSent(err) != tc.check {
				t.Fatalf("ошибка отправки: %v", err)
			}
			verify("ошибка", err.Error())
			out, err := WaitApproval(ctx, s, d.ID, 1)
			if err != nil || outVal(out, "status") != "send_failed" {
				t.Fatalf("%v, %v", out, err)
			}
			verify("tg_wait_approval", outVal(out, "hint").(string))
			if !tc.check {
				return
			}
			// срок вышел, повтор точно ничего не отправил — но первая попытка
			// могла дойти, совет прежний
			if _, err := box.Update(d.ID, func(d *outbox.Draft) error {
				past := time.Now().Add(-time.Minute)
				d.ScheduleAt = &past
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var ns *NotSent
			if _, err := DeliverApproved(ctx, s, d.ID, "test"); !errors.As(err, &ns) {
				t.Fatalf("повтор после срока: %v", err)
			} else {
				verify("ошибка повтора", err.Error())
			}
			if out, err = WaitApproval(ctx, s, d.ID, 1); err != nil {
				t.Fatal(err)
			}
			verify("tg_wait_approval после повтора", outVal(out, "hint").(string))
		})
	}
}

// Процесс умер посреди отправки: исход неизвестен, даже если повтор после
// срока сам ничего не отправил.
func TestScheduleAtInterruptedHint(t *testing.T) {
	s := scheduleEnv(t, nil)
	waitStatusService(t)
	fakeDelivery(t)
	box := outbox.New(s.DataDir())
	d := approvedAt(t, box, time.Now().Add(-time.Minute))
	claim, _, err := box.ClaimSend(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	claim.Release() // итог не записан
	if _, err := DeliverApproved(context.Background(), s, d.ID, "test"); err == nil || !strings.Contains(err.Error(), scheduleCheck) {
		t.Fatalf("после прерванной попытки: %v", err)
	}

	// Автодоставка / кнопка бота после прерванной попытки: и error, и hint
	// не должны советовать tg_send_draft вслепую — оба ведут проверять историю и очередь.
	d2 := approvedAt(t, box, time.Now().Add(time.Hour))
	claim2, _, err := box.ClaimSend(d2.ID)
	if err != nil {
		t.Fatal(err)
	}
	claim2.Release()
	summary := deliver(context.Background(), s, d2.ID, "auto_send")
	if strings.Contains(summary, "tg_send_draft") {
		t.Fatalf("карточка не должна советовать tg_send_draft: %s", summary)
	}
	out, err := WaitApproval(context.Background(), s, d2.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	errField, _ := outVal(out, "error").(string)
	hintField, _ := outVal(out, "hint").(string)
	if strings.Contains(errField, "tg_send_draft") || !strings.Contains(errField, scheduleCheck) {
		t.Fatalf("error не должен противоречить hint: %s", errField)
	}
	if strings.Contains(hintField, "tg_send_draft") || !strings.Contains(hintField, scheduleCheck) {
		t.Fatalf("hint после прерванной попытки: %s", hintField)
	}
}
