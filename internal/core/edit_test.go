package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tgagent/internal/bot"
	"tgagent/internal/config"
	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

func TestEditOnlyOwnSentMessages(t *testing.T) {
	s := watchEnv(t)
	box := outbox.New(s.DataDir())
	d, err := box.Create(outbox.CreateOpts{Chat: "test", Text: "было", TTLMin: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Approve(d.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := box.MarkSent(d.ID, 555, "2026-10-13T10:00:00+00:00", outbox.SentMeta{PeerID: -1000000000077}); err != nil {
		t.Fatal(err)
	}
	if got, err := editTarget(s, "test", 555, 0); err != nil || got.ID != d.ID {
		t.Fatalf("своё отправленное: %v", err)
	}
	if _, err := editTarget(s, "test", 556, 0); err == nil || !strings.Contains(err.Error(), "не через tg-agent") {
		t.Fatalf("чужое сообщение: %v", err)
	}
	if _, err := editTarget(s, "other", 555, 0); err == nil {
		t.Fatal("тот же id в другом чате — не наше")
	}

	// правка — тот же черновик, в карточке «было → станет»
	e, err := box.Create(outbox.CreateOpts{Chat: "test", Text: "стало", TTLMin: 60, EditOf: 555, EditOld: "было", EditPeer: -1000000000077})
	if err != nil {
		t.Fatal(err)
	}
	card := bot.CardMarkdown(e, "Тест", "опечатка", "")
	for _, want := range []string{"исправить своё сообщение", "Было:", "> было", "Станет:", "стало"} {
		if !strings.Contains(card, want) {
			t.Fatalf("в карточке нет %q:\n%s", want, card)
		}
	}
	again, _ := box.Get(e.ID)
	if again.EditOf != 555 || again.EditOld != "было" || again.EditPeer != -1000000000077 {
		t.Fatalf("правка не сохранилась в очереди: %+v", again)
	}
}

func TestEditTelegramOriginPeerAndWriteOnly(t *testing.T) {
	s := deleteEnv(t)
	s.SendPolicy = "human_approval"
	box := outbox.New(s.DataDir())
	now := time.Now().UTC().Format(time.RFC3339)

	// 1. Scheduled, Repaired и PeerID==0 отклоняются для Telegram.
	sched, _ := box.Create(outbox.CreateOpts{Chat: "test", Text: "отложено", TTLMin: 60})
	_, _ = box.MarkSent(sched.ID, 101, now, outbox.SentMeta{PeerID: 1, Scheduled: true})
	var dn *Denied
	if _, err := editTarget(s, "test", 101, 0); !errors.As(err, &dn) || !strings.Contains(err.Error(), "отложенных") {
		t.Fatalf("Scheduled должен отклоняться в editTarget: %v", err)
	}

	rep, _ := box.Create(outbox.CreateOpts{Chat: "test", Text: "починено", TTLMin: 60})
	_, _ = box.MarkSent(rep.ID, 0, now, outbox.SentMeta{PeerID: -1000000000077})
	_, _ = box.SetRepairedMessageID(rep.ID, 102, true)
	if _, err := editTarget(s, "test", 102, 0); !errors.As(err, &dn) || !strings.Contains(err.Error(), "эвристически") {
		t.Fatalf("Repaired должен отклоняться в editTarget: %v", err)
	}

	legacy, _ := box.Create(outbox.CreateOpts{Chat: "test", Text: "без peer", TTLMin: 60})
	_, _ = box.MarkSent(legacy.ID, 103, now)
	if _, err := editTarget(s, "test", 103, 0); !errors.As(err, &dn) || !strings.Contains(err.Error(), "идентификатор чата") {
		t.Fatalf("PeerID==0 должен отклоняться в editTarget: %v", err)
	}

	// 2. Write-only чат (read=false, send=true): old_text скрыт от агента, но EditOld и EditPeer сохранены.
	r := s.Chats["test"]
	r.Read = false
	r.Send = true
	s.Chats["test"] = r

	orig, _ := box.Create(outbox.CreateOpts{Chat: "test", Text: "исходное", TTLMin: 60})
	_, _ = box.MarkSent(orig.ID, 555, now, outbox.SentMeta{PeerID: -1000000000077})

	prev := fetchEditOld
	t.Cleanup(func() { fetchEditOld = prev })
	fetchEditOld = func(_ context.Context, _ *config.Settings, _ config.ChatRule, _, expectedPeer int64) (string, int64, error) {
		if expectedPeer != -1000000000077 {
			t.Fatalf("ждали expectedPeer=-1000000000077, получили %d", expectedPeer)
		}
		return "отредактированный владельцем секрет", -1000000000077, nil
	}

	out, err := EditMessage(context.Background(), s, "test", 555, "", "новый текст", "поправка", "plain")
	if err != nil {
		t.Fatalf("EditMessage write-only: %v", err)
	}
	if v, ok := out.Get("old_text"); ok {
		t.Fatalf("при read=false old_text не должен возвращаться агенту: %v", v)
	}
	if pretty := omap.Pretty(out); strings.Contains(pretty, "секрет") {
		t.Fatalf("текст из Telegram утёк в ответ агенту:\n%s", pretty)
	}
	edID, _ := out.Get("draft_id")
	ed, err := box.Get(edID.(string))
	if err != nil {
		t.Fatal(err)
	}
	if ed.EditOld != "отредактированный владельцем секрет" || ed.EditPeer != -1000000000077 {
		t.Fatalf("EditOld/EditPeer не сохранились: %+v", ed)
	}

	// 3. При исполнении одобренной правки переезд alias на другой peer блокирует EditMessage.
	if _, err := sendDraft(context.Background(), &fakeSender{}, tgc.Target{Kind: "channel", ID: 999}, ed); !errors.As(err, &dn) {
		t.Fatalf("sendDraft с несовпадающим EditPeer должен вернуть Denied, получили %v", err)
	}
}
